package timescale

import (
	"context"
	"fmt"
	"time"
)

const tradePairDaysTriggerInstalled = `
SELECT EXISTS (
    SELECT 1 FROM pg_trigger
     WHERE tgrelid = 'trades'::regclass AND tgname = 'trade_pair_days_track' AND NOT tgisinternal AND tgenabled IN ('O', 'A'))`

// TradePairDaysTriggerInstalled reports whether the trigger that keeps trade_pair_days fires for ordinary writes to trades;
// a disabled or replica-only trigger does not.
func (s *Store) TradePairDaysTriggerInstalled(ctx context.Context) (bool, error) {
	var ok bool
	if err := s.db.QueryRowContext(ctx, tradePairDaysTriggerInstalled).Scan(&ok); err != nil {
		return false, fmt.Errorf("timescale: trade_pair_days trigger: %w", err)
	}
	return ok, nil
}

// tradePairDaysMissing is each market's latest UTC day among trades in [$1, $2) that no stored row covers.
const tradePairDaysMissing = `
SELECT t.base_asset, t.quote_asset, max((t.ts AT TIME ZONE 'UTC')::date) AS day
  FROM trades t
 WHERE t.ts >= $1 AND t.ts < $2
 GROUP BY t.base_asset, t.quote_asset
HAVING NOT EXISTS (
    SELECT 1 FROM trade_pair_days d
     WHERE d.base_asset = t.base_asset AND d.quote_asset = t.quote_asset
       AND d.day >= max((t.ts AT TIME ZONE 'UTC')::date))`

const (
	tradePairDaysBuildInsert = `INSERT INTO trade_pair_days (base_asset, quote_asset, day)` + tradePairDaysMissing
	tradePairDaysBuildCount  = `SELECT count(*) FROM (` + tradePairDaysMissing + `) missing`
)

// BuildTradePairDays records, for trades in [from, to), each market's latest day that trade_pair_days does not cover, and
// returns how many rows that is; without write it only counts. Bound the range to one chunk: it reads every trade in it.
func (s *Store) BuildTradePairDays(ctx context.Context, from, to time.Time, write bool) (int64, error) {
	if !write {
		var n int64
		if err := s.db.QueryRowContext(ctx, tradePairDaysBuildCount, from.UTC(), to.UTC()).Scan(&n); err != nil {
			return 0, fmt.Errorf("timescale: count trade_pair_days [%s, %s): %w", from.Format(time.RFC3339), to.Format(time.RFC3339), err)
		}
		return n, nil
	}
	res, err := s.db.ExecContext(ctx, tradePairDaysBuildInsert, from.UTC(), to.UTC())
	if err != nil {
		return 0, fmt.Errorf("timescale: build trade_pair_days [%s, %s): %w", from.Format(time.RFC3339), to.Format(time.RFC3339), err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("timescale: build trade_pair_days rows: %w", err)
	}
	return n, nil
}

// MarkTradePairDaysBuilt records that trade_pair_days covers every stored trade; call it only after a build walked all of trades.
func (s *Store) MarkTradePairDaysBuilt(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, `INSERT INTO trade_pair_days_built DEFAULT VALUES ON CONFLICT DO NOTHING`); err != nil {
		return fmt.Errorf("timescale: mark trade_pair_days built: %w", err)
	}
	return nil
}
