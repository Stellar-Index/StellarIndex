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
// the newest stored one for its (series, provider, ticker, base, value_date). It returns how many cells were new. One transaction, so the
// fetch row's cells_changed always matches what it inserted.
func (s *Store) RecordFXObservations(ctx context.Context, f domain.FXObservationFetch, cells []domain.FXObservation) (int, error) {
	n := len(cells)
	series, providers, tickers, rates, obsDates := make([]string, n), make([]string, n), make([]string, n), make([]string, n), make([]*string, n)
	days, bases := make([]time.Time, n), make([]string, n)
	excluded := make([]*bool, n)
	for i, c := range cells {
		series[i], providers[i], tickers[i], rates[i], days[i], bases[i] = c.Series, c.Provider, c.Ticker, c.Rate, c.ValueDate.UTC(), c.Base
		if bases[i] == "" {
			bases[i] = "USD"
		}
		if c.ObsDate != "" {
			obsDates[i] = &cells[i].ObsDate
		}
		if c.Series == domain.FXSeriesProvider {
			excluded[i] = &cells[i].Excluded
		}
	}
	const stmt = `
		WITH id AS (SELECT nextval(pg_get_serial_sequence('fx_observation_fetches', 'fetch_id')) AS fetch_id),
		cand AS (
			SELECT * FROM unnest($1::text[], $2::text[], $3::text[], $4::date[], $5::numeric[], $6::date[], $7::boolean[], $14::text[])
			       AS u(series, provider, ticker, value_date, rate, obs_date, excluded, base)
		),
		changed AS (
			SELECT c.* FROM cand c
			 WHERE NOT EXISTS (
			       SELECT 1 FROM (
			              SELECT o.rate, o.obs_date, o.excluded FROM fx_observations o
			               WHERE o.series = c.series AND o.provider = c.provider AND o.ticker = c.ticker
			                 AND o.base = c.base AND o.value_date = c.value_date
			               ORDER BY o.generation DESC LIMIT 1) newest
			        WHERE newest.rate = c.rate
			          AND newest.obs_date IS NOT DISTINCT FROM c.obs_date
			          AND newest.excluded IS NOT DISTINCT FROM c.excluded)
			   -- A blend day carried forward from an earlier one (same rate, same newest contributing date) is not a change.
			   AND NOT (c.series = 'blend' AND c.obs_date IS NOT NULL AND c.obs_date < c.value_date AND EXISTS (
			       SELECT 1 FROM (SELECT o.ticker, o.base, o.value_date, o.rate, o.obs_date FROM fx_observations o
			                       WHERE o.series = 'blend' AND o.ticker = c.ticker AND o.obs_date = c.obs_date
			                      UNION ALL
			                      SELECT p.ticker, p.base, p.value_date, p.rate, p.obs_date FROM cand p WHERE p.series = 'blend') e
			        WHERE e.ticker = c.ticker AND e.base = c.base AND e.obs_date = c.obs_date
			          AND e.rate = c.rate AND e.value_date < c.value_date))
		),
		ins AS (
			INSERT INTO fx_observations (series, provider, ticker, base, value_date, rate, obs_date, excluded, generation)
			SELECT c.series, c.provider, c.ticker, c.base, c.value_date, c.rate, c.obs_date, c.excluded, id.fetch_id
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
		f.Latency.Milliseconds(), f.Error, bases).Scan(&changed)
	if err != nil {
		return 0, fmt.Errorf("timescale: RecordFXObservations: %w", err)
	}
	return changed, nil
}
