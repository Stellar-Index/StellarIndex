package timescale

import (
	"context"
	"database/sql"
	"fmt"
	"math/big"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/canonical"
	"github.com/Stellar-Index/StellarIndex/internal/obs"
)

// FXFixing is one fx_fixings row (migration 0193): a vendor-time FX bar, units of Ticker per 1 USD. RateUSD is exact NUMERIC text on write and read.
type FXFixing struct {
	Ticker     string
	Grain      string // FXGrainHour or FXGrainDay
	BarStart   time.Time
	BarEnd     time.Time
	RateUSD    string
	Source     string
	Generation int64
	BindsAt    time.Time // zero = NULL: binds from BarEnd ([FXFixing.Effective])
	Provider   string    // the provider-series row's contributor, or a cross peg's anchor's; "" = NULL
}

// fx_fixings grains.
const (
	FXGrainHour = "1h"
	FXGrainDay  = "1d"
)

// FXFixingLag separates a closed bucket end E from the newest bar it may bind, so every region holds a bar before any bucket that binds it is served (bar T is seen closed at T+delta, delta <= 1h + settle).
const FXFixingLag = 3 * time.Hour

// fxFixingWriteTimeout caps one batch txn; the API cache's delta load re-reads this far back, so every writer must stay inside it.
const fxFixingWriteTimeout = 20 * time.Second

// FX resolutions on the wire.
const (
	FXResolutionHourly = "hourly"
	FXResolutionDaily  = "daily"
)

// FXFixingBinding is what one ticker binds to at a bucket end: an fx_fixings row, or on the daily arm (no fixings) an fx_quotes day as a daily bar.
type FXFixingBinding struct {
	FXFixing
	Resolution string // FXResolutionHourly or FXResolutionDaily
}

// InsertFXFixingBatch appends rows at the store's derive generation and reports how many were new; existing rows at that generation are untouched so a generation-0 re-run cannot revert a higher-generation correction.
func (s *Store) InsertFXFixingBatch(ctx context.Context, rows []FXFixing) (int64, error) {
	if len(rows) == 0 {
		return 0, nil
	}
	n := len(rows)
	tickers, grains, rates, sources := make([]string, n), make([]string, n), make([]string, n), make([]string, n)
	starts, ends := make([]time.Time, n), make([]time.Time, n)
	binds, providers := make([]*time.Time, n), make([]*string, n)
	for i, r := range rows {
		if r.Ticker == "" || r.RateUSD == "" {
			return 0, fmt.Errorf("timescale: InsertFXFixingBatch: row %d has no ticker or rate", i)
		}
		tickers[i], grains[i], rates[i], sources[i] = r.Ticker, r.Grain, r.RateUSD, r.Source
		starts[i], ends[i] = r.BarStart.UTC(), r.BarEnd.UTC()
		if !r.BindsAt.IsZero() {
			b := r.BindsAt.UTC()
			binds[i] = &b
		}
		if r.Provider != "" {
			providers[i] = &rows[i].Provider
		}
	}
	// late counts new rows with a binds_at already more than the fixing lag behind the commit clock: a bucket end some region
	// may have served before the row existed now binds it, so regions can disagree about that bucket.
	const stmt = `
		WITH ins AS (
			INSERT INTO fx_fixings (ticker, grain, bar_start, bar_end, rate_usd, source, generation, binds_at, provider)
			SELECT u.ticker, u.grain, u.bar_start, u.bar_end, u.rate::numeric, u.source, $7::bigint, u.binds_at, u.provider
			  FROM unnest($1::text[], $2::text[], $3::timestamptz[], $4::timestamptz[], $5::text[], $6::text[],
			              $8::timestamptz[], $9::text[])
			       AS u(ticker, grain, bar_start, bar_end, rate, source, binds_at, provider)
			ON CONFLICT (ticker, grain, bar_start, generation) DO NOTHING
			RETURNING binds_at
		)
		SELECT count(*), count(*) FILTER (WHERE binds_at < now() - $10::interval) FROM ins
	`
	ctx, cancel := context.WithTimeout(ctx, fxFixingWriteTimeout)
	defer cancel()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("timescale: InsertFXFixingBatch begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, fmt.Sprintf("SET LOCAL statement_timeout = '%d'", fxFixingWriteTimeout.Milliseconds())); err != nil {
		return 0, fmt.Errorf("timescale: InsertFXFixingBatch statement_timeout: %w", err)
	}
	var inserted, late int64
	if err := tx.QueryRowContext(ctx, stmt, tickers, grains, starts, ends, rates, sources, s.deriveGeneration, binds, providers,
		pgInterval(FXFixingLag)).Scan(&inserted, &late); err != nil {
		return 0, fmt.Errorf("timescale: InsertFXFixingBatch: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("timescale: InsertFXFixingBatch commit: %w", err)
	}
	obs.FXFixingsLateInsertsTotal.Add(float64(late))
	return inserted, nil
}

// fxFixingAtOrBeforeSelect: per ticker, greatest effective time (binds_at, else bar_end) <= cutoff within its grain's max age
// ($3 hourly, $5 daily); ties go hourly over daily, then highest generation, then latest bar; excluded sources ($4) and labels
// made only of excluded parts ($7) never bind. Parameters are cast
// (untyped beside an interval fails operator resolution). The bar_start bounds let the planner exclude chunks and the bar_end
// bounds range-scan (ticker, bar_end DESC); both are redundant because binds_at lies in [bar_start, bar_end + settle ($6)].
const fxFixingAtOrBeforeSelect = `
	SELECT DISTINCT ON (ticker)
	       ticker, grain, bar_start, bar_end, rate_usd::text, source, generation, binds_at, COALESCE(provider, '')
	  FROM fx_fixings
	 WHERE ticker = ANY($1::text[])
	   AND COALESCE(binds_at, bar_end) <= $2::timestamptz
	   AND COALESCE(binds_at, bar_end) >  $2::timestamptz
	       - CASE WHEN grain = '1d' THEN $5::interval ELSE $3::interval END
	   AND bar_start <= $2::timestamptz
	   AND bar_start >  $2::timestamptz - GREATEST($3::interval, $5::interval) - $6::interval - interval '1 day'
	   AND bar_end   <= $2::timestamptz + interval '1 day'
	   AND bar_end   >  $2::timestamptz - GREATEST($3::interval, $5::interval) - $6::interval
	   AND source <> ALL($4::text[])
	   AND NOT (source <> '' AND string_to_array(source, '+') <@ $7::text[])
	 ORDER BY ticker, COALESCE(binds_at, bar_end) DESC, grain DESC, generation DESC, bar_start DESC
`

// FXFixingAtOrBefore binds each ticker's FX leg for a closed bucket ending at e: the fixing with the greatest bar_end <= e - [FXFixingLag] within maxAge, else the fx_quotes day one day earlier.
func (s *Store) FXFixingAtOrBefore(ctx context.Context, tickers []string, e time.Time, maxAge time.Duration) (map[string]FXFixingBinding, error) {
	return s.FXFixingAtOrBeforeUnder(ctx, s.FXReadPolicy(), tickers, e, maxAge)
}

// FXFixingAtOrBeforeUnder is [Store.FXFixingAtOrBefore] under policy p, read once by the caller, so a request that straddles
// forex.switch_at binds and labels its legs under one policy.
func (s *Store) FXFixingAtOrBeforeUnder(ctx context.Context, p FXReadPolicy, tickers []string, e time.Time, maxAge time.Duration) (map[string]FXFixingBinding, error) {
	out := make(map[string]FXFixingBinding, len(tickers))
	if len(tickers) == 0 {
		return out, nil
	}
	cutoff := e.UTC().Add(-FXFixingLag)
	fixings, err := s.fxFixingRowsAtOrBefore(ctx, p, tickers, cutoff, maxAge)
	if err != nil {
		return nil, err
	}
	for t, f := range fixings {
		out[t] = FXFixingBinding{FXFixing: f, Resolution: fxResolution(f.Grain)}
	}
	var missing []string
	for _, t := range tickers {
		if _, ok := out[t]; !ok {
			missing = append(missing, t)
		}
	}
	if len(missing) == 0 {
		return out, nil
	}
	if err := s.fxFixingDailyArm(ctx, p, missing, cutoff, out); err != nil {
		return nil, err
	}
	// One bound for every arm: a leg that took effect its grain's max age or more before cutoff is withheld, not served.
	for t, b := range out {
		if !b.Effective().After(cutoff.Add(-p.MaxAgeFor(b.Grain, maxAge))) {
			delete(out, t)
		}
	}
	return out, nil
}

// fxFixingRowsAtOrBefore runs [fxFixingAtOrBeforeSelect] for tickers at
// cutoff; a ticker with no row in (cutoff − maxAge, cutoff] is absent.
func (s *Store) fxFixingRowsAtOrBefore(ctx context.Context, p FXReadPolicy, tickers []string, cutoff time.Time, maxAge time.Duration) (map[string]FXFixing, error) {
	rows, err := s.db.QueryContext(ctx, fxFixingAtOrBeforeSelect, tickers, cutoff.UTC(), pgInterval(maxAge), p.excluded(),
		pgInterval(p.dailyAge(maxAge)), pgInterval(FXMaxSettle), p.dailyPartsExcluded())
	if err != nil {
		return nil, fmt.Errorf("timescale: fx_fixings at or before: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := make(map[string]FXFixing, len(tickers))
	for rows.Next() {
		f, err := scanFXFixing(rows)
		if err != nil {
			return nil, fmt.Errorf("timescale: fx_fixings at or before scan: %w", err)
		}
		out[f.Ticker] = f
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("timescale: fx_fixings at or before rows: %w", err)
	}
	return out, nil
}

// fxFixingStoreMaxAge bounds the fixings arm of [Store.FXQuoteAtOrBefore]; matches the API's default cross max age (same weekend carry).
const fxFixingStoreMaxAge = 76 * time.Hour

// fxFixingSnapAtOrBefore prices the pair from each leg's fixing at or before cutoff - lag; [ErrNoFXQuote] unless every leg has one.
func (s *Store) fxFixingSnapAtOrBefore(ctx context.Context, pair canonical.Pair, cutoff time.Time) (*big.Rat, time.Time, string, error) {
	tickers := fxSnapTickers(pair)
	if len(tickers) == 0 {
		return nil, time.Time{}, "", ErrNoFXQuote
	}
	fixings, err := s.fxFixingRowsAtOrBefore(ctx, s.FXReadPolicy(), tickers, cutoff.Add(-FXFixingLag), fxFixingStoreMaxAge)
	if err != nil {
		return nil, time.Time{}, "", err
	}
	rows := make(map[string]fxSnapRow, len(fixings))
	for t, f := range fixings {
		rows[t] = fxSnapRow{Bucket: f.Effective(), RateUSD: f.RateUSD, Source: f.Source}
	}
	return fxSnapFromRows(pair, rows)
}

// fxFixingDailyArm binds the era before fixings: a ticker takes it iff cutoff precedes its first fixing's bar_end or it has none.
func (s *Store) fxFixingDailyArm(ctx context.Context, p FXReadPolicy, tickers []string, cutoff time.Time, out map[string]FXFixingBinding) error {
	firsts, err := s.fxFixingFirstBarEnds(ctx, p, tickers)
	if err != nil {
		return err
	}
	var daily []string
	for _, t := range tickers {
		if first, ok := firsts[t]; !ok || cutoff.Before(first) {
			daily = append(daily, t)
		}
	}
	if len(daily) == 0 {
		return nil
	}
	// A grouped-daily row closes at bucket + 24h, so the day that closed by
	// cutoff is the one bucketed at cutoff − 24h or earlier.
	quotes, err := s.fxQuotesRowsAtOrBefore(ctx, p, daily, cutoff.Add(-24*time.Hour))
	if err != nil {
		return err
	}
	for t, q := range quotes {
		src := q.Source
		if src == "" {
			src = fxQuotesSourceLabel
		}
		out[t] = FXFixingBinding{
			FXFixing: FXFixing{
				Ticker: t, Grain: FXGrainDay, BarStart: q.Bucket, BarEnd: q.Bucket.Add(24 * time.Hour),
				RateUSD: q.RateUSD, Source: src,
			},
			Resolution: FXResolutionDaily,
		}
	}
	return nil
}

// fxFixingFirstBarEnds returns each fixed ticker's earliest bar_end; ordering on the partition column lets the scan stop at the first
// chunk.
func (s *Store) fxFixingFirstBarEnds(ctx context.Context, p FXReadPolicy, tickers []string) (map[string]time.Time, error) {
	const q = `
		SELECT t.ticker, f.effective
		  FROM unnest($1::text[]) AS t(ticker)
		  CROSS JOIN LATERAL (
		        SELECT COALESCE(binds_at, bar_end) AS effective FROM fx_fixings
		         WHERE ticker = t.ticker
		           AND source <> ALL($2::text[])
		           AND NOT (source <> '' AND string_to_array(source, '+') <@ $3::text[])
		         ORDER BY bar_start ASC, bar_end ASC
		         LIMIT 1) f
	`
	rows, err := s.db.QueryContext(ctx, q, tickers, p.excluded(), p.dailyPartsExcluded())
	if err != nil {
		return nil, fmt.Errorf("timescale: fx_fixings first bar_end: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := make(map[string]time.Time, len(tickers))
	for rows.Next() {
		var t string
		var first time.Time
		if err := rows.Scan(&t, &first); err != nil {
			return nil, fmt.Errorf("timescale: fx_fixings first bar_end scan: %w", err)
		}
		out[t] = first
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("timescale: fx_fixings first bar_end rows: %w", err)
	}
	return out, nil
}

// LoadFXFixingWindow reads, in one snapshot, every row whose bar_end is at or after L − horizon and, when ingestedAfter is non-zero, that was ingested after it.
func (s *Store) LoadFXFixingWindow(ctx context.Context, horizon time.Duration, ingestedAfter time.Time) ([]FXFixing, time.Time, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return nil, time.Time{}, fmt.Errorf("timescale: LoadFXFixingWindow begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var loadedAt time.Time
	if err := tx.QueryRowContext(ctx, `SELECT statement_timestamp()`).Scan(&loadedAt); err != nil {
		return nil, time.Time{}, fmt.Errorf("timescale: LoadFXFixingWindow clock: %w", err)
	}
	floor := loadedAt.UTC().Add(-horizon)
	// bar_start bounds let the hypertable prune chunks; a bar is at most a
	// day wide.
	const q = `
		SELECT ticker, grain, bar_start, bar_end, rate_usd::text, source, generation, binds_at, COALESCE(provider, '')
		  FROM fx_fixings
		 WHERE bar_start >= $1::timestamptz - INTERVAL '1 day' - $4::interval
		   AND COALESCE(binds_at, bar_end) >= $1::timestamptz
		   AND ($2::timestamptz IS NULL OR ingested_at > $2::timestamptz)
		   AND source <> ALL($3::text[])
		   AND NOT (source <> '' AND string_to_array(source, '+') <@ $5::text[])
	`
	var after any
	if !ingestedAfter.IsZero() {
		after = ingestedAfter.UTC()
	}
	p := s.FXReadPolicy()
	rows, err := tx.QueryContext(ctx, q, floor, after, p.excluded(), pgInterval(FXMaxSettle), p.dailyPartsExcluded())
	if err != nil {
		return nil, time.Time{}, fmt.Errorf("timescale: LoadFXFixingWindow: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []FXFixing
	for rows.Next() {
		f, err := scanFXFixing(rows)
		if err != nil {
			return nil, time.Time{}, fmt.Errorf("timescale: LoadFXFixingWindow scan: %w", err)
		}
		out = append(out, f)
	}
	if err := rows.Err(); err != nil {
		return nil, time.Time{}, fmt.Errorf("timescale: LoadFXFixingWindow rows: %w", err)
	}
	return out, loadedAt.UTC(), nil
}

// FXFixingIngestSlack is how far before a previous load L a delta load must re-read ingested_at, since a row committed after L was stamped at most one write transaction earlier.
const FXFixingIngestSlack = fxFixingWriteTimeout

// scanFXFixing reads one row in the column order of the binding and window selects.
func scanFXFixing(rows *sql.Rows) (FXFixing, error) {
	var f FXFixing
	var binds sql.NullTime
	if err := rows.Scan(&f.Ticker, &f.Grain, &f.BarStart, &f.BarEnd, &f.RateUSD, &f.Source, &f.Generation, &binds, &f.Provider); err != nil {
		return FXFixing{}, err
	}
	f.BarStart, f.BarEnd = f.BarStart.UTC(), f.BarEnd.UTC()
	if binds.Valid {
		f.BindsAt = binds.Time.UTC()
	}
	return f, nil
}

func fxResolution(grain string) string {
	if grain == FXGrainDay {
		return FXResolutionDaily
	}
	return FXResolutionHourly
}

// pgInterval renders d as a Postgres interval literal in whole microseconds.
func pgInterval(d time.Duration) string {
	return fmt.Sprintf("%d microseconds", d.Microseconds())
}
