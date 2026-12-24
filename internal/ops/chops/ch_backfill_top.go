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

// resolveHistoryTop is resolveBackfillTop for a genesis-to-tip run whose completion marks a table as whole. It refuses a lake with a hole:
// the run would stop below it, and the ledgers above it that were loaded before the table's views existed would be marked but missing.
func resolveHistoryTop(ctx context.Context, chAddr string) (uint32, error) {
	newest, err := lakeMaxLedger(ctx, chAddr) // read before the tip, so a ledger landing in between is no hole
	if err != nil {
		return 0, fmt.Errorf("resolve the newest lake ledger: %w", err)
	}
	tip, err := resolveBackfillTop(ctx, chAddr, genesisLedger, 0)
	if err != nil {
		return 0, err
	}
	if tip < newest {
		return 0, fmt.Errorf("stellar.ledgers is missing ledger %d but reaches %d: a full run would mark history it did not fill; heal the hole with ch-live-catchup and re-run, or pass -to %d to fill the prefix without the marker",
			tip+1, newest, tip)
	}
	return tip, nil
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
