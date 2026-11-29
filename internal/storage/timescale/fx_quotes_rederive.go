package timescale

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"time"
)

// FXQuoteText is an fx_quotes row to write as exact NUMERIC text.
type FXQuoteText struct {
	Bucket  time.Time
	Ticker  string
	RateUSD string
	Source  string
}

// ErrFXRederiveApplied is returned when a run's archive rows already exist: re-applying would archive the re-derived values.
var ErrFXRederiveApplied = errors.New("timescale: fx re-derive run already applied")

const fxRederiveBatch = 5000

// RederiveFXQuotes overwrites fx_quotes with rows in one transaction, first copying every row it changes into
// fx_quotes_archive under run. Rows are written at the store's derive generation; a row stored at a higher one is left alone
// and not archived. It returns how many rows were archived and how many written.
func (s *Store) RederiveFXQuotes(ctx context.Context, run string, rows []FXQuoteText) (archived, written int, err error) {
	if run == "" {
		return 0, 0, errors.New("timescale: RederiveFXQuotes: empty run")
	}
	for i, r := range rows {
		if v, ok := new(big.Rat).SetString(r.RateUSD); r.Ticker == "" || !ok || v.Sign() <= 0 {
			return 0, 0, fmt.Errorf("timescale: RederiveFXQuotes: row %d (%s %s) has no positive rate", i, r.Ticker, r.RateUSD)
		}
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, 0, fmt.Errorf("timescale: RederiveFXQuotes begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var applied bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM fx_quotes_archive WHERE archive_run = $1)`, run).Scan(&applied); err != nil {
		return 0, 0, fmt.Errorf("timescale: RederiveFXQuotes precondition: %w", err)
	}
	if applied {
		return 0, 0, fmt.Errorf("%w: %s", ErrFXRederiveApplied, run)
	}
	// Every CTE reads the statement's one snapshot, so the archive copies the values from before the upsert.
	const stmt = `
		WITH cand AS (
			SELECT * FROM unnest($1::timestamptz[], $2::text[], $3::numeric[], $4::text[]) AS u(bucket, ticker, rate, source)
		),
		arch AS (
			INSERT INTO fx_quotes_archive (bucket, ticker, rate_usd, inverse_usd, source, observed_at, derive_generation, archive_run)
			SELECT q.bucket, q.ticker, q.rate_usd, q.inverse_usd, q.source, q.observed_at, q.derive_generation, $5
			  FROM fx_quotes q JOIN cand c ON q.ticker = c.ticker AND q.bucket = c.bucket
			 WHERE q.derive_generation <= $6
			   AND (q.rate_usd <> c.rate OR q.source IS DISTINCT FROM c.source)
			RETURNING 1
		),
		up AS (
			INSERT INTO fx_quotes (bucket, ticker, rate_usd, inverse_usd, source, derive_generation)
			SELECT c.bucket, c.ticker, c.rate, 1::numeric / c.rate, c.source, $6 FROM cand c
			ON CONFLICT (ticker, bucket) DO UPDATE
			   SET rate_usd = EXCLUDED.rate_usd, inverse_usd = EXCLUDED.inverse_usd,
			       source = EXCLUDED.source, derive_generation = EXCLUDED.derive_generation
			 WHERE fx_quotes.derive_generation <= EXCLUDED.derive_generation
			RETURNING 1
		)
		SELECT (SELECT count(*) FROM arch), (SELECT count(*) FROM up)
	`
	for lo := 0; lo < len(rows); lo += fxRederiveBatch {
		batch := rows[lo:min(lo+fxRederiveBatch, len(rows))]
		buckets, tickers, rates, sources := make([]time.Time, len(batch)), make([]string, len(batch)), make([]string, len(batch)), make([]string, len(batch))
		for i, r := range batch {
			buckets[i], tickers[i], rates[i], sources[i] = r.Bucket.UTC(), r.Ticker, r.RateUSD, r.Source
		}
		var a, w int
		if err := tx.QueryRowContext(ctx, stmt, buckets, tickers, rates, sources, run, s.deriveGeneration).Scan(&a, &w); err != nil {
			return 0, 0, fmt.Errorf("timescale: RederiveFXQuotes: %w", err)
		}
		archived, written = archived+a, written+w
	}
	if err := tx.Commit(); err != nil {
		return 0, 0, fmt.Errorf("timescale: RederiveFXQuotes commit: %w", err)
	}
	return archived, written, nil
}
