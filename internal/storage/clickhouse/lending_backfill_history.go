package clickhouse

import (
	"context"
	"fmt"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/scval"
)

// backfillMaxChanges caps one window's flag changes; the flag is set at creation and cleared once funding starts.
const backfillMaxChanges = 1000

// BackstopBackfillChange is the Backfill flag at the close of an hour in which it changed; Value is nil for a removal
// or an entry that does not decode.
type BackstopBackfillChange struct {
	CloseTime time.Time
	Value     *bool
}

// BackstopBackfillHistory is a Blend backstop's Backfill flag over (From, To]. Seed is the flag in force when the window
// opens, nil when none is recorded at or before From (the key not walked, or not yet written) or it does not decode.
// Coverage bounds the hours read: a change after it is not seen.
type BackstopBackfillHistory struct {
	Coverage LendingHistoryCoverage
	Seed     *bool
	Changes  []BackstopBackfillChange
}

// BackstopBackfillHistory reads a Blend backstop's Backfill flag history from lending_state_hourly.
func (r *ExplorerReader) BackstopBackfillHistory(ctx context.Context, backstop string, from, to time.Time) (BackstopBackfillHistory, error) {
	id, err := contractIDFromStrkey(backstop)
	if err != nil {
		return BackstopBackfillHistory{}, fmt.Errorf("clickhouse: backstop id %q: %w", backstop, err)
	}
	key, err := contractDataScKeyXDR(id, symbolScVal(emisKindBackfill))
	if err != nil {
		return BackstopBackfillHistory{}, err
	}
	cov, err := r.lendingHistoryCoverage(ctx)
	if err != nil {
		return BackstopBackfillHistory{}, err
	}
	seed, rng, err := r.readSeries(ctx, backstop, []string{key}, LendingHistoryQuery{From: from, To: to, MaxPoints: backfillMaxChanges}, cov)
	if err != nil {
		return BackstopBackfillHistory{}, err
	}
	out := BackstopBackfillHistory{Coverage: cov}
	if len(seed) > 0 {
		out.Seed = backfillFlag(seed[0].entry)
	}
	for _, row := range rng {
		out.Changes = append(out.Changes, BackstopBackfillChange{CloseTime: row.close, Value: backfillFlag(row.entry)})
	}
	return out, nil
}

func backfillFlag(entry string) *bool {
	v, ok := contractDataValue(entry)
	if !ok {
		return nil
	}
	b, err := scval.AsBool(v)
	if err != nil {
		return nil
	}
	return &b
}
