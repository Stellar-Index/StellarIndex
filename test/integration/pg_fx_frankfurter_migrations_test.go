//go:build integration

package integration_test

import (
	"context"
	"database/sql"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/canonical"
)

// TestMigrations0244To0248_FXDailyFoundation applies 0247 over a compressed fx_fixings chunk, checks the seed policy
// covers every known fiat code, the new tables refuse UPDATE/DELETE/TRUNCATE, NUMERIC keeps upstream decimal text, and
// the downs reverse cleanly over the same compressed chunk.
func TestMigrations0244To0248_FXDailyFoundation(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	dsn := startTimescale(t, ctx)
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer db.Close()

	applyMigrationsUpTo(t, dsn, 246)
	old := time.Now().UTC().Add(-120 * 24 * time.Hour).Truncate(time.Hour)
	mustExec(t, ctx, db, `INSERT INTO fx_fixings (ticker, grain, bar_start, bar_end, rate_usd, source)
		VALUES ('EUR', '1h', $1, $2, 0.91216, 'massive')`, old, old.Add(time.Hour))
	mustExec(t, ctx, db, `SELECT compress_chunk(c) FROM show_chunks('fx_fixings') c`)
	requireCompressedFXChunks(t, ctx, db, 1, "before 0247")

	applyMigrationsUpTo(t, dsn, 248)
	requireSchemaVersion(t, ctx, db, 248)
	requireCompressedFXChunks(t, ctx, db, 1, "after 0247 up")
	var bindsAt sql.NullTime
	var rate string
	if err := db.QueryRowContext(ctx,
		`SELECT binds_at, rate_usd::text FROM fx_fixings WHERE ticker = 'EUR' AND bar_start = $1`, old).
		Scan(&bindsAt, &rate); err != nil {
		t.Fatalf("read legacy fixing: %v", err)
	}
	if bindsAt.Valid || rate != "0.91216" {
		t.Fatalf("legacy fixing after 0247 = binds_at %v rate %s, want NULL and 0.91216", bindsAt, rate)
	}
	daily := old.Truncate(24 * time.Hour).Add(24 * time.Hour)
	mustExec(t, ctx, db, `INSERT INTO fx_fixings (ticker, grain, bar_start, bar_end, rate_usd, source, binds_at, provider)
		VALUES ('EUR', '1d', $1, $2, 0.91266, 'frankfurter', $2, 'ECB')`, daily, daily.Add(16*time.Hour))

	for name, args := range map[string][3]time.Time{
		"binds_at before bar_start (compressed chunk)": {old.Add(2 * time.Hour), old.Add(3 * time.Hour), old},
		"binds_at past bar_end + 72h (new chunk)":      {daily.Add(24 * time.Hour), daily.Add(48 * time.Hour), daily.Add(121 * time.Hour)},
		"bar longer than a day":                        {daily.Add(72 * time.Hour), daily.Add(120 * time.Hour), daily.Add(120 * time.Hour)},
	} {
		if _, err := db.ExecContext(ctx, `INSERT INTO fx_fixings (ticker, grain, bar_start, bar_end, rate_usd, source, binds_at)
			VALUES ('EUR', '1d', $1, $2, 0.9, 'frankfurter', $3)`, args[0], args[1], args[2]); err == nil || !strings.Contains(err.Error(), "check constraint") {
			t.Errorf("%s: err = %v, want a check-constraint refusal", name, err)
		}
	}
	requireCompressedFXChunks(t, ctx, db, 1, "after the CHECK refusals")
	requireFXPolicyCoversKnownFiat(t, ctx, db)
	requireFXPegExact(t, ctx, db, "KYD", "5/6")
	requireFXPegExact(t, ctx, db, "XPF", "50000/419")
	assertInsertRejected(t, db, ctx, "peg with an empty citation", `INSERT INTO fx_source_policy
		(ticker, effective_from, kind, peg_anchor, peg_ticker_units, peg_anchor_units, citation)
		VALUES ('ZZZ', now(), 'peg', 'USD', 1, 1, ' ')`)
	assertInsertRejected(t, db, ctx, "peg without units", `INSERT INTO fx_source_policy
		(ticker, effective_from, kind, peg_anchor, citation) VALUES ('ZZZ', now(), 'peg', 'USD', 'x')`)

	mustExec(t, ctx, db, `INSERT INTO fx_observation_fetches (fetch_id, endpoint, http_status, cells_seen, cells_changed, latency_ms)
		VALUES (7, '/v2/providers/BDL/rates', 200, 1, 1, 120)`)
	mustExec(t, ctx, db, `INSERT INTO fx_observations (series, provider, ticker, value_date, rate, obs_date, generation)
		VALUES ('provider', 'BDL', 'LBP', '2026-11-26', '89500.0', '2026-11-26', 7)`)
	if err := db.QueryRowContext(ctx, `SELECT rate::text FROM fx_observations WHERE ticker = 'LBP'`).Scan(&rate); err != nil {
		t.Fatalf("read observation: %v", err)
	}
	if rate != "89500.0" {
		t.Fatalf("stored rate text = %q, want the upstream text 89500.0", rate)
	}
	assertInsertRejected(t, db, ctx, "blend row naming a provider", `INSERT INTO fx_observations
		(series, provider, ticker, value_date, rate, generation) VALUES ('blend', 'ECB', 'EUR', '2026-11-26', 1, 7)`)
	mustExec(t, ctx, db, `INSERT INTO fx_quotes_archive (bucket, ticker, rate_usd, inverse_usd, source, observed_at, derive_generation, archive_run)
		VALUES ('2026-05-04', 'EUR', 1.1, 0.909, 'massive', now(), 0, 'sha256:00')`)
	for _, table := range []string{"fx_observation_fetches", "fx_observations", "fx_source_policy", "fx_quotes_archive"} {
		requireAppendOnly(t, ctx, db, table)
	}

	applyMigrationsUpTo(t, dsn, 246)
	requireCompressedFXChunks(t, ctx, db, 1, "after 0247 down")
	applyMigrationsUpTo(t, dsn, 243)
	var left int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM pg_class WHERE relname IN
		('fx_observations', 'fx_observation_fetches', 'fx_source_policy', 'fx_quotes_archive')`).Scan(&left); err != nil {
		t.Fatalf("count tables: %v", err)
	}
	if left != 0 {
		t.Fatalf("%d FX foundation tables left after down to 243", left)
	}
	applyMigrationsUpTo(t, dsn, 248)
	requireFXPolicyCoversKnownFiat(t, ctx, db)
}

func requireCompressedFXChunks(t *testing.T, ctx context.Context, db *sql.DB, want int, when string) {
	t.Helper()
	var n int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM timescaledb_information.chunks
		WHERE hypertable_name = 'fx_fixings' AND is_compressed`).Scan(&n); err != nil {
		t.Fatalf("count compressed chunks %s: %v", when, err)
	}
	if n != want {
		t.Fatalf("compressed fx_fixings chunks %s = %d, want %d", when, n, want)
	}
}

// requireFXPolicyCoversKnownFiat: every known fiat code but the USD base has exactly one policy row, so none is
// served without a rule or explicitly withheld.
func requireFXPolicyCoversKnownFiat(t *testing.T, ctx context.Context, db *sql.DB) {
	t.Helper()
	rows, err := db.QueryContext(ctx, `SELECT ticker, kind, count(*) OVER (PARTITION BY ticker) FROM fx_source_policy`)
	if err != nil {
		t.Fatalf("read policy: %v", err)
	}
	defer rows.Close()
	kinds := map[string]string{}
	for rows.Next() {
		var ticker, kind string
		var n int
		if err := rows.Scan(&ticker, &kind, &n); err != nil {
			t.Fatalf("scan policy: %v", err)
		}
		if want := map[string]int{"TMT": 2}[ticker]; n != max(want, 1) {
			t.Errorf("%s has %d seed policy rows, want %d", ticker, n, max(want, 1))
		}
		kinds[ticker] = kind
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("policy rows: %v", err)
	}
	for _, code := range canonical.KnownFiatCodes() {
		if _, ok := kinds[code]; !ok && code != "USD" {
			t.Errorf("fiat %s has no fx_source_policy row", code)
		}
	}
	if len(kinds) != len(canonical.KnownFiatCodes())-1 {
		t.Errorf("policy covers %d tickers, want the %d known fiat codes but USD", len(kinds), len(canonical.KnownFiatCodes())-1)
	}
	if kinds["JMD"] != "withhold" || kinds["CUP"] != "withhold" || kinds["EUR"] != "provider" || kinds["SAR"] != "peg" {
		t.Errorf("JMD/CUP/EUR/SAR policy = %s/%s/%s/%s, want withhold/withhold/provider/peg", kinds["JMD"], kinds["CUP"], kinds["EUR"], kinds["SAR"])
	}
	pegs := 0
	for _, k := range kinds {
		if k == "peg" {
			pegs++
		}
	}
	if pegs != 22 {
		t.Errorf("%d pegged tickers, want 22", pegs)
	}
}

// requireFXPegExact checks a peg's stored units give the exact rational rate (ticker per anchor).
func requireFXPegExact(t *testing.T, ctx context.Context, db *sql.DB, ticker, want string) {
	t.Helper()
	var units, anchor string
	if err := db.QueryRowContext(ctx, `SELECT peg_ticker_units::text, peg_anchor_units::text FROM fx_source_policy
		WHERE ticker = $1 AND kind = 'peg'`, ticker).Scan(&units, &anchor); err != nil {
		t.Fatalf("read %s peg: %v", ticker, err)
	}
	u, okU := new(big.Rat).SetString(units)
	a, okA := new(big.Rat).SetString(anchor)
	if !okU || !okA {
		t.Fatalf("%s peg units %q / %q are not exact decimals", ticker, units, anchor)
	}
	if got := new(big.Rat).Quo(u, a).RatString(); got != want {
		t.Errorf("%s peg rate = %s, want %s", ticker, got, want)
	}
}

func requireAppendOnly(t *testing.T, ctx context.Context, db *sql.DB, table string) {
	t.Helper()
	for _, stmt := range []string{
		"UPDATE " + table + " SET " + firstColumn(table) + " = " + firstColumn(table),
		"DELETE FROM " + table,
		"TRUNCATE " + table,
	} {
		_, err := db.ExecContext(ctx, stmt)
		if err == nil || !strings.Contains(err.Error(), "append-only") {
			t.Errorf("%s: err = %v, want the append-only refusal", stmt, err)
		}
	}
}

func firstColumn(table string) string {
	switch table {
	case "fx_observation_fetches":
		return "endpoint"
	case "fx_observations", "fx_source_policy", "fx_quotes_archive":
		return "ticker"
	}
	return "ctid"
}
