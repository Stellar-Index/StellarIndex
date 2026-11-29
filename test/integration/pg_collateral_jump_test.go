//go:build integration

package integration_test

import (
	"context"
	"database/sql"
	"math/big"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/Stellar-Index/StellarIndex/internal/aggregate/collateraljump"
	"github.com/Stellar-Index/StellarIndex/internal/canonical"
	"github.com/Stellar-Index/StellarIndex/internal/obs"
	"github.com/Stellar-Index/StellarIndex/internal/sources/blend"
	"github.com/Stellar-Index/StellarIndex/internal/storage/timescale"
)

const (
	jumpUSTRY    = "USTRY-GCRYUGD5NVARGXT56XEZI5CIFCQETYHAPQQTHO2O3IQZTHDH4LATMYWC"
	jumpUSTRYSAC = "CBLV4ATSIWU67CFSQU2NVRKINQIKUZ2ODSZBUJTJ43VJVRSBTZYOPNUR"
	jumpUSDC     = "USDC-GA5ZSEJYB37JRC5AVCIA5MOP4RHTM335X2KGX3IHOJAPP5RE34K4KZVN"
	jumpPool     = "CPOOL-FIXTURE"
)

// jumpLending is the USTRY reserve of one pool, as collateral.
type jumpLending struct{}

func (jumpLending) ListProtocolContracts(_ context.Context, source string) ([]timescale.ProtocolContract, error) {
	if source != blend.SourceName {
		return nil, nil
	}
	return []timescale.ProtocolContract{{Source: source, ContractID: jumpPool, FactoryID: blend.MainnetPoolFactory}}, nil
}

func (jumpLending) BlendReserveConfigs(context.Context, string) (map[string]blend.ReserveConfig, error) {
	return map[string]blend.ReserveConfig{jumpUSTRYSAC: {CFactor: 9_500_000, Decimals: 7}}, nil
}

func (jumpLending) BLNTReserveConfigMetadata(context.Context, string) (map[string][]byte, error) {
	return nil, nil
}

// seedFeb22 is the oracle-moving shape on the USTRY/USDC SDEX book: one 1-USTRY trade an hour at 1.0574 for a day, then one
// 0.0501-USTRY print at 106.737283 at 00:10:21.
func seedFeb22(t *testing.T, ctx context.Context, db *sql.DB) {
	t.Helper()
	pair := ohlcDustPair{base: jumpUSTRY, quote: jumpUSDC}
	day := time.Date(2026, 2, 21, 0, 30, 0, 0, time.UTC)
	for h := range 24 {
		seed(t, db, ctx, pair, []seedTrade{{base: "10000000", quote: "10574000", usd: "1.0574"}}, day.Add(time.Duration(h)*time.Hour))
	}
	seed(t, db, ctx, pair, []seedTrade{{base: "501000", quote: "53475379", usd: "5.35"}}, time.Date(2026, 2, 22, 0, 10, 21, 0, time.UTC))
	if _, err := db.ExecContext(ctx, "CALL refresh_continuous_aggregate('prices_1m', NULL, NULL)"); err != nil {
		t.Fatalf("refresh prices_1m: %v", err)
	}
}

func tableCounts(t *testing.T, ctx context.Context, db *sql.DB) map[string]int64 {
	t.Helper()
	out := map[string]int64{}
	for _, tbl := range []string{"trades", "prices_1m", "freeze_events", "source_exclusions", "oracle_updates"} {
		var n int64
		if err := db.QueryRowContext(ctx, "SELECT count(*) FROM "+tbl).Scan(&n); err != nil {
			t.Fatalf("count %s: %v", tbl, err)
		}
		out[tbl] = n
	}
	return out
}

func TestCollateralJump_Feb22OnTheServedTier(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	dsn := startTimescale(t, ctx)
	applyMigrations(t, dsn)
	store, err := timescale.Open(ctx, dsn)
	if err != nil {
		t.Fatalf("store open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	db := store.DB()
	seedFeb22(t, ctx, db)

	// Both stored directions combine: the USDC-based orientation of the same book reads the same legs swapped.
	end := time.Date(2026, 2, 22, 0, 15, 0, 0, time.UTC)
	start := end.Add(-collateraljump.Window)
	w, b, err := store.PairWindowSums(ctx, []string{jumpUSTRY, jumpUSTRYSAC}, []string{jumpUSDC}, start.Add(-collateraljump.Baseline), start, end)
	if err != nil {
		t.Fatalf("PairWindowSums: %v", err)
	}
	// The quote leg is vwap * volume_priced, and the CAGG's vwap is a rounded NUMERIC quotient: exact to far below a percent.
	if w.BaseLeg.RatString() != "501000" || w.QuoteLeg.FloatString(6) != "53475379.000000" || w.USDVolume.RatString() != "107/20" || w.Trades != 1 {
		t.Fatalf("window = %+v, want the 0.0501-USTRY print", w)
	}
	if b.BaseLeg.RatString() != "240000000" || b.QuoteLeg.FloatString(6) != "253776000.000000" || b.Trades != 24 {
		t.Fatalf("baseline = %+v, want the 24 hourly trades", b)
	}
	fw, fb, err := store.PairWindowSums(ctx, []string{jumpUSDC}, []string{jumpUSTRY}, start.Add(-collateraljump.Baseline), start, end)
	if err != nil || fw.BaseLeg.FloatString(6) != w.QuoteLeg.FloatString(6) || fb.QuoteLeg.FloatString(6) != b.BaseLeg.FloatString(6) {
		t.Fatalf("flipped orientation = (%+v, %+v, %v), want the legs swapped", fw, fb, err)
	}

	before := tableCounts(t, ctx, db)
	obs.LendingCollateralPriceJump.Reset()
	d := collateraljump.New(jumpLending{}, store, collateraljump.Options{})
	// The lake's SAC lookup, as the aggregator arms it: SDEX trades are keyed by code-issuer, not the SAC.
	d.SetResolveSAC(func(_ context.Context, id string) (string, bool) { return jumpUSTRY, id == jumpUSTRYSAC })
	d.EvaluateWindow(ctx, end)
	v := testutil.ToFloat64(obs.LendingCollateralPriceJump.WithLabelValues(jumpUSTRY, collateraljump.RuleVWAP))
	if v < 99.9 || v > 100 {
		t.Fatalf("USTRY move = %v, want ~+99.94 (106.737283 against 1.0574)", v)
	}
	after := tableCounts(t, ctx, db)
	for tbl, n := range before {
		if after[tbl] != n {
			t.Errorf("%s rows %d -> %d: the detector must write nothing", tbl, n, after[tbl])
		}
	}

	checkBoundedOracleRead(t, ctx, store, end)
	runBacktest(t, ctx, db)
}

// The bounded round read returns the unbounded read's row when it lies inside the bound, and nothing when it is older.
func checkBoundedOracleRead(t *testing.T, ctx context.Context, store *timescale.Store, end time.Time) {
	t.Helper()
	base, quote := []string{jumpUSTRYSAC, jumpUSTRY}, []string{"CCW67TSZV3SSS2HXMBQ5JFGCKJNXKZM7UQUWUZPUTHXSTZLEO7SJMI75", jumpUSDC}
	asset, err := canonical.ParseAsset(jumpUSTRYSAC)
	if err != nil {
		t.Fatal(err)
	}
	usdcSAC, err := canonical.ParseAsset(quote[0])
	if err != nil {
		t.Fatal(err)
	}
	round := canonical.OracleUpdate{
		Source: "reflector-dex", ContractID: quote[0], Ledger: 61_340_315, TxHash: strings.Repeat("f", 64),
		Timestamp: end.Add(-time.Minute), Asset: asset, Quote: usdcSAC, Price: canonical.NewAmount(big.NewInt(10_674_000_000_000_000)), Decimals: 14,
	}
	if err := store.InsertOracleUpdate(ctx, round); err != nil {
		t.Fatalf("seed round: %v", err)
	}
	all, err := store.LatestOracleObservation(ctx, "reflector-dex", base, quote)
	if err != nil || all == nil {
		t.Fatalf("unbounded read = (%v, %v)", all, err)
	}
	inside, err := store.LatestOracleObservationSince(ctx, "reflector-dex", base, quote, end.Add(-30*time.Minute))
	if err != nil || inside == nil || !inside.Timestamp.Equal(all.Timestamp) || inside.Price.Cmp(all.Price) != 0 || inside.Ledger != all.Ledger {
		t.Fatalf("bounded read inside the bound = (%+v, %v), want the unbounded row %+v", inside, err, all)
	}
	older, err := store.LatestOracleObservationSince(ctx, "reflector-dex", base, quote, end)
	if err != nil || older != nil {
		t.Fatalf("bounded read past the only round = (%+v, %v), want (nil, nil)", older, err)
	}
}

// runBacktest runs the operator backtest's query, read-only, with USTRY's SAC recorded as collateral.
func runBacktest(t *testing.T, ctx context.Context, db *sql.DB) {
	t.Helper()
	for i, kind := range []string{"queue_set_reserve", "set_reserve"} {
		if _, err := db.ExecContext(ctx, `
			INSERT INTO blend_admin (contract_id, ledger, tx_hash, op_index, ledger_close_time, event_kind, asset, attributes)
			VALUES ($1, $2, $3, 0, $4, $5, $6, $7::jsonb)`,
			jumpPool, 60_000_000+i, strings.Repeat(string(rune('a'+i)), 64), time.Date(2026, 1, 10+i, 0, 0, 0, 0, time.UTC),
			kind, jumpUSTRYSAC, `{"metadata":{"c_factor":9500000,"decimals":7}}`); err != nil {
			t.Fatalf("seed blend_admin %s: %v", kind, err)
		}
	}
	_, file, _, _ := runtime.Caller(0)
	raw, err := os.ReadFile(filepath.Join(filepath.Dir(file), "..", "..", "scripts", "ops", "collateral-price-jump-backtest.sql"))
	if err != nil {
		t.Fatal(err)
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = conn.ExecContext(context.Background(), "DISCARD ALL"); _ = conn.Close() }()
	var got []string
	for _, stmt := range strings.Split(string(raw), ";\n") {
		if strings.TrimSpace(stmt) == "" {
			continue
		}
		got = append(got, backtestStatement(t, ctx, conn, stmt)...)
	}
	// 23 hourly windows have a baseline and move 0; the print's window fires, ending 00:15. No other month has a row.
	want := []string{
		"coverage|2026-02-21T00:30:00Z|2026-02-22T00:10:00Z",
		"month|" + jumpUSTRY + "|2026-02|1|24|2026-02-22T00:15:00Z",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("backtest rows:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// backtestStatement runs one statement of the file and renders its rows pipe-joined, dropping a month row's max-move column
// (the CAGG's rounded vwap makes it inexact); a write fails here, since the file's first statement makes the session read-only.
func backtestStatement(t *testing.T, ctx context.Context, conn *sql.Conn, stmt string) []string {
	t.Helper()
	rows, err := conn.QueryContext(ctx, stmt)
	if err != nil {
		t.Fatalf("backtest statement %.80q: %v", strings.TrimSpace(stmt), err)
	}
	defer func() { _ = rows.Close() }()
	cols, err := rows.Columns()
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for rows.Next() {
		vals := make([]sql.NullString, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			t.Fatal(err)
		}
		var cells []string
		for i, v := range vals {
			if len(vals) == 7 && i == 5 {
				continue
			}
			if ts, err := time.Parse(time.RFC3339Nano, v.String); err == nil {
				v.String = ts.UTC().Format(time.RFC3339)
			}
			cells = append(cells, v.String)
		}
		out = append(out, strings.Join(cells, "|"))
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}
