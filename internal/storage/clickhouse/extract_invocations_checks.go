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

// root_return_verified values.
const (
	rootReturnUnchecked uint8 = 0
	rootReturnVerified1 uint8 = 1
	rootReturnMismatch  uint8 = 2
)

// rootReturnVerified checks the meta's return value and contract events against the consensus InvokeHostFunctionResult
// success hash (sha256 of InvokeHostFunctionSuccessPreImage), then the root call's fn_return value against that return
// value: verified when both match, mismatch when either differs, unchecked when the tx lacks the inputs.
func rootReturnVerified(tx ingest.LedgerTransaction, rootReturnB64 string) uint8 {
	want, ok := successHash(tx)
	if !ok {
		return rootReturnUnchecked
	}
	rv, events, ok := sorobanReturnAndEvents(tx.UnsafeMeta)
	if !ok {
		return rootReturnUnchecked
	}
	raw, err := (xdr.InvokeHostFunctionSuccessPreImage{ReturnValue: rv, Events: events}).MarshalBinary()
	enc, encOK := scvalB64(rv)
	if err != nil || !encOK {
		return rootReturnUnchecked
	}
	if sha256.Sum256(raw) != [32]byte(want) || enc != rootReturnB64 {
		return rootReturnMismatch
	}
	return rootReturnVerified1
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
