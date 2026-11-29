package clickhouse

import (
	"crypto/sha256"
	"encoding/hex"
	"testing"

	"github.com/stellar/go-stellar-sdk/ingest"
	"github.com/stellar/go-stellar-sdk/xdr"
)

func withInvokeContractOp(tx ingest.LedgerTransaction) ingest.LedgerTransaction {
	id := invCID(0xA)
	tx.Envelope.V1.Tx.Operations = []xdr.Operation{{Body: xdr.OperationBody{
		Type: xdr.OperationTypeInvokeHostFunction,
		InvokeHostFunctionOp: &xdr.InvokeHostFunctionOp{HostFunction: xdr.HostFunction{
			Type: xdr.HostFunctionTypeHostFunctionTypeInvokeContract,
			InvokeContract: &xdr.InvokeContractArgs{
				ContractAddress: xdr.ScAddress{Type: xdr.ScAddressTypeScAddressTypeContract, ContractId: &id},
				FunctionName:    "f",
			},
		}},
	}}}
	return tx
}

// Once the host's diagnostic budget runs out every later event is dropped: in a successful tx the top-level call then
// has no fn_return, and every row is labelled so success=0 reads "unknown", not "trapped".
func TestExtractInvocations_TruncatedTraceLabelled(t *testing.T) {
	tx := invTxV4(t, true,
		fnCall(nil, 0xA, "run", u32Val(0)),
		fnCall(bp(0xA), 0xB, "inner", u32Val(1)),
		fnReturn(0xB, "inner", u32Val(2)),
		fnCall(bp(0xA), 0xC, "cut", u32Val(3)),
	)
	ext := runInv(tx)
	if len(ext.Invocations) != 3 || ext.Ledger.InvocationTruncatedTxs != 1 {
		t.Fatalf("rows %d truncated txs %d, want 3 and 1", len(ext.Invocations), ext.Ledger.InvocationTruncatedTxs)
	}
	for _, r := range ext.Invocations {
		if r.TraceTruncated != 1 {
			t.Fatalf("row %d not labelled truncated: %+v", r.CallIndex, r)
		}
	}
}

// A caught sub-call trap in a successful tx whose root returned is a real trap, not truncation; a failed tx's root
// never returns by design, so it is not truncation either.
func TestExtractInvocations_TrapsAreNotTruncation(t *testing.T) {
	caught := runInv(invTxV4(t, true,
		fnCall(nil, 0xA, "run", u32Val(0)),
		fnCall(bp(0xA), 0xB, "risky", u32Val(1)),
		hostErr(bp(0xB)),
		fnReturn(0xA, "run", u32Val(2)),
	))
	failed := runInv(invTxV4(t, false, fnCall(nil, 0xA, "run", u32Val(0)), hostErr(bp(0xA))))
	for name, ext := range map[string]LedgerExtract{"caught trap": caught, "failed tx": failed} {
		if ext.Ledger.InvocationTruncatedTxs != 0 {
			t.Errorf("%s: counted as truncated", name)
		}
		for _, r := range ext.Invocations {
			if r.TraceTruncated != 0 {
				t.Errorf("%s: row %d labelled truncated", name, r.CallIndex)
			}
		}
	}
	if caught.Invocations[1].Success != 0 {
		t.Fatal("the caught trap must stay success=0")
	}
}

// A successful InvokeContract tx always emits a top-level fn_call; with none the export carried no diagnostics.
func TestExtractInvocations_MissingDiagnosticsCounted(t *testing.T) {
	cases := []struct {
		name string
		tx   ingest.LedgerTransaction
		want uint32
	}{
		{"successful invoke, no diagnostics", withInvokeContractOp(invTxV4(t, true)), 1},
		{"failed invoke, no diagnostics", withInvokeContractOp(invTxV4(t, false)), 0},
		{"successful non-invoke tx", invTxV4(t, true), 0},
		{"successful invoke with a call", withInvokeContractOp(invTxV4(t, true, fnCall(nil, 0xA, "f", u32Val(0)), fnReturn(0xA, "f", u32Val(1)))), 0},
	}
	for _, c := range cases {
		if got := runInv(c.tx).Ledger.InvocationMissingTxs; got != c.want {
			t.Errorf("%s: missing txs = %d, want %d", c.name, got, c.want)
		}
	}
}

func successResultTx(t *testing.T, rv xdr.ScVal, events []xdr.ContractEvent, hash xdr.Hash, evs ...xdr.DiagnosticEvent) ingest.LedgerTransaction {
	t.Helper()
	tx := invTxV4(t, true, evs...)
	tx.UnsafeMeta.V4.Operations[0].Events = events
	tx.UnsafeMeta.V4.SorobanMeta = &xdr.SorobanTransactionMetaV2{ReturnValue: &rv}
	setSuccessHash(&tx, hash)
	return tx
}

func setSuccessHash(tx *ingest.LedgerTransaction, hash xdr.Hash) {
	results := []xdr.OperationResult{{Code: xdr.OperationResultCodeOpInner, Tr: &xdr.OperationResultTr{
		Type: xdr.OperationTypeInvokeHostFunction,
		InvokeHostFunctionResult: &xdr.InvokeHostFunctionResult{
			Code: xdr.InvokeHostFunctionResultCodeInvokeHostFunctionSuccess, Success: &hash,
		},
	}}}
	tx.Result.Result.Result.Results = &results
}

// handPreimageHash is sha256 of InvokeHostFunctionSuccessPreImage{returnValue: u32 99, events: [one hostless
// CONTRACT event with no topics and a void body]}, encoded here by hand from the XDR definitions, not by the SDK.
func handPreimageHash() xdr.Hash {
	raw, _ := hex.DecodeString("" +
		"00000003" + "00000063" + // ScVal SCV_U32 = 3, value 99
		"00000001" + // events<>: 1
		"00000000" + // ContractEvent.ext: ExtensionPoint v0
		"00000000" + // contractID: absent
		"00000001" + // type: CONTRACT = 1
		"00000000" + // body: v0
		"00000000" + // topics<>: 0
		"00000001") // data: SCV_VOID = 1
	return xdr.Hash(sha256.Sum256(raw))
}

func handPreimageEvent() xdr.ContractEvent {
	return xdr.ContractEvent{Type: xdr.ContractEventTypeContract, Body: xdr.ContractEventBody{
		V: 0, V0: &xdr.ContractEventV0{Topics: xdr.ScVec{}, Data: xdr.ScVal{Type: xdr.ScValTypeScvVoid}},
	}}
}

// The expected hash is computed from hand-written XDR bytes, so a preimage built wrongly by the function under test
// (field order, which event list) fails here rather than agreeing with itself.
func TestExtractInvocations_RootReturnVerifiedAgainstIndependentHash(t *testing.T) {
	rv := u32Val(99)
	events := []xdr.ContractEvent{handPreimageEvent()}
	good := handPreimageHash()
	stream := []xdr.DiagnosticEvent{fnCall(nil, 0xA, "f", u32Val(0)), fnReturn(0xA, "f", rv)}

	v3 := invTxV3(t, true, events, stream...)
	v3.UnsafeMeta.V3.SorobanMeta.ReturnValue = rv
	setSuccessHash(&v3, good)
	for name, tx := range map[string]ingest.LedgerTransaction{
		"v3": v3, "v4": successResultTx(t, rv, events, good, stream...),
	} {
		ext := runInv(tx)
		if got := ext.Invocations[0].RootReturnVerified; got != rootReturnVerified1 || ext.Ledger.InvocationRootMismatchTxs != 0 {
			t.Fatalf("%s: verified = %d, mismatch txs %d, want 1 and 0", name, got, ext.Ledger.InvocationRootMismatchTxs)
		}
	}

	mismatch := runInv(successResultTx(t, rv, events, xdr.Hash{1}, stream...))
	if mismatch.Invocations[0].RootReturnVerified != rootReturnMismatch || mismatch.Ledger.InvocationRootMismatchTxs != 1 {
		t.Fatalf("hash mismatch: verified = %d, mismatch txs %d, want 2 and 1",
			mismatch.Invocations[0].RootReturnVerified, mismatch.Ledger.InvocationRootMismatchTxs)
	}
	other := []xdr.DiagnosticEvent{fnCall(nil, 0xA, "f", u32Val(0)), fnReturn(0xA, "f", u32Val(7))}
	if got := runInv(successResultTx(t, rv, events, good, other...)).Invocations[0].RootReturnVerified; got != rootReturnMismatch {
		t.Fatalf("root return differing from the committed value: verified = %d, want 2", got)
	}
	unchecked := invTxV4(t, true, stream...)
	if got := runInv(unchecked).Invocations[0].RootReturnVerified; got != rootReturnUnchecked {
		t.Fatalf("no result hash: verified = %d, want 0", got)
	}
}
