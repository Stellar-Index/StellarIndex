package main

import (
	"context"
	"errors"
	"fmt"

	"github.com/Stellar-Index/StellarIndex/internal/storage/timescale"
)

// resumeOverlapLedgers is how far below the cursor every restart re-walks, about a minute of ledgers. Writers the
// ledger marks do not track (the raw event sink, the census) trail the cursor by about a second, so a hard kill can
// leave the cursor past rows they never wrote; the re-walk writes them. Row writes are idempotent; the additive
// diagnostics (decoder_stats_5m, discovered_assets.event_count) count the re-walked ledgers twice, hence a short overlap.
const resumeOverlapLedgers = 12

// resolveResume returns the ledger to start walking at and the ledger the persisted cursor covers. With a cursor the
// walk starts [resumeOverlapLedgers] below cursor+1, never below the cursor's first ledger; a first start has no overlap.
func resolveResume(ctx context.Context, store cursorReader, backfillFrom uint32) (from, covered uint32, err error) {
	next, err := resolveStartLedger(ctx, store, backfillFrom)
	if err != nil {
		return 0, 0, err
	}
	c, err := store.GetCursor(ctx, cursorSource, "")
	switch {
	case errors.Is(err, timescale.ErrNotFound):
		return next, next - 1, nil
	case err != nil:
		return 0, 0, fmt.Errorf("load cursor: %w", err)
	}
	floor := c.FirstLedger
	if floor == 0 {
		// No recorded first ledger: nothing proves ledgers below the cursor exist to re-walk.
		floor = next
	}
	from = next
	if from > resumeOverlapLedgers {
		from -= resumeOverlapLedgers
	} else {
		from = 1
	}
	return min(max(from, floor), next), c.LastLedger, nil
}
