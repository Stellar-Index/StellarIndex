package clickhouse

import (
	"encoding/base64"
	"reflect"
	"testing"
	"time"

	"github.com/stellar/go-stellar-sdk/ingest"
	"github.com/stellar/go-stellar-sdk/strkey"
	"github.com/stellar/go-stellar-sdk/xdr"
)

var invTime = time.Unix(1_700_000_000, 0).UTC()

func invCID(b byte) xdr.ContractId { return xdr.ContractId{b, 0x11} }

func invStrkey(t *testing.T, b byte) string {
	t.Helper()
	id := invCID(b)
	s, err := strkey.Encode(strkey.VersionByteContract, id[:])
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func diagEv(contract *byte, topics []xdr.ScVal, data xdr.ScVal) xdr.DiagnosticEvent {
	var cid *xdr.ContractId
	if contract != nil {
		c := invCID(*contract)
		cid = &c
	}
	return xdr.DiagnosticEvent{Event: xdr.ContractEvent{
		Type:       xdr.ContractEventTypeDiagnostic,
		ContractId: cid,
		Body:       xdr.ContractEventBody{V: 0, V0: &xdr.ContractEventV0{Topics: topics, Data: data}},
	}}
}

func bp(b byte) *byte { return &b }

// fnCall is ["fn_call", Bytes(callee), Symbol(fn)] emitted in the caller's frame (nil = host).
func fnCall(caller *byte, callee byte, fn string, data xdr.ScVal) xdr.DiagnosticEvent {
	id := invCID(callee)
	raw := xdr.ScBytes(id[:])
	return diagEv(caller, []xdr.ScVal{symVal("fn_call"), {Type: xdr.ScValTypeScvBytes, Bytes: &raw}, symVal(fn)}, data)
}

func fnReturn(callee byte, fn string, data xdr.ScVal) xdr.DiagnosticEvent {
	return diagEv(bp(callee), []xdr.ScVal{symVal("fn_return"), symVal(fn)}, data)
}

func hostErr(contract *byte) xdr.DiagnosticEvent {
	scErr := xdr.ScError{Type: xdr.ScErrorTypeSceWasmVm, Code: func() *xdr.ScErrorCode { c := xdr.ScErrorCodeScecInvalidAction; return &c }()}
	msg := xdr.ScString("trapped")
	return diagEv(contract, []xdr.ScVal{symVal("error"), {Type: xdr.ScValTypeScvError, Error: &scErr}},
		xdr.ScVal{Type: xdr.ScValTypeScvString, Str: &msg})
}

func invTxV4(t *testing.T, successful bool, evs ...xdr.DiagnosticEvent) ingest.LedgerTransaction {
	t.Helper()
	tx := gateTx(t, gateContractEvent(t), successful)
	tx.UnsafeMeta.V4.DiagnosticEvents = evs
	return tx
}

func invTxV3(t *testing.T, successful bool, contractEvents []xdr.ContractEvent, evs ...xdr.DiagnosticEvent) ingest.LedgerTransaction {
	t.Helper()
	tx := gateTx(t, gateContractEvent(t), successful)
	sd := sorobanData(1, 1, 1, 0, 0, 1)
	tx.Envelope.V1.Tx.Ext = xdr.TransactionExt{V: 1, SorobanData: &sd} // V3 events are read only for a Soroban envelope
	tx.Ledger = xdr.LedgerCloseMeta{V: 1, V1: &xdr.LedgerCloseMetaV1{LedgerHeader: xdr.LedgerHeaderHistoryEntry{
		Header: xdr.LedgerHeader{LedgerSeq: 77, LedgerVersion: 21},
	}}}
	tx.UnsafeMeta = xdr.TransactionMeta{V: 3, V3: &xdr.TransactionMetaV3{SorobanMeta: &xdr.SorobanTransactionMeta{
		Events: contractEvents, DiagnosticEvents: evs,
	}}}
	return tx
}

func runInv(tx ingest.LedgerTransaction) LedgerExtract {
	var ext LedgerExtract
	extractInvocations(&ext, tx, 77, invTime, "txh", 3)
	ext.Ledger.InvocationCount += countFnCalls(tx.UnsafeMeta)
	return ext
}

type invShape struct {
	callee  string
	fn      string
	depth   uint16
	path    []uint16
	caller  string
	success uint8
	errs    int
}

func shapes(rows []ContractInvocationRow) []invShape {
	out := make([]invShape, len(rows))
	for i, r := range rows {
		out[i] = invShape{r.CalleeContract, r.FunctionName, r.Depth, r.CallPath, r.CallerContract, r.Success, len(r.ErrorXDR)}
	}
	return out
}

func checkPreorder(t *testing.T, rows []ContractInvocationRow) {
	t.Helper()
	for i, r := range rows {
		if r.CallIndex != uint32(i) || r.OpIndex != 0 || r.LedgerSeq != 77 || r.TxIndex != 3 || r.TxHash != "txh" {
			t.Errorf("row %d identity = (%d,%d,%d,%q,%d)", i, r.LedgerSeq, r.TxIndex, r.OpIndex, r.TxHash, r.CallIndex)
		}
	}
}

func TestExtractInvocations_NestedCalls(t *testing.T) {
	// host -> A.swap -> {B.transfer, C.quote -> B.balance}
	tx := invTxV4(t, true,
		fnCall(nil, 0xA, "swap", xdr.ScVal{Type: xdr.ScValTypeScvVoid}),
		fnCall(bp(0xA), 0xB, "transfer", u32Val(1)),
		fnReturn(0xB, "transfer", u32Val(10)),
		fnCall(bp(0xA), 0xC, "quote", u32Val(2)),
		fnCall(bp(0xC), 0xB, "balance", u32Val(3)),
		fnReturn(0xB, "balance", u32Val(30)),
		fnReturn(0xC, "quote", u32Val(20)),
		fnReturn(0xA, "swap", u32Val(99)),
	)
	ext := runInv(tx)
	a, b, c := invStrkey(t, 0xA), invStrkey(t, 0xB), invStrkey(t, 0xC)
	want := []invShape{
		{a, "swap", 0, []uint16{0}, "", 1, 0},
		{b, "transfer", 1, []uint16{0, 0}, a, 1, 0},
		{c, "quote", 1, []uint16{0, 1}, a, 1, 0},
		{b, "balance", 2, []uint16{0, 1, 0}, c, 1, 0},
	}
	if got := shapes(ext.Invocations); !reflect.DeepEqual(got, want) {
		t.Fatalf("tree =\n%+v\nwant\n%+v", got, want)
	}
	checkPreorder(t, ext.Invocations)
	wantRet, _ := scvalB64(u32Val(30))
	if ext.Invocations[3].ReturnXDR != wantRet || ext.Invocations[0].InSuccessfulTx != 1 || ext.Invocations[0].MetaVersion != 4 {
		t.Fatalf("row 3 return / tx flags = %+v", ext.Invocations[3])
	}
	if ext.Ledger.InvocationCount != 4 || ext.InvocationEventsMalformed != 0 {
		t.Fatalf("census = %d malformed = %d, want 4, 0", ext.Ledger.InvocationCount, ext.InvocationEventsMalformed)
	}
}

// A trapped sub-call (no fn_return) caught by its caller: the trapped node and its child stay, success=0, and the
// caller's next call is its sibling, not its child.
func TestExtractInvocations_TrappedCallKeepsChildren(t *testing.T) {
	tx := invTxV4(t, false,
		fnCall(nil, 0xA, "run", u32Val(0)),
		fnCall(bp(0xA), 0xB, "risky", u32Val(1)),
		fnCall(bp(0xB), 0xC, "inner", u32Val(2)),
		fnReturn(0xC, "inner", u32Val(3)),
		hostErr(bp(0xB)),
		fnCall(bp(0xA), 0xD, "after", u32Val(4)),
		hostErr(nil),
	)
	ext := runInv(tx)
	a, b, c, d := invStrkey(t, 0xA), invStrkey(t, 0xB), invStrkey(t, 0xC), invStrkey(t, 0xD)
	want := []invShape{
		{a, "run", 0, []uint16{0}, "", 0, 0},
		{b, "risky", 1, []uint16{0, 0}, a, 0, 1},
		{c, "inner", 2, []uint16{0, 0, 0}, b, 1, 0},
		{d, "after", 1, []uint16{0, 1}, a, 0, 1},
	}
	if got := shapes(ext.Invocations); !reflect.DeepEqual(got, want) {
		t.Fatalf("tree =\n%+v\nwant\n%+v", got, want)
	}
	for _, r := range ext.Invocations {
		if r.InSuccessfulTx != 0 {
			t.Fatalf("failed tx row has in_successful_tx=1: %+v", r)
		}
	}
	if ext.Invocations[1].ReturnXDR != "" {
		t.Fatalf("trapped call has a return value %q", ext.Invocations[1].ReturnXDR)
	}
	if ext.InvocationEventsMalformed != 0 {
		t.Fatalf("malformed = %d", ext.InvocationEventsMalformed)
	}
}

// A failed tx keeps its call rows, while contract_events still skips it.
func TestExtractTx_FailedTxKeepsInvocationsNotEvents(t *testing.T) {
	tx := invTxV4(t, false, fnCall(nil, 0xA, "f", u32Val(0)))
	var ext LedgerExtract
	extractTx(&ext, tx, 77, invTime)
	if len(ext.Invocations) != 1 || ext.Invocations[0].InSuccessfulTx != 0 || ext.Ledger.InvocationCount != 1 {
		t.Fatalf("invocations = %+v, census %d", ext.Invocations, ext.Ledger.InvocationCount)
	}
	if len(ext.Events) != 0 || ext.Ledger.SorobanEventCount != 0 {
		t.Fatalf("failed tx wrote %d events (count %d)", len(ext.Events), ext.Ledger.SorobanEventCount)
	}
}

// V3 lists repeat contract events beside the diagnostics; only diagnostic-type events build the tree, and
// core_metrics/log are skipped.
func TestExtractInvocations_V3SkipsContractAndMetricsEvents(t *testing.T) {
	ce := gateContractEvent(t)
	metrics := diagEv(nil, []xdr.ScVal{symVal("core_metrics"), symVal("cpu_insn")}, u32Val(5))
	logEv := diagEv(bp(0xA), []xdr.ScVal{symVal("log")}, u32Val(6))
	dup := xdr.DiagnosticEvent{InSuccessfulContractCall: true, Event: ce}
	// A contract-typed event whose topic[0] reads fn_call must still not count as a call.
	fake := fnCall(nil, 0xF, "evil", u32Val(0))
	fake.Event.Type = xdr.ContractEventTypeContract
	tx := invTxV3(t, true, []xdr.ContractEvent{ce},
		fnCall(nil, 0xA, "f", u32Val(0)), dup, fake, logEv, fnReturn(0xA, "f", u32Val(1)), metrics)
	ext := runInv(tx)
	if len(ext.Invocations) != 1 || ext.Invocations[0].Success != 1 || ext.Invocations[0].MetaVersion != 3 {
		t.Fatalf("rows = %+v", ext.Invocations)
	}
	if ext.Ledger.InvocationCount != 1 || ext.InvocationEventsMalformed != 0 {
		t.Fatalf("census %d malformed %d", ext.Ledger.InvocationCount, ext.InvocationEventsMalformed)
	}
}

// fn_call data is stored exactly as emitted: a bare ScVal for one argument, the Vec for several.
func TestExtractInvocations_ArgsStoredAsEmitted(t *testing.T) {
	vec := xdr.ScVec{u32Val(1), u32Val(2)}
	vecPtr := &vec
	multi := xdr.ScVal{Type: xdr.ScValTypeScvVec, Vec: &vecPtr}
	tx := invTxV4(t, true, fnCall(nil, 0xA, "one", u32Val(7)), fnReturn(0xA, "one", u32Val(0)),
		fnCall(nil, 0xA, "two", multi))
	ext := runInv(tx)
	one, _ := scvalB64(u32Val(7))
	two, _ := scvalB64(multi)
	if len(ext.Invocations) != 2 || ext.Invocations[0].ArgsXDR != one || ext.Invocations[1].ArgsXDR != two {
		t.Fatalf("args = %+v", ext.Invocations)
	}
	if got := ext.Invocations[1].CallPath; !reflect.DeepEqual(got, []uint16{1}) {
		t.Fatalf("second top-level call path = %v, want [1]", got)
	}
}

func TestExtractInvocations_MalformedCountedNotPanicking(t *testing.T) {
	short := xdr.ScBytes{1, 2, 3}
	badCallee := diagEv(nil, []xdr.ScVal{symVal("fn_call"), {Type: xdr.ScValTypeScvBytes, Bytes: &short}, symVal("f")}, u32Val(0))
	noTopics := diagEv(nil, []xdr.ScVal{symVal("fn_call")}, u32Val(0))
	hostReturn := diagEv(nil, []xdr.ScVal{symVal("fn_return"), symVal("f")}, u32Val(0))
	unmatched := fnReturn(0xB, "g", u32Val(0))
	nonSymTopic := diagEv(nil, []xdr.ScVal{u32Val(1)}, u32Val(0))
	noBody := xdr.DiagnosticEvent{Event: xdr.ContractEvent{Type: xdr.ContractEventTypeDiagnostic, Body: xdr.ContractEventBody{V: 0}}}
	tx := invTxV4(t, true, badCallee, noTopics, hostReturn, unmatched, nonSymTopic, noBody, fnCall(nil, 0xA, "ok", u32Val(0)))
	ext := runInv(tx)
	if len(ext.Invocations) != 1 || ext.Invocations[0].FunctionName != "ok" {
		t.Fatalf("rows = %+v, want only the well-formed call", ext.Invocations)
	}
	if ext.InvocationEventsMalformed != 4 {
		t.Fatalf("malformed = %d, want 4 (bad callee, short topics, host return, unmatched return)", ext.InvocationEventsMalformed)
	}
	if ext.Ledger.InvocationCount != 3 {
		t.Fatalf("census = %d, want 3: it counts every fn_call topic, so rows fall short by the malformed calls", ext.Ledger.InvocationCount)
	}
}

// An error raised before any call opens rides on the first row as unattributed; a tx with no call writes nothing.
func TestExtractInvocations_UnattributedErrors(t *testing.T) {
	ext := runInv(invTxV4(t, false, hostErr(nil), fnCall(nil, 0xA, "f", u32Val(0))))
	if len(ext.Invocations) != 1 || len(ext.Invocations[0].UnattributedErrorXDR) != 1 || len(ext.Invocations[0].ErrorXDR) != 0 {
		t.Fatalf("rows = %+v", ext.Invocations)
	}
	raw, err := base64.StdEncoding.DecodeString(ext.Invocations[0].UnattributedErrorXDR[0])
	var ev xdr.ContractEvent
	if err != nil || ev.UnmarshalBinary(raw) != nil || diagSym(ev) != "error" {
		t.Fatalf("unattributed error does not round-trip as the error event: %v", err)
	}
	if got := runInv(invTxV4(t, false, hostErr(nil))); len(got.Invocations) != 0 {
		t.Fatalf("error-only tx wrote %d rows", len(got.Invocations))
	}
}

func TestExtractInvocations_NoDiagnosticsIsZeroRows(t *testing.T) {
	cases := map[string]ingest.LedgerTransaction{
		"v4 without diagnostics": invTxV4(t, true),
		"v3 without soroban meta": func() ingest.LedgerTransaction {
			tx := invTxV3(t, true, nil)
			tx.UnsafeMeta.V3.SorobanMeta = nil
			return tx
		}(),
		"classic v2 meta": func() ingest.LedgerTransaction {
			tx := invTxV4(t, true)
			tx.UnsafeMeta = xdr.TransactionMeta{V: 2, V2: &xdr.TransactionMetaV2{}}
			return tx
		}(),
	}
	for name, tx := range cases {
		ext := runInv(tx)
		if len(ext.Invocations) != 0 || ext.Ledger.InvocationCount != 0 || ext.InvocationEventsMalformed != 0 {
			t.Errorf("%s: rows %d census %d malformed %d", name, len(ext.Invocations), ext.Ledger.InvocationCount, ext.InvocationEventsMalformed)
		}
	}
}

// Golden: adding the diagnostic stream changes neither contract_events rows nor soroban_event_count nor supply flows.
func TestExtractTx_DiagnosticsLeaveContractEventsUnchanged(t *testing.T) {
	diag := []xdr.DiagnosticEvent{
		fnCall(nil, 0x42, "mint", u32Val(1)),
		{InSuccessfulContractCall: true, Event: gateContractEvent(t)},
		fnReturn(0x42, "mint", u32Val(2)),
	}
	ce := gateContractEvent(t)
	for name, mk := range map[string]func(withDiag bool) ingest.LedgerTransaction{
		"v4": func(withDiag bool) ingest.LedgerTransaction {
			if withDiag {
				return invTxV4(t, true, diag...)
			}
			return invTxV4(t, true)
		},
		"v3": func(withDiag bool) ingest.LedgerTransaction {
			if withDiag {
				return invTxV3(t, true, []xdr.ContractEvent{ce}, diag...)
			}
			return invTxV3(t, true, []xdr.ContractEvent{ce})
		},
	} {
		var before, after LedgerExtract
		extractTx(&before, mk(false), 77, invTime)
		extractTx(&after, mk(true), 77, invTime)
		if len(after.Events) == 0 || len(after.Invocations) != 1 {
			t.Fatalf("%s: fixture must carry events (%d) and one call (%d)", name, len(after.Events), len(after.Invocations))
		}
		if !reflect.DeepEqual(before.Events, after.Events) || before.Ledger.SorobanEventCount != after.Ledger.SorobanEventCount ||
			!reflect.DeepEqual(before.SupplyFlows, after.SupplyFlows) {
			t.Fatalf("%s: contract_events changed:\nbefore %+v\nafter  %+v", name, before.Events, after.Events)
		}
	}
}
