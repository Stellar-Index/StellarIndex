package clickhouse

import (
	"encoding/base64"
	"time"

	"github.com/stellar/go-stellar-sdk/ingest"
	"github.com/stellar/go-stellar-sdk/strkey"
	"github.com/stellar/go-stellar-sdk/xdr"
)

// Diagnostic-event topic[0] symbols the host emits (soroban-env-host events/diagnostic.rs).
const (
	diagFnCall    = "fn_call"
	diagFnReturn  = "fn_return"
	diagError     = "error"
	maxCallFanout = 0xffff
)

// sorobanDiagnostics returns a tx's diagnostic-type events: V3 sorobanMeta.diagnosticEvents (which also repeats every
// contract event, filtered out here) or V4's top-level list. Any other meta version carries none.
func sorobanDiagnostics(meta xdr.TransactionMeta) []xdr.ContractEvent {
	var all []xdr.DiagnosticEvent
	switch meta.V {
	case 3:
		if meta.V3 != nil && meta.V3.SorobanMeta != nil {
			all = meta.V3.SorobanMeta.DiagnosticEvents
		}
	case 4:
		if meta.V4 != nil {
			all = meta.V4.DiagnosticEvents
		}
	}
	out := make([]xdr.ContractEvent, 0, len(all))
	for i := range all {
		if all[i].Event.Type == xdr.ContractEventTypeDiagnostic {
			out = append(out, all[i].Event)
		}
	}
	return out
}

// diagSym is a diagnostic event's topic[0] symbol, "" when the body or topic is not shaped like one.
func diagSym(ev xdr.ContractEvent) string {
	if ev.Body.V != 0 || ev.Body.V0 == nil || len(ev.Body.V0.Topics) == 0 || ev.Body.V0.Topics[0].Sym == nil {
		return ""
	}
	return string(*ev.Body.V0.Topics[0].Sym)
}

// countFnCalls is the per-ledger invocation census: every fn_call the meta reports, counted without parsing the rest
// of the event, so contract_invocations rows can be reconciled against it.
func countFnCalls(meta xdr.TransactionMeta) uint32 {
	var n uint32
	for _, ev := range sorobanDiagnostics(meta) {
		if diagSym(ev) == diagFnCall {
			n++
		}
	}
	return n
}

// extractInvocations appends one tx's executed call tree, failed txs included. A Soroban tx has exactly one
// operation, so every call is op 0. The stream itself cannot show what it lacks, so two checks rest on the tx result:
// a successful InvokeContract tx with no fn_call has no diagnostics (missing), and a successful tx whose top-level
// call never returned lost its tail to the host's diagnostic budget (truncated: every row labelled).
func extractInvocations(ext *LedgerExtract, tx ingest.LedgerTransaction, seq uint32, closeTime time.Time, txHash string, txIndex uint32) {
	evs := sorobanDiagnostics(tx.UnsafeMeta)
	ok := tx.Result.Successful()
	if ok && countFnCalls(tx.UnsafeMeta) == 0 && invokesContract(tx.Envelope) {
		ext.Ledger.InvocationMissingTxs++
	}
	if len(evs) == 0 {
		return
	}
	b := callTreeBuilder{base: ContractInvocationRow{
		LedgerSeq:      seq,
		CloseTime:      closeTime,
		TxHash:         txHash,
		TxIndex:        txIndex,
		InSuccessfulTx: b2u8(tx.Result.Successful()),
		MetaVersion:    uint8(tx.UnsafeMeta.V), //nolint:gosec // meta version is 0..4
	}}
	for i := range evs {
		b.add(evs[i])
	}
	rows := b.finish()
	if ok && rootUnreturned(rows) {
		ext.Ledger.InvocationTruncatedTxs++
		for i := range rows {
			rows[i].TraceTruncated = 1
		}
	}
	if ok && len(rows) > 0 && rows[0].Depth == 0 && rows[0].Success == 1 {
		rows[0].RootReturnVerified = rootReturnVerified(tx, rows[0].ReturnXDR)
		if rows[0].RootReturnVerified == rootReturnMismatch {
			ext.Ledger.InvocationRootMismatchTxs++
		}
	}
	ext.Invocations = append(ext.Invocations, rows...)
	ext.InvocationEventsMalformed += b.malformed
}

// rootUnreturned: a top-level call with no fn_return. In a successful tx that is impossible unless events were lost.
func rootUnreturned(rows []ContractInvocationRow) bool {
	for i := range rows {
		if rows[i].Depth == 0 && rows[i].Success == 0 {
			return true
		}
	}
	return false
}

// callTreeBuilder rebuilds the call tree from fn_call/fn_return in emission order (pre-order). A call with no fn_return
// trapped: it stays success=0 and keeps its children.
type callTreeBuilder struct {
	base      ContractInvocationRow
	rows      []ContractInvocationRow
	children  []uint16 // per row: children seen so far
	roots     uint16
	stack     []int // open calls, indices into rows
	pending   []string
	malformed int
}

func (b *callTreeBuilder) add(ev xdr.ContractEvent) {
	switch diagSym(ev) {
	case diagFnCall:
		b.call(ev)
	case diagFnReturn:
		b.ret(ev)
	case diagError:
		b.err(ev)
	}
}

// contractStr is the event's emitting contract as a C-strkey, "" for a host-level event.
func contractStr(ev xdr.ContractEvent) (string, bool) {
	if ev.ContractId == nil {
		return "", true
	}
	s, err := strkey.Encode(strkey.VersionByteContract, ev.ContractId[:])
	return s, err == nil
}

func scvalB64(v xdr.ScVal) (string, bool) {
	raw, err := v.MarshalBinary()
	if err != nil {
		return "", false
	}
	return base64.StdEncoding.EncodeToString(raw), true
}

// call handles ["fn_call", Bytes(callee), Symbol(fn)] with data = the args exactly as the host emitted them. The event's
// contract is the caller (none at top level).
func (b *callTreeBuilder) call(ev xdr.ContractEvent) {
	topics := ev.Body.V0.Topics
	caller, cok := contractStr(ev)
	if len(topics) != 3 || topics[1].Bytes == nil || len(*topics[1].Bytes) != 32 || topics[2].Sym == nil || !cok {
		b.malformed++
		return
	}
	callee, err := strkey.Encode(strkey.VersionByteContract, *topics[1].Bytes)
	args, aok := scvalB64(ev.Body.V0.Data)
	if err != nil || !aok {
		b.malformed++
		return
	}
	if caller == "" {
		b.stack = b.stack[:0]
	} else if i := b.openIndex(caller, ""); i >= 0 {
		b.stack = b.stack[:i+1]
	} else {
		b.malformed++ // caller not open: nest under the current top rather than drop the call
	}
	row := b.base
	row.CallIndex = uint32(len(b.rows)) //nolint:gosec // bounded by the tx's event count
	row.CallerContract = caller
	row.CalleeContract = callee
	row.FunctionName = string(*topics[2].Sym)
	row.ArgsXDR = args
	if len(b.stack) == 0 {
		row.CallPath = []uint16{b.roots}
		b.roots = saturatingInc(b.roots)
	} else {
		parent := b.stack[len(b.stack)-1]
		row.CallPath = append(append([]uint16(nil), b.rows[parent].CallPath...), b.children[parent])
		b.children[parent] = saturatingInc(b.children[parent])
	}
	row.Depth = uint16(len(row.CallPath) - 1) //nolint:gosec // nesting depth is host-bounded
	b.rows = append(b.rows, row)
	b.children = append(b.children, 0)
	b.stack = append(b.stack, len(b.rows)-1)
}

// ret handles ["fn_return", Symbol(fn)] emitted by the returning contract: it closes the nearest matching open call;
// calls opened above it trapped.
func (b *callTreeBuilder) ret(ev xdr.ContractEvent) {
	topics := ev.Body.V0.Topics
	callee, cok := contractStr(ev)
	if len(topics) != 2 || topics[1].Sym == nil || !cok || callee == "" {
		b.malformed++
		return
	}
	i := b.openIndex(callee, string(*topics[1].Sym))
	val, vok := scvalB64(ev.Body.V0.Data)
	if i < 0 || !vok {
		b.malformed++
		return
	}
	r := &b.rows[b.stack[i]]
	r.Success = 1
	r.ReturnXDR = val
	b.stack = b.stack[:i]
}

// err attaches a host error event to the nearest open call of its contract (the top call for a host-level error);
// with no call open it goes to the op's first row as unattributed.
func (b *callTreeBuilder) err(ev xdr.ContractEvent) {
	raw, merr := ev.MarshalBinary()
	contract, cok := contractStr(ev)
	if merr != nil || !cok {
		b.malformed++
		return
	}
	enc := base64.StdEncoding.EncodeToString(raw)
	i := len(b.stack) - 1
	if contract != "" {
		i = b.openIndex(contract, "")
	}
	if i < 0 {
		b.pending = append(b.pending, enc)
		return
	}
	r := &b.rows[b.stack[i]]
	r.ErrorXDR = append(r.ErrorXDR, enc)
}

func saturatingInc(n uint16) uint16 {
	if n == maxCallFanout {
		return n
	}
	return n + 1
}

// openIndex is the stack position of the innermost open call to contract (and fn, when non-empty), or -1.
func (b *callTreeBuilder) openIndex(contract, fn string) int {
	for i := len(b.stack) - 1; i >= 0; i-- {
		r := b.rows[b.stack[i]]
		if r.CalleeContract == contract && (fn == "" || r.FunctionName == fn) {
			return i
		}
	}
	return -1
}

// finish returns the rows; unattributed errors ride on the first row, and are dropped only when the op made no call.
func (b *callTreeBuilder) finish() []ContractInvocationRow {
	if len(b.rows) > 0 && len(b.pending) > 0 {
		b.rows[0].UnattributedErrorXDR = b.pending
	}
	return b.rows
}
