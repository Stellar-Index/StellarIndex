package clickhouse

import (
	"crypto/sha256"

	"github.com/stellar/go-stellar-sdk/ingest"
	"github.com/stellar/go-stellar-sdk/xdr"
)

// invokesContract reports a tx whose operation is an InvokeHostFunction calling a contract: executing it always emits a
// top-level fn_call when diagnostics are on.
func invokesContract(env xdr.TransactionEnvelope) bool {
	for _, op := range env.Operations() {
		ihf, ok := op.Body.GetInvokeHostFunctionOp()
		if ok && ihf.HostFunction.Type == xdr.HostFunctionTypeHostFunctionTypeInvokeContract {
			return true
		}
	}
	return false
}

// rootReturnVerified is 1 when the meta's return value and contract events hash to the consensus
// InvokeHostFunctionResult success (sha256 of InvokeHostFunctionSuccessPreImage) and the root call's fn_return value is
// that same return value; 0 when it does not match or cannot be checked.
func rootReturnVerified(tx ingest.LedgerTransaction, rootReturnB64 string) uint8 {
	want, ok := successHash(tx)
	if !ok {
		return 0
	}
	rv, events, ok := sorobanReturnAndEvents(tx.UnsafeMeta)
	if !ok {
		return 0
	}
	raw, err := (xdr.InvokeHostFunctionSuccessPreImage{ReturnValue: rv, Events: events}).MarshalBinary()
	if err != nil || sha256.Sum256(raw) != [32]byte(want) {
		return 0
	}
	if enc, ok := scvalB64(rv); !ok || enc != rootReturnB64 {
		return 0
	}
	return 1
}

func successHash(tx ingest.LedgerTransaction) (xdr.Hash, bool) {
	results, ok := tx.Result.OperationResults()
	if !ok || len(results) != 1 {
		return xdr.Hash{}, false
	}
	tr, ok := results[0].GetTr()
	if !ok {
		return xdr.Hash{}, false
	}
	ihf, ok := tr.GetInvokeHostFunctionResult()
	if !ok {
		return xdr.Hash{}, false
	}
	return ihf.GetSuccess()
}

func sorobanReturnAndEvents(meta xdr.TransactionMeta) (xdr.ScVal, []xdr.ContractEvent, bool) {
	switch meta.V {
	case 3:
		if meta.V3 != nil && meta.V3.SorobanMeta != nil {
			return meta.V3.SorobanMeta.ReturnValue, meta.V3.SorobanMeta.Events, true
		}
	case 4:
		m := meta.V4
		if m != nil && m.SorobanMeta != nil && m.SorobanMeta.ReturnValue != nil && len(m.Operations) == 1 {
			return *m.SorobanMeta.ReturnValue, m.Operations[0].Events, true
		}
	}
	return xdr.ScVal{}, nil, false
}
