package timescale

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/domain"
)

// FXSourcePolicies reads every fx_source_policy row (migration 0245); forex.PolicyAt picks the governing one.
func (s *Store) FXSourcePolicies(ctx context.Context) ([]domain.FXSourcePolicy, error) {
	const q = `
		SELECT ticker, effective_from, kind, COALESCE(peg_anchor, ''), COALESCE(peg_ticker_units::text, ''),
		       COALESCE(peg_anchor_units::text, ''), COALESCE(provider_key, ''), array_to_string(witness_providers, ','),
		       rate_kind, confidence, settle_hours, citation
		  FROM fx_source_policy
		 ORDER BY ticker, effective_from
	`
	rows, err := s.db.QueryContext(ctx, q)
	if err != nil {
		return nil, fmt.Errorf("timescale: fx_source_policy: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []domain.FXSourcePolicy
	for rows.Next() {
		var p domain.FXSourcePolicy
		var witnesses string
		if err := rows.Scan(&p.Ticker, &p.EffectiveFrom, &p.Kind, &p.PegAnchor, &p.PegTickerUnits, &p.PegAnchorUnits,
			&p.ProviderKey, &witnesses, &p.RateKind, &p.Confidence, &p.SettleHours, &p.Citation); err != nil {
			return nil, fmt.Errorf("timescale: fx_source_policy scan: %w", err)
		}
		if witnesses != "" {
			p.Witnesses = strings.Split(witnesses, ",")
		}
		p.EffectiveFrom = p.EffectiveFrom.UTC()
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("timescale: fx_source_policy rows: %w", err)
	}
	return out, nil
}

// RecordFXObservations appends one fetch to fx_observation_fetches and, under that fetch's id, every cell whose value differs from
// the newest stored one for its (series, provider, ticker, value_date). It returns how many cells were new. One transaction, so the
// fetch row's cells_changed always matches what it inserted.
func (s *Store) RecordFXObservations(ctx context.Context, f domain.FXObservationFetch, cells []domain.FXObservation) (int, error) {
	n := len(cells)
	series, providers, tickers, rates, obsDates := make([]string, n), make([]string, n), make([]string, n), make([]string, n), make([]*string, n)
	days := make([]time.Time, n)
	excluded := make([]*bool, n)
	for i, c := range cells {
		series[i], providers[i], tickers[i], rates[i], days[i] = c.Series, c.Provider, c.Ticker, c.Rate, c.ValueDate.UTC()
		if c.Series == domain.FXSeriesProvider {
			obsDates[i], excluded[i] = &cells[i].ObsDate, &cells[i].Excluded
		}
	}
	const stmt = `
		WITH id AS (SELECT nextval(pg_get_serial_sequence('fx_observation_fetches', 'fetch_id')) AS fetch_id),
		cand AS (
			SELECT * FROM unnest($1::text[], $2::text[], $3::text[], $4::date[], $5::numeric[], $6::date[], $7::boolean[])
			       AS u(series, provider, ticker, value_date, rate, obs_date, excluded)
		),
		changed AS (
			SELECT c.* FROM cand c
			 WHERE NOT EXISTS (
			       SELECT 1 FROM (
			              SELECT o.rate, o.obs_date, o.excluded FROM fx_observations o
			               WHERE o.series = c.series AND o.provider = c.provider
			                 AND o.ticker = c.ticker AND o.value_date = c.value_date
			               ORDER BY o.generation DESC LIMIT 1) newest
			        WHERE newest.rate = c.rate
			          AND newest.obs_date IS NOT DISTINCT FROM c.obs_date
			          AND newest.excluded IS NOT DISTINCT FROM c.excluded)
		),
		ins AS (
			INSERT INTO fx_observations (series, provider, ticker, value_date, rate, obs_date, excluded, generation)
			SELECT c.series, c.provider, c.ticker, c.value_date, c.rate, c.obs_date, c.excluded, id.fetch_id
			  FROM changed c CROSS JOIN id
			RETURNING 1
		)
		INSERT INTO fx_observation_fetches (fetch_id, fetched_at, endpoint, http_status, cells_seen, cells_changed, latency_ms, error)
		SELECT id.fetch_id, $8, $9, $10, $11, (SELECT count(*) FROM ins), $12, NULLIF($13, '')
		  FROM id
		RETURNING cells_changed
	`
	var changed int
	err := s.db.QueryRowContext(ctx, stmt, series, providers, tickers, days,
		rates, obsDates, excluded, f.FetchedAt.UTC(), f.Endpoint, f.HTTPStatus, n,
		f.Latency.Milliseconds(), f.Error).Scan(&changed)
	if err != nil {
		return 0, fmt.Errorf("timescale: RecordFXObservations: %w", err)
	}
	return changed, nil
}
