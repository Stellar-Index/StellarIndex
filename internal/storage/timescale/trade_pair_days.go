package timescale

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/canonical"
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

// tradePairLatestDay reads whether trade_pair_days is complete (marked built, trigger still firing) and the market's latest
// recorded day in either stored direction.
const tradePairLatestDay = `
SELECT EXISTS (SELECT 1 FROM trade_pair_days_built) AND (` + tradePairDaysTriggerInstalled + `),
       (SELECT max(day) FROM (
           (SELECT day FROM trade_pair_days WHERE base_asset = $1 AND quote_asset = $2 ORDER BY day DESC LIMIT 1)
           UNION ALL
           (SELECT day FROM trade_pair_days WHERE base_asset = $2 AND quote_asset = $1 ORDER BY day DESC LIMIT 1)) latest)`

// latestTradesByPairDay answers a [Store.LatestTradesForPair] call whose recent window held no trade from trade_pair_days
// instead of the long walk. ok is false when it cannot: the table is not marked built or its trigger is not firing, the lookup failed, the latest
// day reaches the recent window (a future-dated or unpriced trade raised it), or that day held fewer than limit rows.
//
// No trade is later than the latest recorded day, so with none in the recent window the newest trades are on that day:
// one day is read, not the whole bound. No recorded day at or after since means no trade in the bound.
func (s *Store) latestTradesByPairDay(ctx context.Context, p canonical.Pair, limit int, since, recent time.Time) ([]canonical.Trade, bool) {
	var (
		built bool
		day   sql.NullTime
	)
	if err := s.db.QueryRowContext(ctx, tradePairLatestDay, p.Base.String(), p.Quote.String()).Scan(&built, &day); err != nil {
		warnPairDayRead(ctx, "lookup", err)
		return nil, false
	}
	if !built {
		return nil, false
	}
	if !day.Valid {
		return nil, true
	}
	dayStart := time.Date(day.Time.Year(), day.Time.Month(), day.Time.Day(), 0, 0, 0, 0, time.UTC)
	dayEnd := dayStart.Add(24 * time.Hour)
	if !dayEnd.After(since) {
		return nil, true
	}
	if dayEnd.After(recent) {
		return nil, false
	}
	lower := dayStart
	if since.After(lower) {
		lower = since
	}
	out, err := s.latestTradesForPair(ctx, s.db, p, limit, lower, dayEnd)
	if err != nil {
		warnPairDayRead(ctx, "day read", err)
		return nil, false
	}
	// Short of limit, older days may rank, unless the read already started at the caller's bound.
	if len(out) < limit && lower.After(since) {
		return nil, false
	}
	return out, true
}

// warnPairDayRead logs a failed trade_pair_days read: the long walk still answers, so nothing else shows the fast path is off.
func warnPairDayRead(ctx context.Context, step string, err error) {
	now := time.Now().Unix()
	// At most one line a minute: a failure that persists repeats on every dormant-market read.
	if last := pairDayWarnedAt.Load(); ctx.Err() == nil && now-last >= 60 && pairDayWarnedAt.CompareAndSwap(last, now) {
		slog.Default().Warn("timescale: trade_pair_days read failed; using the long walk", "step", step, "err", err)
	}
}

var pairDayWarnedAt atomic.Int64
