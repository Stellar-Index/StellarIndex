package entrywalk

import (
	"github.com/stellar/go-stellar-sdk/ingest"
	"github.com/stellar/go-stellar-sdk/xdr"
)

// Block is one apply-phase change set in walk order; OpIndex is -1 for a transaction-level set.
type Block struct {
	Tx      int // index into the txs given to [ApplyBlocks]
	OpIndex int
	Changes xdr.LedgerEntryChanges
}

// ApplyBlocks returns the apply phase of every tx in stellar-core apply order, and how many txs carry a meta version it cannot walk.
// Core applies all of a parallel phase's TxChangesBefore ahead of its first operation (CAP-63), so a tx-by-tx walk would rank a later
// tx's sequence bump, holding the older balance, after an earlier tx's payment to the same account.
func ApplyBlocks(lcm xdr.LedgerCloseMeta, txs []ingest.LedgerTransaction) (blocks []Block, unsupported int) {
	ends := parallelPhaseEnds(lcm)
	var deferred []Block
	phaseEnd := 0
	for i := range txs {
		// Index is the 1-based processing index: a tx the reader could not read leaves a gap in txs, not in Index.
		end := 0
		if idx := int(txs[i].Index) - 1; idx >= 0 && idx < len(ends) {
			end = ends[idx]
		}
		if end != phaseEnd {
			blocks, deferred, phaseEnd = append(blocks, deferred...), nil, end
		}
		before, rest, ok := txBlocks(i, txs[i].UnsafeMeta)
		if !ok {
			unsupported++
			continue
		}
		blocks = append(blocks, before)
		if end > 0 {
			deferred = append(deferred, rest...)
		} else {
			blocks = append(blocks, rest...)
		}
	}
	return append(blocks, deferred...), unsupported
}

func txBlocks(tx int, meta xdr.TransactionMeta) (before Block, rest []Block, ok bool) {
	var after xdr.LedgerEntryChanges
	switch meta.V {
	case 3:
		v3 := meta.MustV3()
		before = Block{Tx: tx, OpIndex: -1, Changes: v3.TxChangesBefore}
		for op := range v3.Operations {
			rest = append(rest, Block{Tx: tx, OpIndex: op, Changes: v3.Operations[op].Changes})
		}
		after = v3.TxChangesAfter
	case 4:
		v4 := meta.MustV4()
		before = Block{Tx: tx, OpIndex: -1, Changes: v4.TxChangesBefore}
		for op := range v4.Operations {
			rest = append(rest, Block{Tx: tx, OpIndex: op, Changes: v4.Operations[op].Changes})
		}
		after = v4.TxChangesAfter
	default:
		return Block{}, nil, false
	}
	return before, append(rest, Block{Tx: tx, OpIndex: -1, Changes: after}), true
}

// parallelPhaseEnds maps each processing index to one past its phase's last tx, or 0 when that phase is sequential.
func parallelPhaseEnds(lcm xdr.LedgerCloseMeta) []int {
	var set xdr.GeneralizedTransactionSet
	switch lcm.V {
	case 1:
		set = lcm.MustV1().TxSet
	case 2:
		set = lcm.MustV2().TxSet
	}
	if set.V1TxSet == nil {
		return nil
	}
	var ends []int
	for _, phase := range set.V1TxSet.Phases {
		n, end := phaseTxCount(phase), 0
		if phase.ParallelTxsComponent != nil {
			end = len(ends) + n
		}
		for range n {
			ends = append(ends, end)
		}
	}
	return ends
}

func phaseTxCount(phase xdr.TransactionPhase) int {
	n := 0
	if phase.V0Components != nil {
		for _, c := range *phase.V0Components {
			if c.TxsMaybeDiscountedFee != nil {
				n += len(c.TxsMaybeDiscountedFee.Txs)
			}
		}
	}
	if phase.ParallelTxsComponent != nil {
		for _, stage := range phase.ParallelTxsComponent.ExecutionStages {
			for _, cluster := range stage {
				n += len(cluster)
			}
		}
	}
	return n
}
