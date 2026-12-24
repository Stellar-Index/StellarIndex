package chops

import (
	"context"
	"fmt"

	"github.com/Stellar-Index/StellarIndex/internal/storage/clickhouse"
)

// genesisLedger is the first ledger a lake holds: the ledger export starts at 2 because the network's genesis ledger 1
// has no close meta. A genesis-to-tip claim is a run from here to the contiguous tip.
const genesisLedger = 2

// contiguousLakeTip is clickhouse.ContiguousWatermark, a var so the bound
// resolution is testable without a live lake.
var contiguousLakeTip = clickhouse.ContiguousWatermark

// resolveHistoryTop resolves the contiguous tip and, for an open-ended run, refuses one short of the raw lake max: a completion mark
// vouches for the whole table, so ledgers above a hole that landed before the run would be marked but missing. The raw max is read
// first, so a ledger landing in between is no hole.
func resolveHistoryTop(ctx context.Context, chAddr string, from, to uint32) (uint32, error) {
	var newest uint32
	if to == 0 {
		m, err := lakeMaxLedger(ctx, chAddr)
		if err != nil {
			return 0, fmt.Errorf("resolve the newest lake ledger: %w", err)
		}
		newest = m
	}
	top, err := resolveProofTop(ctx, chAddr, from, to)
	if err != nil {
		return 0, err
	}
	if top < newest {
		return 0, fmt.Errorf("the lake is not contiguous: stellar.ledgers is missing ledger %d below its max %d (an unhealed hole); heal it with ch-live-catchup and re-run",
			top+1, newest)
	}
	return top, nil
}

// resolveBackfillTop resolves the inclusive upper ledger against the lake's CONTIGUOUS tip from `from`, never its raw max: the LiveSink
// drops whole ledgers under buffer pressure, so a pass across such a hole reports done. An explicit to above the tip is refused, not
// clamped.
func resolveBackfillTop(ctx context.Context, chAddr string, from, to uint32) (uint32, error) {
	tip, err := contiguousLakeTip(ctx, chAddr, from)
	if err != nil {
		return 0, fmt.Errorf("resolve contiguous lake tip from ledger %d: %w", from, err)
	}
	if tip < from {
		return 0, fmt.Errorf("the lake is not contiguous at -from %d: stellar.ledgers is missing ledger %d (an unhealed hole, or ingest has not reached it); heal it with ch-live-catchup and re-run",
			from, from)
	}
	if to == 0 {
		return tip, nil
	}
	if to > tip {
		return 0, fmt.Errorf("-to %d is above the contiguous lake tip %d: stellar.ledgers is missing ledger %d (an unhealed hole, or ingest has not reached it); heal it with ch-live-catchup and re-run, or pass -to %d to fill only the contiguous prefix",
			to, tip, tip+1, tip)
	}
	return to, nil
}
