package timescale

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/canonical"
	"github.com/Stellar-Index/StellarIndex/internal/domain"
)

// LedgerProvider is defined by freeze_events.go.
// Reusing it here keeps the seam consistent across sinks.

// DivergenceSink is the timescale-backed divergence.ObservationSink.
type DivergenceSink struct {
	db        *sql.DB
	getLedger LedgerProvider
}

// NewDivergenceSink constructs the sink.
func NewDivergenceSink(s *Store, opts ...DivergenceSinkOption) *DivergenceSink {
	sink := &DivergenceSink{db: s.db}
	for _, opt := range opts {
		opt(sink)
	}
	return sink
}

// DivergenceSinkOption tunes a DivergenceSink at construction.
type DivergenceSinkOption func(*DivergenceSink)

// WithDivergenceLedgerProvider wires the ledger seam so inserts capture observed_at_ledger.
func WithDivergenceLedgerProvider(p LedgerProvider) DivergenceSinkOption {
	return func(s *DivergenceSink) {
		s.getLedger = p
	}
}

// RecordObservation implements divergence.ObservationSink, inserting one row per call (a same-microsecond duplicate is a no-op via ON CONFLICT); OurPrice/RefPrice/DeltaPct are decimal strings bound into NUMERIC, never float.
func (s *DivergenceSink) RecordObservation(ctx context.Context, obs domain.DivergenceObservationRecord) error {
	var ledger uint32
	if s.getLedger != nil {
		ledger = s.getLedger.LatestLedger()
	}

	status := "clear"
	if obs.Firing {
		status = "firing"
	}
	var refAt sql.NullTime
	if !obs.RefObservedAt.IsZero() {
		refAt = sql.NullTime{Time: obs.RefObservedAt.UTC(), Valid: true}
	}

	const q = `
		INSERT INTO divergence_observations (
		    asset_id, quote_id, reference,
		    observed_at, observed_at_ledger,
		    our_price, ref_price, delta_pct,
		    status, ref_observed_at
		)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
		ON CONFLICT (asset_id, quote_id, reference, observed_at) DO NOTHING
	`
	if _, err := s.db.ExecContext(ctx, q,
		obs.Pair.Base.String(), obs.Pair.Quote.String(), obs.Reference,
		obs.ObservedAt.UTC(), int64(ledger),
		obs.OurPrice, obs.RefPrice, obs.DeltaPct,
		status, refAt,
	); err != nil {
		return fmt.Errorf("timescale: RecordObservation %s/%s/%s: %w",
			obs.Pair.Base.String(), obs.Pair.Quote.String(), obs.Reference, err)
	}
	return nil
}

// DivergenceRow is one divergence_observations row for the /v1/divergence read path.
type DivergenceRow struct {
	AssetID          string
	QuoteID          string
	Reference        string
	ObservedAt       time.Time
	ObservedAtLedger int64
	OurPrice         string
	RefPrice         string
	DeltaPct         string
	Status           string
	// RefObservedAt is when the reference observed RefPrice; nil on rows
	// written before migration 0186 recorded it.
	RefObservedAt *time.Time
}

// ListDivergenceLatest returns the LATEST observation per (asset, quote, reference) in the trailing `sinceDays` for at most `limit` (<= 500) pairs, including every reference of a returned pair, ranked by widest |delta_pct|.
func (s *Store) ListDivergenceLatest(ctx context.Context, sinceDays int, firingOnly bool, limit int) ([]DivergenceRow, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	if sinceDays <= 0 {
		sinceDays = 7
	}
	having := ""
	if firingOnly {
		having = ` HAVING bool_or(status = 'firing')`
	}
	// kept drops a latest row that is a duplicate write of another spelling of the same asset (same quote, reference,
	// instant and our_price): it yields to the spelling written more recently, ties to the smaller asset_id. A spelling
	// with its own our_price is a different market and keeps its own row.
	q := `
		WITH fam AS (
			SELECT form, canon FROM unnest($3::text[], $4::text[]) AS m(form, canon)
		), latest AS (
			SELECT DISTINCT ON (d.asset_id, d.quote_id, d.reference)
			       d.asset_id, d.quote_id, d.reference, d.observed_at, d.observed_at_ledger,
			       d.our_price, d.ref_price, d.delta_pct, d.status, d.ref_observed_at,
			       COALESCE(f.canon, d.asset_id) AS canon
			  FROM divergence_observations d
			  LEFT JOIN fam f ON f.form = d.asset_id
			 WHERE d.observed_at > now() - make_interval(days => $1)
			 ORDER BY d.asset_id, d.quote_id, d.reference, d.observed_at DESC
		), kept AS (
			SELECT l.* FROM latest l
			 WHERE NOT EXISTS (
			       SELECT 1 FROM latest lo
			         JOIN divergence_observations o
			           ON o.asset_id = lo.asset_id AND o.quote_id = lo.quote_id
			          AND o.reference = lo.reference AND o.observed_at = l.observed_at
			        WHERE lo.canon = l.canon AND lo.quote_id = l.quote_id AND lo.reference = l.reference
			          AND lo.asset_id <> l.asset_id AND o.our_price = l.our_price
			          AND (lo.observed_at > l.observed_at OR lo.asset_id < l.asset_id))
		), pairs AS (
			SELECT asset_id, quote_id, max(abs(delta_pct)) AS widest
			  FROM kept
			 GROUP BY asset_id, quote_id` + having + `
			 ORDER BY widest DESC, asset_id, quote_id
			 LIMIT $2
		)
		SELECT l.asset_id, l.quote_id, l.reference, l.observed_at, l.observed_at_ledger,
		       l.our_price::text, l.ref_price::text, l.delta_pct::text, l.status,
		       l.ref_observed_at
		  FROM kept l
		  JOIN pairs p USING (asset_id, quote_id)
		 ORDER BY p.widest DESC, l.asset_id, l.quote_id, abs(l.delta_pct) DESC, l.reference`
	forms, canons := aliasFormArrays()
	rows, err := s.db.QueryContext(ctx, q, sinceDays, limit, forms, canons)
	if err != nil {
		return nil, fmt.Errorf("timescale: ListDivergenceLatest: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []DivergenceRow
	for rows.Next() {
		var r DivergenceRow
		var refAt sql.NullTime
		if err := rows.Scan(&r.AssetID, &r.QuoteID, &r.Reference, &r.ObservedAt,
			&r.ObservedAtLedger, &r.OurPrice, &r.RefPrice, &r.DeltaPct, &r.Status, &refAt); err != nil {
			return nil, fmt.Errorf("timescale: ListDivergenceLatest scan: %w", err)
		}
		if refAt.Valid {
			at := refAt.Time.UTC()
			r.RefObservedAt = &at
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("timescale: ListDivergenceLatest rows: %w", err)
	}
	return out, nil
}

// aliasFormArrays is [canonical.AllAliasForms] as parallel (form, canonical form) arrays for an unnest bind.
func aliasFormArrays() (forms, canons []string) {
	all := canonical.AllAliasForms()
	forms = make([]string, 0, len(all))
	for f := range all {
		forms = append(forms, f)
	}
	sort.Strings(forms)
	canons = make([]string, len(forms))
	for i, f := range forms {
		canons[i] = all[f]
	}
	return forms, canons
}

// DivergenceSeriesPoint is one downsampled (bucket, reference) cell of a pair's divergence history holding the LAST observation in the bucket, not an average, so spikes survive.
type DivergenceSeriesPoint struct {
	Bucket    time.Time
	Reference string
	LastAt    time.Time
	DeltaPct  string
	OurPrice  string
	RefPrice  string
	Firing    bool
}

// DivergenceSeriesBucket maps a whitelisted window to its bucket width so a series is always <= ~360 points regardless of worker cadence; exported so the API handler can surface the width.
func DivergenceSeriesBucket(days int) time.Duration {
	switch {
	case days <= 1:
		return 5 * time.Minute // 288 buckets/day
	case days <= 7:
		return 30 * time.Minute // 336 buckets/7d
	default:
		return 2 * time.Hour // 360 buckets/30d
	}
}

// ListDivergenceSeries returns the bucketed delta-% history of every reference for ONE (asset, quote) pair over the trailing `sinceDays`, ascending by bucket then reference, on divergence_observations_pair_ref_idx.
// assetIDs and quoteIDs are each leg's alias forms in priority order, requested spelling first. The series is ONE market:
// the first spelling in that order with rows in the window, plus any other spelling whose rows are duplicate writes of it
// (same reference, instant and our_price wherever both have a row, at least once). A spelling with its own our_price is
// another market and is never mixed in. A duplicate counts once, the earlier spelling in that order winning.
func (s *Store) ListDivergenceSeries(ctx context.Context, assetIDs, quoteIDs []string, sinceDays int) ([]DivergenceSeriesPoint, error) {
	if sinceDays <= 0 {
		sinceDays = 7
	}
	bucket := DivergenceSeriesBucket(sinceDays)
	const q = `
		WITH a AS (SELECT id, ord FROM unnest($1::text[]) WITH ORDINALITY AS t(id, ord)),
		     b AS (SELECT id, ord FROM unnest($2::text[]) WITH ORDINALITY AS t(id, ord)),
		     cand AS (
		       SELECT a.id AS asset_id, b.id AS quote_id, a.ord AS ao, b.ord AS bo
		         FROM a CROSS JOIN b
		        WHERE EXISTS (SELECT 1 FROM divergence_observations o
		                       WHERE o.asset_id = a.id AND o.quote_id = b.id
		                         AND o.observed_at > now() - make_interval(days => $4))),
		     pick AS (SELECT * FROM cand ORDER BY ao, bo LIMIT 1),
		     same AS (
		       SELECT c.* FROM cand c, pick p
		        WHERE (c.asset_id = p.asset_id AND c.quote_id = p.quote_id)
		           OR (EXISTS (SELECT 1 FROM divergence_observations x
		                         JOIN divergence_observations y
		                           ON y.asset_id = p.asset_id AND y.quote_id = p.quote_id
		                          AND y.reference = x.reference AND y.observed_at = x.observed_at
		                        WHERE x.asset_id = c.asset_id AND x.quote_id = c.quote_id
		                          AND x.observed_at > now() - make_interval(days => $4)
		                          AND x.our_price = y.our_price)
		               AND NOT EXISTS (SELECT 1 FROM divergence_observations x
		                         JOIN divergence_observations y
		                           ON y.asset_id = p.asset_id AND y.quote_id = p.quote_id
		                          AND y.reference = x.reference AND y.observed_at = x.observed_at
		                        WHERE x.asset_id = c.asset_id AND x.quote_id = c.quote_id
		                          AND x.observed_at > now() - make_interval(days => $4)
		                          AND x.our_price <> y.our_price))),
		     d AS (
		       SELECT DISTINCT ON (o.reference, o.observed_at)
		              o.reference, o.observed_at, o.delta_pct, o.our_price, o.ref_price, o.status
		         FROM divergence_observations o
		         JOIN same s ON o.asset_id = s.asset_id AND o.quote_id = s.quote_id
		        WHERE o.observed_at > now() - make_interval(days => $4)
		        ORDER BY o.reference, o.observed_at, s.ao, s.bo)
		SELECT time_bucket(make_interval(secs => $3), d.observed_at) AS bucket,
		       d.reference,
		       max(d.observed_at),
		       last(d.delta_pct, d.observed_at)::text,
		       last(d.our_price, d.observed_at)::text,
		       last(d.ref_price, d.observed_at)::text,
		       bool_or(d.status = 'firing')
		  FROM d
		 GROUP BY bucket, d.reference
		 ORDER BY bucket ASC, d.reference ASC`
	rows, err := s.db.QueryContext(ctx, q, assetIDs, quoteIDs, int64(bucket.Seconds()), sinceDays)
	if err != nil {
		return nil, fmt.Errorf("timescale: ListDivergenceSeries: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []DivergenceSeriesPoint
	for rows.Next() {
		var p DivergenceSeriesPoint
		if err := rows.Scan(&p.Bucket, &p.Reference, &p.LastAt, &p.DeltaPct, &p.OurPrice, &p.RefPrice, &p.Firing); err != nil {
			return nil, fmt.Errorf("timescale: ListDivergenceSeries scan: %w", err)
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("timescale: ListDivergenceSeries rows: %w", err)
	}
	return out, nil
}
