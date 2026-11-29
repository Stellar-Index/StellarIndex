package clickhouse

import (
	"crypto/sha256"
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
	results := []xdr.OperationResult{{Code: xdr.OperationResultCodeOpInner, Tr: &xdr.OperationResultTr{
		Type: xdr.OperationTypeInvokeHostFunction,
		InvokeHostFunctionResult: &xdr.InvokeHostFunctionResult{
			Code: xdr.InvokeHostFunctionResultCodeInvokeHostFunctionSuccess, Success: &hash,
		},
	}}}
	tx.Result.Result.Result.Results = &results
	return tx
}

func TestExtractInvocations_RootReturnVerifiedAgainstResultHash(t *testing.T) {
	rv := u32Val(99)
	events := []xdr.ContractEvent{gateContractEvent(t)}
	raw, err := (xdr.InvokeHostFunctionSuccessPreImage{ReturnValue: rv, Events: events}).MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	good := xdr.Hash(sha256.Sum256(raw))
	stream := []xdr.DiagnosticEvent{fnCall(nil, 0xA, "f", u32Val(0)), fnReturn(0xA, "f", rv)}

	if got := runInv(successResultTx(t, rv, events, good, stream...)).Invocations[0].RootReturnVerified; got != 1 {
		t.Fatalf("matching hash and return: verified = %d, want 1", got)
	}
	if got := runInv(successResultTx(t, rv, events, xdr.Hash{1}, stream...)).Invocations[0].RootReturnVerified; got != 0 {
		t.Fatal("a hash mismatch was reported verified")
	}
	other := []xdr.DiagnosticEvent{fnCall(nil, 0xA, "f", u32Val(0)), fnReturn(0xA, "f", u32Val(7))}
	if got := runInv(successResultTx(t, rv, events, good, other...)).Invocations[0].RootReturnVerified; got != 0 {
		t.Fatal("a root return differing from the committed value was reported verified")
	}
}
