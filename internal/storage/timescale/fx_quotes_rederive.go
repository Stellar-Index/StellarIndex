package timescale

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strings"
	"time"
)

// FXQuoteText is an fx_quotes row to write as exact NUMERIC text.
type FXQuoteText struct {
	Bucket  time.Time
	Ticker  string
	RateUSD string
	Source  string
}

// FXRederiveCounts is one ticker's planned or applied change: originals archived, rows overwritten, rows inserted.
type FXRederiveCounts struct {
	Archive, Overwrite, Insert int
}

// FXRederiveOptions configures [Store.RederiveFXQuotes].
type FXRederiveOptions struct {
	// Run names the snapshot; re-running the same snapshot under the same Run resumes it.
	Run string
	// DecompressChunks allows changing rows in a compressed fx_quotes chunk: the compression policy is paused, and each such chunk
	// is decompressed, written in one transaction and recompressed. Without it a run that would touch one refuses before writing.
	DecompressChunks bool
}

// ErrFXRederiveCompressed is returned when the rows change a compressed fx_quotes chunk and DecompressChunks is unset.
var ErrFXRederiveCompressed = errors.New("timescale: fx re-derive changes compressed fx_quotes chunks")

const fxRederiveBatch = 5000

// fxQuotesChunksInRangeSelect is the trades chunk listing over fx_quotes.
var fxQuotesChunksInRangeSelect = strings.ReplaceAll(tradesChunksInRangeSelect, "'trades'", "'fx_quotes'")

// fxRederiveGroup is one commit: the rows inside one existing chunk, or one calendar month of rows no chunk holds yet.
type fxRederiveGroup struct {
	chunk *TradeChunk
	rows  []FXQuoteText
	plan  map[string]FXRederiveCounts
}

func (g fxRederiveGroup) changes() bool {
	for _, c := range g.plan {
		if c.Overwrite+c.Insert > 0 {
			return true
		}
	}
	return false
}

// PlanFXRederive reports, per ticker, what [Store.RederiveFXQuotes] would archive, overwrite and insert. It writes nothing.
func (s *Store) PlanFXRederive(ctx context.Context, run string, rows []FXQuoteText) (map[string]FXRederiveCounts, error) {
	groups, err := s.planFXRederive(ctx, run, rows)
	if err != nil {
		return nil, err
	}
	out := map[string]FXRederiveCounts{}
	for _, g := range groups {
		addFXCounts(out, g.plan)
	}
	return out, nil
}

// FXRederiveLockKey is the session advisory lock a running re-derive holds (pg_locks: locktype advisory, classid 0, this objid).
// Postgres releases it when the session ends, so a killed run never leaves it held.
const FXRederiveLockKey int64 = 1179144772

// RederiveFXQuotes overwrites fx_quotes with rows, one transaction per group, first copying every row it changes into
// fx_quotes_archive under the run. A row stored at a higher derive generation is left alone and not archived. An interrupted
// run is resumed by running it again: a group already applied plans no change and is skipped, and an original is archived once.
// It refuses while another run holds [FXRederiveLockKey], while the fx_quotes compression policy is paused, and while a chunk
// in range the policy would have compressed is decompressed, unless DecompressChunks lets it recompress that chunk first.
func (s *Store) RederiveFXQuotes(ctx context.Context, o FXRederiveOptions, rows []FXQuoteText) (out map[string]FXRederiveCounts, err error) {
	unlock, err := s.lockFXRederive(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, unlock()) }()
	pol, err := s.fxRederivePreflight(ctx, o, rows)
	if err != nil {
		return nil, err
	}
	groups, err := s.planFXRederive(ctx, o.Run, rows)
	if err != nil {
		return nil, err
	}
	var compressed []string
	for _, g := range groups {
		if g.chunk != nil && g.chunk.Compressed && g.changes() {
			compressed = append(compressed, g.chunk.String())
		}
	}
	if len(compressed) > 0 && !o.DecompressChunks {
		return nil, fmt.Errorf("%w: %s", ErrFXRederiveCompressed, strings.Join(compressed, ", "))
	}
	if len(compressed) > 0 && pol.job != 0 {
		if err := s.SetJobScheduled(ctx, pol.job, false); err != nil {
			return nil, err
		}
		defer func() { err = errors.Join(err, s.SetJobScheduled(context.WithoutCancel(ctx), pol.job, true)) }()
	}
	out = map[string]FXRederiveCounts{}
	for _, g := range groups {
		if !g.changes() {
			continue
		}
		applied, aerr := s.applyFXRederiveGroup(ctx, o.Run, g)
		if aerr != nil {
			return out, aerr
		}
		addFXCounts(out, applied)
	}
	return out, nil
}

func addFXCounts(dst, src map[string]FXRederiveCounts) {
	for t, c := range src {
		d := dst[t]
		d.Archive, d.Overwrite, d.Insert = d.Archive+c.Archive, d.Overwrite+c.Overwrite, d.Insert+c.Insert
		dst[t] = d
	}
}

func (s *Store) planFXRederive(ctx context.Context, run string, rows []FXQuoteText) ([]fxRederiveGroup, error) {
	if run == "" {
		return nil, errors.New("timescale: fx re-derive: empty run")
	}
	for i, r := range rows {
		if v, ok := new(big.Rat).SetString(r.RateUSD); r.Ticker == "" || !ok || v.Sign() <= 0 {
			return nil, fmt.Errorf("timescale: fx re-derive: row %d (%s %s) has no positive rate", i, r.Ticker, r.RateUSD)
		}
	}
	if len(rows) == 0 {
		return nil, nil
	}
	sorted := slices.Clone(rows)
	slices.SortStableFunc(sorted, func(a, b FXQuoteText) int { return a.Bucket.Compare(b.Bucket) })
	chunks, err := s.chunksInRange(ctx, "fx_quotes", fxQuotesChunksInRangeSelect, sorted[0].Bucket, sorted[len(sorted)-1].Bucket.Add(time.Nanosecond))
	if err != nil {
		return nil, err
	}
	groups := groupFXRederive(sorted, chunks)
	for i := range groups {
		if groups[i].plan, err = s.fxRederiveCounts(ctx, s.db, fxRederivePlanQuery, run, groups[i].rows); err != nil {
			return nil, err
		}
	}
	return groups, nil
}

// groupFXRederive splits bucket-sorted rows by the chunk holding them, else by calendar month.
func groupFXRederive(rows []FXQuoteText, chunks []TradeChunk) []fxRederiveGroup {
	var out []fxRederiveGroup
	var lastChunk *TradeChunk
	var lastMonth time.Time
	for _, r := range rows {
		var c *TradeChunk
		for i := range chunks {
			if !r.Bucket.Before(chunks[i].RangeStart) && r.Bucket.Before(chunks[i].RangeEnd) {
				c = &chunks[i]
				break
			}
		}
		b := r.Bucket.UTC()
		month := time.Date(b.Year(), b.Month(), 1, 0, 0, 0, 0, time.UTC)
		if len(out) == 0 || c != lastChunk || (c == nil && !month.Equal(lastMonth)) {
			out = append(out, fxRederiveGroup{chunk: c})
		}
		lastChunk, lastMonth = c, month
		out[len(out)-1].rows = append(out[len(out)-1].rows, r)
	}
	return out
}

// lockFXRederive takes [FXRederiveLockKey] on a dedicated session, refusing at once if another session holds it.
func (s *Store) lockFXRederive(ctx context.Context) (func() error, error) {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return nil, fmt.Errorf("timescale: fx re-derive lock: %w", err)
	}
	var got bool
	if err := conn.QueryRowContext(ctx, `SELECT pg_try_advisory_lock($1)`, FXRederiveLockKey).Scan(&got); err != nil || !got {
		_ = conn.Close()
		if err == nil {
			err = fmt.Errorf("another session holds advisory lock %d: an fx re-derive is already running", FXRederiveLockKey)
		}
		return nil, fmt.Errorf("timescale: fx re-derive lock: %w", err)
	}
	return func() error {
		_, err := conn.ExecContext(context.WithoutCancel(ctx), `SELECT pg_advisory_unlock($1)`, FXRederiveLockKey)
		if err != nil {
			// A pooled session would keep the lock; discarding it ends the session.
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		}
		return errors.Join(err, conn.Close())
	}, nil
}

// fxQuotesPolicy is the fx_quotes compression job (job 0: none) and the instant before which it compresses a chunk's end.
type fxQuotesPolicy struct {
	job       int
	scheduled bool
	cutoff    time.Time
}

func (s *Store) fxQuotesCompressionPolicy(ctx context.Context) (fxQuotesPolicy, error) {
	var p fxQuotesPolicy
	err := s.db.QueryRowContext(ctx, `SELECT job_id, scheduled, now() - (config->>'compress_after')::interval
		FROM timescaledb_information.jobs WHERE hypertable_name = 'fx_quotes' AND proc_name = 'policy_compression'`).
		Scan(&p.job, &p.scheduled, &p.cutoff)
	if errors.Is(err, sql.ErrNoRows) {
		return fxQuotesPolicy{}, nil
	}
	if err != nil {
		return fxQuotesPolicy{}, fmt.Errorf("timescale: fx_quotes compression policy: %w", err)
	}
	return p, nil
}

// fxRederivePreflight refuses a paused compression policy and handles leftover decompressed chunks; it returns the policy.
func (s *Store) fxRederivePreflight(ctx context.Context, o FXRederiveOptions, rows []FXQuoteText) (fxQuotesPolicy, error) {
	pol, err := s.fxQuotesCompressionPolicy(ctx)
	if err != nil {
		return pol, err
	}
	if pol.job != 0 && !pol.scheduled {
		return pol, fmt.Errorf("timescale: the fx_quotes compression policy (job %d) is paused, as a killed re-derive leaves it; "+
			"once nothing else needs it paused, run: SELECT alter_job(%d, scheduled => true);", pol.job, pol.job)
	}
	return pol, s.recompressFXLeftovers(ctx, o, pol, rows)
}

// recompressFXLeftovers handles chunks in the rows' range that are decompressed though the policy would have compressed them,
// as a killed run leaves them: recompressed under DecompressChunks, else refused by name.
func (s *Store) recompressFXLeftovers(ctx context.Context, o FXRederiveOptions, pol fxQuotesPolicy, rows []FXQuoteText) error {
	if pol.job == 0 || len(rows) == 0 {
		return nil
	}
	byBucket := func(a, b FXQuoteText) int { return a.Bucket.Compare(b.Bucket) }
	from, to := slices.MinFunc(rows, byBucket).Bucket, slices.MaxFunc(rows, byBucket).Bucket
	chunks, err := s.chunksInRange(ctx, "fx_quotes", fxQuotesChunksInRangeSelect, from, to.Add(time.Nanosecond))
	if err != nil {
		return err
	}
	var left []TradeChunk
	for _, c := range chunks {
		if !c.Compressed && c.RangeEnd.Before(pol.cutoff) {
			left = append(left, c)
		}
	}
	if len(left) > 0 && !o.DecompressChunks {
		names := make([]string, len(left))
		for i, c := range left {
			names[i] = c.String()
		}
		return fmt.Errorf("%w: %s are decompressed though older than the compression policy's age; "+
			"allow decompression to recompress them first", ErrFXRederiveCompressed, strings.Join(names, ", "))
	}
	for _, c := range left {
		if err := s.CompressTradesChunk(ctx, c); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) applyFXRederiveGroup(ctx context.Context, run string, g fxRederiveGroup) (applied map[string]FXRederiveCounts, err error) {
	if g.chunk != nil && g.chunk.Compressed {
		if err := s.DecompressTradesChunk(ctx, *g.chunk); err != nil {
			return nil, err
		}
		defer func() {
			if cerr := s.compressTradesChunk(context.WithoutCancel(ctx), ctx, *g.chunk); cerr != nil {
				err = errors.Join(err, fmt.Errorf("timescale: fx_quotes chunk %s is LEFT DECOMPRESSED: %w", g.chunk, cerr))
			}
		}()
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("timescale: fx re-derive begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if applied, err = s.fxRederiveCounts(ctx, tx, fxRederiveApplyQuery, run, g.rows); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("timescale: fx re-derive commit: %w", err)
	}
	return applied, nil
}

type fxQuerier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// fxRederiveCounts runs a per-ticker counting statement over rows in batches.
func (s *Store) fxRederiveCounts(ctx context.Context, q fxQuerier, stmt, run string, rows []FXQuoteText) (map[string]FXRederiveCounts, error) {
	out := map[string]FXRederiveCounts{}
	for lo := 0; lo < len(rows); lo += fxRederiveBatch {
		batch := rows[lo:min(lo+fxRederiveBatch, len(rows))]
		buckets, tickers, rates, sources := make([]time.Time, len(batch)), make([]string, len(batch)), make([]string, len(batch)), make([]string, len(batch))
		for i, r := range batch {
			buckets[i], tickers[i], rates[i], sources[i] = r.Bucket.UTC(), r.Ticker, r.RateUSD, r.Source
		}
		if err := scanFXCounts(ctx, q, out, stmt, buckets, tickers, rates, sources, run, s.deriveGeneration); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func scanFXCounts(ctx context.Context, q fxQuerier, out map[string]FXRederiveCounts, stmt string, args ...any) error {
	rs, err := q.QueryContext(ctx, stmt, args...)
	if err != nil {
		return fmt.Errorf("timescale: fx re-derive: %w", err)
	}
	defer func() { _ = rs.Close() }()
	got := map[string]FXRederiveCounts{}
	for rs.Next() {
		var t string
		var c FXRederiveCounts
		if err := rs.Scan(&t, &c.Archive, &c.Overwrite, &c.Insert); err != nil {
			return fmt.Errorf("timescale: fx re-derive scan: %w", err)
		}
		got[t] = c
	}
	if err := rs.Err(); err != nil {
		return fmt.Errorf("timescale: fx re-derive rows: %w", err)
	}
	addFXCounts(out, got)
	return nil
}

const fxRederiveCand = `
	WITH cand AS (
		SELECT * FROM unnest($1::timestamptz[], $2::text[], $3::numeric[], $4::text[]) AS u(bucket, ticker, rate, source)
	),
	cur AS (
		SELECT c.*, q.ticker IS NULL AS fresh,
		       q.ticker IS NOT NULL AND q.derive_generation <= $6
		         AND (q.rate_usd <> c.rate OR q.source IS DISTINCT FROM c.source) AS stale
		  FROM cand c LEFT JOIN fx_quotes q ON q.ticker = c.ticker AND q.bucket = c.bucket
	)`

// fxRederivePlanQuery counts what fxRederiveApplyQuery would do; an original the run already archived is not counted again.
const fxRederivePlanQuery = fxRederiveCand + `
	SELECT ticker,
	       count(*) FILTER (WHERE stale AND NOT EXISTS (SELECT 1 FROM fx_quotes_archive a
	                         WHERE a.ticker = cur.ticker AND a.bucket = cur.bucket AND a.archive_run = $5)),
	       count(*) FILTER (WHERE stale),
	       count(*) FILTER (WHERE fresh)
	  FROM cur GROUP BY ticker`

// fxRederiveApplyQuery archives and upserts in one statement. Every CTE reads the statement's one snapshot whatever its
// position, so the archive copies the values from before the upsert; the upsert skips a row already equal, so a resumed run rewrites nothing it finished.
const fxRederiveApplyQuery = fxRederiveCand + `,
	up AS (
		INSERT INTO fx_quotes (bucket, ticker, rate_usd, inverse_usd, source, derive_generation)
		SELECT c.bucket, c.ticker, c.rate, 1::numeric / c.rate, c.source, $6 FROM cand c
		ON CONFLICT (ticker, bucket) DO UPDATE
		   SET rate_usd = EXCLUDED.rate_usd, inverse_usd = EXCLUDED.inverse_usd,
		       source = EXCLUDED.source, derive_generation = EXCLUDED.derive_generation
		 WHERE fx_quotes.derive_generation <= EXCLUDED.derive_generation
		   AND (fx_quotes.rate_usd <> EXCLUDED.rate_usd OR fx_quotes.source IS DISTINCT FROM EXCLUDED.source)
		RETURNING ticker
	),
	arch AS (
		INSERT INTO fx_quotes_archive (bucket, ticker, rate_usd, inverse_usd, source, observed_at, derive_generation, archive_run)
		SELECT q.bucket, q.ticker, q.rate_usd, q.inverse_usd, q.source, q.observed_at, q.derive_generation, $5
		  FROM fx_quotes q JOIN cur c ON q.ticker = c.ticker AND q.bucket = c.bucket
		 WHERE c.stale
		ON CONFLICT (ticker, bucket, archive_run) DO NOTHING
		RETURNING ticker
	),
	n AS (
		SELECT ticker, 1 AS a, 0 AS w FROM arch
		UNION ALL SELECT ticker, 0, 1 FROM up
	)
	SELECT n.ticker, sum(n.a)::int, (sum(n.w) - coalesce(max(f.fresh), 0))::int, coalesce(max(f.fresh), 0)::int
	  FROM n LEFT JOIN (SELECT ticker, count(*) FILTER (WHERE fresh) AS fresh FROM cur GROUP BY ticker) f USING (ticker)
	 GROUP BY n.ticker`
