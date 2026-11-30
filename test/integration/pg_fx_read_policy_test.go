//go:build integration

package integration_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/config"
	"github.com/Stellar-Index/StellarIndex/internal/ops/opsutil"
	"github.com/Stellar-Index/StellarIndex/internal/sources/external/forex"
	"github.com/Stellar-Index/StellarIndex/internal/sources/external/frankfurter"
	"github.com/Stellar-Index/StellarIndex/internal/storage/timescale"
)

func openFXPolicyStore(t *testing.T, ctx context.Context) (*timescale.Store, *sql.DB) {
	t.Helper()
	dsn := startTimescale(t, ctx)
	applyMigrations(t, dsn)
	store, err := timescale.Open(ctx, dsn)
	if err != nil {
		t.Fatalf("store open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatalf("sql open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return store, db
}

// randomFixings is a mixed fx_fixings history around base: hourly vendor bars, daily rows that settle after bar_end, pegs that
// bind before it, and re-derived generations.
func randomFixings(r *rand.Rand, base time.Time, n int) []timescale.FXFixing {
	tickers := []string{"EUR", "GBP", "AED"}
	sources := []string{"massive", forex.FrankfurterSource, forex.PegSource, forex.PegSource + "+" + forex.PegSource}
	out := make([]timescale.FXFixing, 0, n)
	seen := map[[3]string]bool{}
	for len(out) < n {
		f := timescale.FXFixing{Ticker: tickers[r.IntN(len(tickers))], RateUSD: "0.9", Generation: int64(r.IntN(2))}
		f.Source = sources[r.IntN(len(sources))]
		if f.Source == "massive" {
			f.Grain = timescale.FXGrainHour
			f.BarStart = base.Add(-time.Duration(r.IntN(240)) * time.Hour)
			f.BarEnd = f.BarStart.Add(time.Hour)
		} else {
			f.Grain = timescale.FXGrainDay
			f.BarStart = base.Truncate(24*time.Hour).AddDate(0, 0, -r.IntN(12))
			f.BarEnd = f.BarStart.Add(24 * time.Hour)
			switch r.IntN(3) {
			case 0: // settles late
				f.BindsAt = f.BarEnd.Add(time.Duration(1+r.IntN(72)) * time.Hour)
			case 1: // a peg, binding from the day's start
				f.BindsAt = f.BarStart
			}
		}
		f.RateUSD = []string{"0.9", "0.91", "0.925", "3.6725"}[r.IntN(4)]
		key := [3]string{f.Ticker, f.Grain, f.BarStart.String() + string(rune('0'+f.Generation))}
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, f)
	}
	return out
}

// TestFXReadPolicy_SQLAndMemorySelectAgree: for random histories and cutoffs, the SQL binding and the in-memory rule the API
// cache runs pick the same row, under both the hourly-vendor policy and the daily primary's.
func TestFXReadPolicy_SQLAndMemorySelectAgree(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	store, _ := openFXPolicyStore(t, ctx)

	base := time.Now().UTC().Truncate(time.Hour).Add(-24 * time.Hour)
	r := rand.New(rand.NewPCG(7, 11))
	if _, err := store.InsertFXFixingBatch(ctx, randomFixings(r, base, 300)); err != nil {
		t.Fatalf("InsertFXFixingBatch: %v", err)
	}
	const maxAge = 76 * time.Hour
	for _, policy := range []timescale.FXReadPolicy{{}, timescale.FXReadPolicyFor(forex.FrankfurterSource)} {
		store.SetFXReadPolicy(policy)
		rows, _, err := store.LoadFXFixingWindow(ctx, 30*24*time.Hour, time.Time{})
		if err != nil {
			t.Fatalf("LoadFXFixingWindow: %v", err)
		}
		byTicker := map[string][]timescale.FXFixing{}
		for _, f := range rows {
			if policy.IsExcluded(f.Source) || (!policy.Active() && timescale.FXDailySource(f.Source)) {
				t.Fatalf("policy %+v: window served excluded row %+v", policy, f)
			}
			byTicker[f.Ticker] = append(byTicker[f.Ticker], f)
		}
		for i := range 150 {
			e := base.Add(-time.Duration(r.IntN(10*24*60)) * time.Minute).Add(48 * time.Hour)
			got, err := store.FXFixingAtOrBefore(ctx, []string{"EUR", "GBP", "AED"}, e, maxAge)
			if err != nil {
				t.Fatalf("FXFixingAtOrBefore: %v", err)
			}
			for _, tk := range []string{"EUR", "GBP", "AED"} {
				want, wantOK := policy.SelectFXFixing(byTicker[tk], e.Add(-timescale.FXFixingLag), maxAge)
				b, ok := got[tk]
				if ok != wantOK || (ok && (b.BarStart != want.BarStart || b.Grain != want.Grain || b.Generation != want.Generation ||
					b.Source != want.Source || !b.BindsAt.Equal(want.BindsAt))) {
					t.Fatalf("case %d policy %+v %s at %s: SQL %+v (ok=%v), memory %+v (ok=%v)", i, policy, tk, e, b.FXFixing, ok, want, wantOK)
				}
			}
		}
	}
}

// TestFXReadPolicy_EmptySourceBindsInSQLAndMemory: an empty source is not a daily label, so under both rules the SQL binds and
// loads it, as the in-memory rule does; the hourly rule binds it as it did before the daily primary existed.
func TestFXReadPolicy_EmptySourceBindsInSQLAndMemory(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	store, _ := openFXPolicyStore(t, ctx)
	end := time.Now().UTC().Truncate(time.Hour).Add(-2 * time.Hour)
	row := timescale.FXFixing{Ticker: "CHF", Grain: timescale.FXGrainHour, BarStart: end.Add(-time.Hour), BarEnd: end, RateUSD: "1.1", Source: ""}
	if _, err := store.InsertFXFixingBatch(ctx, []timescale.FXFixing{row}); err != nil {
		t.Fatalf("InsertFXFixingBatch: %v", err)
	}
	e := end.Add(timescale.FXFixingLag + time.Minute)
	for _, policy := range []timescale.FXReadPolicy{{}, timescale.FXReadPolicyFor(forex.FrankfurterSource)} {
		store.SetFXReadPolicy(policy)
		rows, _, err := store.LoadFXFixingWindow(ctx, 30*24*time.Hour, time.Time{})
		if err != nil {
			t.Fatalf("LoadFXFixingWindow: %v", err)
		}
		_, memOK := policy.SelectFXFixing(rows, e.Add(-timescale.FXFixingLag), 76*time.Hour)
		got, err := store.FXFixingAtOrBefore(ctx, []string{"CHF"}, e, 76*time.Hour)
		if err != nil {
			t.Fatalf("FXFixingAtOrBefore: %v", err)
		}
		if _, sqlOK := got["CHF"]; !sqlOK || !memOK || len(rows) != 1 {
			t.Errorf("policy %+v: SQL bound=%v, memory bound=%v, window rows=%d; want the empty-source row in all three", policy, sqlOK, memOK, len(rows))
		}
	}
}

// legacyFXFixingSelect is the binding query as it read before binds_at existed; the massive primary must answer exactly as it.
const legacyFXFixingSelect = `
	SELECT DISTINCT ON (ticker)
	       ticker, grain, bar_start, bar_end, rate_usd::text, source, generation
	  FROM fx_fixings
	 WHERE ticker = ANY($1::text[])
	   AND bar_end <= $2::timestamptz
	   AND bar_end >  $2::timestamptz - $3::interval
	   AND bar_start <  $2::timestamptz
	   AND bar_start >  $2::timestamptz - $3::interval - interval '1 day'
	 ORDER BY ticker, bar_end DESC, grain DESC, generation DESC
`

// legacyBindings runs [legacyFXFixingSelect] at cutoff: ticker → (grain+bar_start, rate text, source).
func legacyBindings(t *testing.T, ctx context.Context, db *sql.DB, cutoff time.Time) map[string][3]string {
	t.Helper()
	res, err := db.QueryContext(ctx, legacyFXFixingSelect, []string{"EUR", "JPY"}, cutoff, "76 hours")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Close() }()
	out := map[string][3]string{}
	for res.Next() {
		var tk, grain, rate, source string
		var start, end time.Time
		var gen int64
		if err := res.Scan(&tk, &grain, &start, &end, &rate, &source, &gen); err != nil {
			t.Fatal(err)
		}
		out[tk] = [3]string{grain + start.UTC().String(), rate, source}
	}
	if err := res.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// TestFXReadPolicy_MassivePrimaryBindsByteForByteAsBefore: with the default primary, every binding over vendor-written rows
// (no binds_at) is the legacy query's row, rate text byte for byte.
func TestFXReadPolicy_MassivePrimaryBindsByteForByteAsBefore(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	store, db := openFXPolicyStore(t, ctx)
	store.SetFXReadPolicy(timescale.FXReadPolicyFor("massive"))

	base := time.Now().UTC().Truncate(time.Hour)
	r := rand.New(rand.NewPCG(3, 5))
	var rows []timescale.FXFixing
	seen := map[string]bool{}
	for len(rows) < 300 {
		f := timescale.FXFixing{
			Ticker: []string{"EUR", "JPY"}[r.IntN(2)], Source: "massive", Generation: int64(r.IntN(2)),
			RateUSD: []string{"0.9120", "0.91200000001", "151.25", "1"}[r.IntN(4)],
		}
		if r.IntN(4) == 0 {
			f.Grain, f.BarStart = timescale.FXGrainDay, base.Truncate(24*time.Hour).AddDate(0, 0, -r.IntN(8))
			f.BarEnd = f.BarStart.Add(24 * time.Hour)
		} else {
			f.Grain, f.BarStart = timescale.FXGrainHour, base.Add(-time.Duration(r.IntN(200))*time.Hour)
			f.BarEnd = f.BarStart.Add(time.Hour)
		}
		if k := f.Ticker + f.Grain + f.BarStart.String() + string(rune('0'+f.Generation)); !seen[k] {
			seen[k] = true
			rows = append(rows, f)
		}
	}
	if _, err := store.InsertFXFixingBatch(ctx, rows); err != nil {
		t.Fatalf("InsertFXFixingBatch: %v", err)
	}
	const maxAge = 76 * time.Hour
	for i := range 200 {
		e := base.Add(-time.Duration(r.IntN(9*24*60)) * time.Minute).Add(24 * time.Hour)
		got, err := store.FXFixingAtOrBefore(ctx, []string{"EUR", "JPY"}, e, maxAge)
		if err != nil {
			t.Fatalf("FXFixingAtOrBefore: %v", err)
		}
		legacy := legacyBindings(t, ctx, db, e.Add(-timescale.FXFixingLag))
		for _, tk := range []string{"EUR", "JPY"} {
			b, ok := got[tk]
			want, wantOK := legacy[tk]
			if ok != wantOK || (ok && [3]string{b.Grain + b.BarStart.String(), b.RateUSD, b.Source} != want) {
				t.Fatalf("case %d %s at %s: now %+v (ok=%v), legacy %v (ok=%v)", i, tk, e, b.FXFixing, ok, want, wantOK)
			}
		}
	}
}

// TestFXReadPolicy_DailyPrimaryNeverServesTheHourlyVendor: under the daily primary no fiat read path returns a massive row,
// and a daily binding lives 124h; the zero policy reads the same database exactly as before.
func TestFXReadPolicy_DailyPrimaryNeverServesTheHourlyVendor(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	store, _ := openFXPolicyStore(t, ctx)

	day := time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, -6)
	fixings := []timescale.FXFixing{
		{Ticker: "EUR", Grain: timescale.FXGrainHour, BarStart: day.AddDate(0, 0, 4), BarEnd: day.AddDate(0, 0, 4).Add(time.Hour), RateUSD: "0.95", Source: "massive"},
		{Ticker: "EUR", Grain: timescale.FXGrainDay, BarStart: day, BarEnd: day.Add(16 * time.Hour), BindsAt: day.Add(16 * time.Hour), RateUSD: "0.91116", Source: forex.FrankfurterSource, Provider: "ECB"},
	}
	if _, err := store.InsertFXFixingBatch(ctx, fixings); err != nil {
		t.Fatalf("InsertFXFixingBatch: %v", err)
	}
	if err := store.InsertFXQuoteBatch(ctx, []timescale.FXQuote{
		{Bucket: day, Ticker: "EUR", RateUSD: 0.91116, Source: forex.FrankfurterSource},
		{Bucket: day.AddDate(0, 0, 1), Ticker: "EUR", RateUSD: 0.95, Source: "massive"},
		{Bucket: day.AddDate(0, 0, 1), Ticker: "JPY", RateUSD: 150},
	}); err != nil {
		t.Fatalf("InsertFXQuoteBatch: %v", err)
	}
	const maxAge = 76 * time.Hour
	e := day.Add(16*time.Hour + timescale.FXFixingLag + 120*time.Hour) // the daily row is 120h old here

	legacy, err := store.FXFixingAtOrBefore(ctx, []string{"EUR"}, e, maxAge)
	if err != nil || legacy["EUR"].Source != "massive" {
		t.Fatalf("zero policy: %+v %v, want the massive bar", legacy, err)
	}

	store.SetFXReadPolicy(timescale.FXReadPolicyFor(forex.FrankfurterSource))
	got, err := store.FXFixingAtOrBefore(ctx, []string{"EUR"}, e, maxAge)
	if err != nil || got["EUR"].Source != forex.FrankfurterSource || got["EUR"].RateUSD != "0.91116" || got["EUR"].Provider != "ECB" {
		t.Fatalf("daily primary at 120h: %+v %v, want the frankfurter row inside 124h", got, err)
	}
	if got, err := store.FXFixingAtOrBefore(ctx, []string{"EUR"}, e.Add(5*time.Hour), maxAge); err != nil || len(got) != 0 {
		t.Fatalf("daily primary at 125h: %+v %v, want withheld", got, err)
	}
	latest, err := store.LatestFXQuotes(ctx, day.AddDate(0, 0, -1))
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range latest {
		if q.Source == "massive" || q.Source == "" {
			t.Errorf("LatestFXQuotes served %+v under the daily primary", q)
		}
	}
	hist, err := store.ListFXHistory(ctx, "EUR", day.AddDate(0, 0, -1), day.AddDate(0, 0, 2))
	if err != nil || len(hist) != 1 || hist[0].Source != forex.FrankfurterSource {
		t.Fatalf("ListFXHistory: %+v %v, want the frankfurter day only", hist, err)
	}
	if _, ok, err := store.FXQuoteBucketAtOrBefore(ctx, "JPY", day.AddDate(0, 0, 2), 7*24*time.Hour); err != nil || ok {
		t.Fatalf("FXQuoteBucketAtOrBefore served an unattributed row: ok=%v err=%v", ok, err)
	}
}

// TestOpsFXStore_FollowsForexPrimary: an ops store opened under forex.primary = frankfurter refuses the hourly vendor's rows; under
// massive it reads them as before.
func TestOpsFXStore_FollowsForexPrimary(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	dsn := startTimescale(t, ctx)
	applyMigrations(t, dsn)
	d := time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, -1)
	for _, primary := range []string{config.ForexPrimaryMassive, config.ForexPrimaryFrankfurter} {
		cfg := config.Default()
		cfg.Storage.PostgresDSN, cfg.Forex.Primary = dsn, primary
		store, err := opsutil.OpenFXStore(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = store.Close() })
		if primary == config.ForexPrimaryMassive {
			if err := store.InsertFXQuoteBatch(ctx, []timescale.FXQuote{{Bucket: d, Ticker: "EUR", RateUSD: 0.9, Source: "massive"}}); err != nil {
				t.Fatal(err)
			}
		}
		rows, err := store.LatestFXQuotes(ctx, d.AddDate(0, 0, -7))
		if err != nil {
			t.Fatal(err)
		}
		if served := len(rows) == 1; served != (primary == config.ForexPrimaryMassive) {
			t.Errorf("primary %s: massive row served = %v", primary, served)
		}
	}
}

// TestHistoryFromECB_SeededPegsStartWhenTheyBegan: under the seeded policy a peg's history exists only inside its rows'
// windows: no TMT before its 2009 redenomination, 2.85 until 2015 and 3.5 after; no SVC before 2001; CUP withheld at every date.
func TestHistoryFromECB_SeededPegsStartWhenTheyBegan(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	store, _ := openFXPolicyStore(t, ctx)
	rows, err := store.FXSourcePolicies(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var recs []frankfurter.Rate
	for _, d := range []string{"2000-06-01", "2008-06-02", "2012-06-01", "2016-06-01", "2022-06-01"} {
		recs = append(recs, frankfurter.Rate{Date: d, Base: "EUR", Quote: "USD", Rate: "1.1"})
	}
	got := map[string]string{}
	for _, r := range forex.HistoryFromECB(recs, forex.PoliciesFromRows(rows)) {
		got[r.Ticker+" "+r.Date] = r.Rate
	}
	want := map[string]string{
		"TMT 2000-06-01": "", "TMT 2008-06-02": "", "TMT 2012-06-01": "2.85", "TMT 2016-06-01": "3.5",
		"CUP 2016-06-01": "", "CUP 2022-06-01": "", "SVC 2000-06-01": "", "SVC 2012-06-01": "8.75",
		"SAR 2000-06-01": "3.75",
	}
	for k, w := range want {
		if got[k] != w {
			t.Errorf("%s = %q, want %q", k, got[k], w)
		}
	}
}

// TestRederiveFXQuotes_ArchivesBeforeOverwriting: a re-derive keeps every value it replaces in fx_quotes_archive, writes the
// exact text, leaves a higher-generation row alone, and a second apply of the same run changes nothing.
func TestRederiveFXQuotes_ArchivesBeforeOverwriting(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	store, db := openFXPolicyStore(t, ctx)

	d1, d2, d3 := time.Date(2020, 3, 2, 0, 0, 0, 0, time.UTC), time.Date(2020, 3, 3, 0, 0, 0, 0, time.UTC), time.Date(2020, 3, 4, 0, 0, 0, 0, time.UTC)
	if err := store.InsertFXQuoteBatch(ctx, []timescale.FXQuote{
		{Bucket: d1, Ticker: "EUR", RateUSD: 0.9, Source: "massive"},
		{Bucket: d2, Ticker: "EUR", RateUSD: 0.8, Source: "massive"},
	}); err != nil {
		t.Fatal(err)
	}
	store.SetDeriveGeneration(1_000_000_000_000)
	if err := store.InsertFXQuoteBatch(ctx, []timescale.FXQuote{{Bucket: d2, Ticker: "EUR", RateUSD: 0.85, Source: "ecb"}}); err != nil {
		t.Fatal(err)
	}
	store.SetDeriveGeneration(1_700_000_000)
	rows := []timescale.FXQuoteText{
		{Bucket: d1, Ticker: "EUR", RateUSD: "0.911161731207289293849658314350797266", Source: forex.HistoricalSource},
		{Bucket: d2, Ticker: "EUR", RateUSD: "0.9", Source: forex.HistoricalSource},
		{Bucket: d3, Ticker: "EUR", RateUSD: "0.92", Source: forex.HistoricalSource},
	}
	// The 2020 chunks are past the policy's age but not yet compressed, so the run recompresses them first.
	run := timescale.FXRederiveOptions{Run: "sha256:test", DecompressChunks: true}
	plan, err := store.PlanFXRederive(ctx, run.Run, rows)
	if err != nil || plan["EUR"] != (timescale.FXRederiveCounts{Archive: 1, Overwrite: 1, Insert: 1}) {
		t.Fatalf("plan = %+v err=%v, want 1/1/1", plan, err)
	}
	got, err := store.RederiveFXQuotes(ctx, run, rows)
	if err != nil || got["EUR"] != plan["EUR"] {
		t.Fatalf("applied = %+v err=%v, want the plan %+v", got, err, plan)
	}
	var arch, d1Text, d2Text string
	if err := db.QueryRowContext(ctx, `SELECT
		(SELECT rate_usd::text || '/' || source FROM fx_quotes_archive WHERE ticker = 'EUR' AND bucket = $1 AND archive_run = 'sha256:test'),
		(SELECT rate_usd::text FROM fx_quotes WHERE ticker = 'EUR' AND bucket = $1),
		(SELECT rate_usd::text FROM fx_quotes WHERE ticker = 'EUR' AND bucket = $2)`, d1, d2).Scan(&arch, &d1Text, &d2Text); err != nil {
		t.Fatal(err)
	}
	if arch != "0.9/massive" || d1Text != "0.911161731207289293849658314350797266" || d2Text != "0.85" {
		t.Errorf("archive %q, d1 %q, d2 %q; want the massive value archived, the exact text written, the higher generation kept", arch, d1Text, d2Text)
	}
	if again, err := store.RederiveFXQuotes(ctx, run, rows); err != nil || len(again) != 0 {
		t.Errorf("second apply = %+v err=%v, want no change", again, err)
	}
}

// TestRederiveFXQuotes_RollbackServesTheRederivedHistory pins the rollback boundary: after a re-derive is applied, setting
// forex.primary back to massive serves the re-derived rows for the buckets it overwrote (the hourly values exist only in
// fx_quotes_archive), and the hourly values for buckets it left alone.
func TestRederiveFXQuotes_RollbackServesTheRederivedHistory(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	store, db := openFXPolicyStore(t, ctx)

	d1, d2 := time.Date(2020, 4, 1, 0, 0, 0, 0, time.UTC), time.Date(2020, 4, 2, 0, 0, 0, 0, time.UTC)
	if err := store.InsertFXQuoteBatch(ctx, []timescale.FXQuote{
		{Bucket: d1, Ticker: "EUR", RateUSD: 0.9, Source: "massive"},
		{Bucket: d2, Ticker: "EUR", RateUSD: 0.8, Source: "massive"},
	}); err != nil {
		t.Fatal(err)
	}
	store.SetDeriveGeneration(1_700_000_000)
	run := timescale.FXRederiveOptions{Run: "sha256:rollback", DecompressChunks: true}
	if _, err := store.RederiveFXQuotes(ctx, run, []timescale.FXQuoteText{
		{Bucket: d1, Ticker: "EUR", RateUSD: "0.91", Source: forex.HistoricalSource},
	}); err != nil {
		t.Fatal(err)
	}
	store.UseForexPrimary(config.ForexPrimaryMassive, time.Time{})
	got, err := store.ListFXHistory(ctx, "EUR", d1, d2)
	if err != nil {
		t.Fatal(err)
	}
	served := map[time.Time]string{}
	for _, q := range got {
		served[q.Bucket.UTC()] = q.RateUSDText + "/" + q.Source
	}
	if served[d1] != "0.91/"+forex.HistoricalSource || served[d2] != "0.8/massive" {
		t.Errorf("after rollback served %v; want d1 re-derived, d2 the hourly value", served)
	}
	var archived string
	if err := db.QueryRowContext(ctx, `SELECT rate_usd::text FROM fx_quotes_archive WHERE ticker = 'EUR' AND bucket = $1 AND archive_run = $2`,
		d1, run.Run).Scan(&archived); err != nil || archived != "0.9" {
		t.Errorf("archive holds %q (err %v), want the hourly 0.9", archived, err)
	}
}

// TestRederiveFXQuotes_ResumesOverCompressedChunks: a run over compressed chunks refuses unless allowed to decompress; a run
// stopped after its first commit, with a later original already archived, resumes to the right rows with every original
// archived exactly once, the chunks recompressed and the compression policy scheduled again.
func TestRederiveFXQuotes_ResumesOverCompressedChunks(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	store, db := openFXPolicyStore(t, ctx)
	var orig []timescale.FXQuote
	var rows []timescale.FXQuoteText
	for _, m := range []time.Month{1, 4, 8} {
		for d := 1; d <= 3; d++ {
			b := time.Date(2019, m, d, 0, 0, 0, 0, time.UTC)
			orig = append(orig, timescale.FXQuote{Bucket: b, Ticker: "GBP", RateUSD: 1.25, Source: "massive"})
			rows = append(rows, timescale.FXQuoteText{Bucket: b, Ticker: "GBP", RateUSD: fmt.Sprintf("1.2%d%d", m, d), Source: forex.HistoricalSource})
		}
	}
	if err := store.InsertFXQuoteBatch(ctx, orig); err != nil {
		t.Fatal(err)
	}
	mustExec(t, ctx, db, `SELECT compress_chunk(c) FROM show_chunks('fx_quotes') c`)
	run := timescale.FXRederiveOptions{Run: "sha256:resume"}
	if _, err := store.RederiveFXQuotes(ctx, run, rows); !errors.Is(err, timescale.ErrFXRederiveCompressed) {
		t.Fatalf("apply without decompress: err=%v, want ErrFXRederiveCompressed", err)
	}
	run.DecompressChunks = true
	if _, err := store.RederiveFXQuotes(ctx, run, rows[:3]); err != nil {
		t.Fatalf("first chunk: %v", err)
	}
	mustExec(t, ctx, db, `INSERT INTO fx_quotes_archive (bucket, ticker, rate_usd, inverse_usd, source, observed_at, derive_generation, archive_run)
		SELECT bucket, ticker, rate_usd, inverse_usd, source, observed_at, derive_generation, 'sha256:resume'
		  FROM fx_quotes WHERE ticker = 'GBP' AND bucket = $1`, rows[3].Bucket)
	got, err := store.RederiveFXQuotes(ctx, run, rows)
	if err != nil || got["GBP"] != (timescale.FXRederiveCounts{Archive: 5, Overwrite: 6}) {
		t.Fatalf("resume = %+v err=%v, want 5 archived (one already was) and 6 overwritten", got, err)
	}
	var archived, dupes, wrong, uncompressed, unscheduled int
	if err := db.QueryRowContext(ctx, `SELECT
		(SELECT count(*) FROM fx_quotes_archive WHERE archive_run = 'sha256:resume' AND rate_usd = 1.25 AND source = 'massive'),
		(SELECT count(*) FROM (SELECT 1 FROM fx_quotes_archive GROUP BY ticker, bucket HAVING count(*) > 1) d),
		(SELECT count(*) FROM fx_quotes q JOIN unnest($1::timestamptz[], $2::numeric[]) u(b, r) ON q.bucket = u.b
		  WHERE q.ticker = 'GBP' AND (q.rate_usd <> u.r OR q.source <> 'frankfurter-historical')),
		(SELECT count(*) FROM timescaledb_information.chunks WHERE hypertable_name = 'fx_quotes' AND NOT is_compressed),
		(SELECT count(*) FROM timescaledb_information.jobs WHERE hypertable_name = 'fx_quotes' AND proc_name = 'policy_compression' AND NOT scheduled)`,
		fxBuckets(rows), fxRates(rows)).Scan(&archived, &dupes, &wrong, &uncompressed, &unscheduled); err != nil {
		t.Fatal(err)
	}
	if archived != len(orig) || dupes != 0 || wrong != 0 || uncompressed != 0 || unscheduled != 0 {
		t.Errorf("archived %d (want %d), duplicate archives %d, wrong rows %d, uncompressed chunks %d, unscheduled policy %d",
			archived, len(orig), dupes, wrong, uncompressed, unscheduled)
	}
}

// TestRederiveFXQuotes_RecoversFromAKilledRun: a second run refuses while another session holds the lock. A run killed between
// decompressing a chunk and writing it leaves the policy paused and the chunk decompressed; the next run refuses with the
// statement that re-enables the policy, then refuses the leftover chunk by name unless allowed to decompress, then recompresses
// it first and completes.
func TestRederiveFXQuotes_RecoversFromAKilledRun(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	store, db := openFXPolicyStore(t, ctx)
	var orig []timescale.FXQuote
	var rows []timescale.FXQuoteText
	for d := 1; d <= 3; d++ {
		b := time.Date(2019, 1, d, 0, 0, 0, 0, time.UTC)
		orig = append(orig, timescale.FXQuote{Bucket: b, Ticker: "GBP", RateUSD: 1.25, Source: "massive"})
		rows = append(rows, timescale.FXQuoteText{Bucket: b, Ticker: "GBP", RateUSD: fmt.Sprintf("1.3%d", d), Source: forex.HistoricalSource})
	}
	if err := store.InsertFXQuoteBatch(ctx, orig); err != nil {
		t.Fatal(err)
	}
	mustExec(t, ctx, db, `SELECT compress_chunk(c) FROM show_chunks('fx_quotes') c`)
	run := timescale.FXRederiveOptions{Run: "sha256:killed", DecompressChunks: true}

	holder, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	mustExecConn(t, ctx, holder, `SELECT pg_advisory_lock($1)`, timescale.FXRederiveLockKey)
	if _, err := store.RederiveFXQuotes(ctx, run, rows); err == nil || !strings.Contains(err.Error(), "already running") {
		t.Fatalf("run beside a held lock: err=%v, want the already-running refusal", err)
	}
	mustExecConn(t, ctx, holder, `SELECT pg_advisory_unlock($1)`, timescale.FXRederiveLockKey)
	_ = holder.Close()

	var job int
	if err := db.QueryRowContext(ctx, `SELECT job_id FROM timescaledb_information.jobs
		WHERE hypertable_name = 'fx_quotes' AND proc_name = 'policy_compression'`).Scan(&job); err != nil {
		t.Fatal(err)
	}
	mustExec(t, ctx, db, `SELECT alter_job($1, scheduled => false)`, job)
	mustExec(t, ctx, db, `SELECT decompress_chunk(c) FROM show_chunks('fx_quotes') c`)
	enable := fmt.Sprintf("SELECT alter_job(%d, scheduled => true);", job)
	if _, err := store.RederiveFXQuotes(ctx, run, rows); err == nil || !strings.Contains(err.Error(), enable) {
		t.Fatalf("run over a paused policy: err=%v, want a refusal printing %q", err, enable)
	}
	mustExec(t, ctx, db, enable)
	if _, err := store.RederiveFXQuotes(ctx, timescale.FXRederiveOptions{Run: run.Run}, rows); !errors.Is(err, timescale.ErrFXRederiveCompressed) ||
		!strings.Contains(err.Error(), "_chunk are decompressed") {
		t.Fatalf("run over a leftover chunk without decompression: err=%v, want it refused by name", err)
	}
	got, err := store.RederiveFXQuotes(ctx, run, rows)
	if err != nil || got["GBP"] != (timescale.FXRederiveCounts{Archive: 3, Overwrite: 3}) {
		t.Fatalf("resume = %+v err=%v, want 3 archived and 3 overwritten", got, err)
	}
	var uncompressed, unscheduled int
	if err := db.QueryRowContext(ctx, `SELECT
		(SELECT count(*) FROM timescaledb_information.chunks WHERE hypertable_name = 'fx_quotes' AND NOT is_compressed),
		(SELECT count(*) FROM timescaledb_information.jobs WHERE job_id = $1 AND NOT scheduled)`, job).Scan(&uncompressed, &unscheduled); err != nil {
		t.Fatal(err)
	}
	if uncompressed != 0 || unscheduled != 0 {
		t.Errorf("after resume: %d uncompressed chunks, policy unscheduled %d; want 0 and 0", uncompressed, unscheduled)
	}
}

func mustExecConn(t *testing.T, ctx context.Context, c *sql.Conn, q string, args ...any) {
	t.Helper()
	if _, err := c.ExecContext(ctx, q, args...); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
}

func fxBuckets(rows []timescale.FXQuoteText) []time.Time {
	out := make([]time.Time, len(rows))
	for i, r := range rows {
		out[i] = r.Bucket
	}
	return out
}

func fxRates(rows []timescale.FXQuoteText) []string {
	out := make([]string, len(rows))
	for i, r := range rows {
		out[i] = r.RateUSD
	}
	return out
}

// TestRecordFXObservations_InsertsOnlyChanges: a re-fetch of the same cells appends a fetch row and nothing else; a revised
// cell appends under the new fetch's generation, and the old value stays.
// TestRecordFXObservations_BaseAndCarryForward: the same cell in two bases is two cells; a weekend blend day carrying Friday's
// rate and contributor date forward is not a change, while one with a newer contributor date is.
func TestRecordFXObservations_BaseAndCarryForward(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	store, db := openFXPolicyStore(t, ctx)
	fri, sat, sun := time.Date(2026, 11, 27, 0, 0, 0, 0, time.UTC), time.Date(2026, 11, 28, 0, 0, 0, 0, time.UTC), time.Date(2026, 11, 29, 0, 0, 0, 0, time.UTC)
	fetch := forex.ObservationFetch{FetchedAt: sun, Endpoint: "/v2/rates", HTTPStatus: 200}
	cells := []forex.Observation{
		{Series: forex.SeriesProvider, Provider: "ECB", Ticker: "USD", Base: "EUR", ValueDate: fri, Rate: "1.0957", ObsDate: "2026-11-27"},
		{Series: forex.SeriesProvider, Provider: "ECB", Ticker: "USD", ValueDate: fri, Rate: "1.0957", ObsDate: "2026-11-27"},
		{Series: forex.SeriesBlend, Ticker: "GBP", ValueDate: fri, Rate: "0.76244", ObsDate: "2026-11-27"},
		{Series: forex.SeriesBlend, Ticker: "GBP", ValueDate: sat, Rate: "0.76244", ObsDate: "2026-11-27"},
		{Series: forex.SeriesBlend, Ticker: "GBP", ValueDate: sun, Rate: "0.76244", ObsDate: "2026-11-29"},
	}
	if n, err := store.RecordFXObservations(ctx, fetch, cells); err != nil || n != 4 {
		t.Fatalf("changed=%d err=%v, want 4 (both bases, Friday, and Sunday's new contributor date)", n, err)
	}
	var eur int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM fx_observations WHERE base = 'EUR' AND provider = 'ECB'`).Scan(&eur); err != nil || eur != 1 {
		t.Errorf("EUR-base ECB rows = %d err=%v, want 1", eur, err)
	}
	if n, err := store.RecordFXObservations(ctx, fetch, cells[3:4]); err != nil || n != 0 {
		t.Errorf("Saturday carry-forward alone: changed=%d err=%v, want 0", n, err)
	}
}

// TestInsertFXQuoteBatch_StoresTheExactText: a quote carrying its published decimal text stores that text, not the float.
func TestInsertFXQuoteBatch_StoresTheExactText(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	store, db := openFXPolicyStore(t, ctx)
	d := time.Date(2026, 11, 27, 0, 0, 0, 0, time.UTC)
	const text = "0.911161731207289293849658314350797266"
	if err := store.InsertFXQuoteBatch(ctx, []timescale.FXQuote{{Bucket: d, Ticker: "EUR", RateUSD: 0.9111617312072893, RateUSDText: text, Source: "frankfurter"}}); err != nil {
		t.Fatal(err)
	}
	var got string
	if err := db.QueryRowContext(ctx, `SELECT rate_usd::text FROM fx_quotes WHERE ticker = 'EUR' AND bucket = $1`, d).Scan(&got); err != nil || got != text {
		t.Errorf("rate_usd = %q err=%v, want %q", got, err, text)
	}
}

func TestRecordFXObservations_InsertsOnlyChanges(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	store, db := openFXPolicyStore(t, ctx)

	d := time.Date(2026, 11, 27, 0, 0, 0, 0, time.UTC)
	cells := []forex.Observation{
		{Series: forex.SeriesBlend, Ticker: "LBP", ValueDate: d, Rate: "89500.0"},
		{Series: forex.SeriesProvider, Provider: "BDL", Ticker: "LBP", ValueDate: d, Rate: "89500", ObsDate: "2026-11-26"},
	}
	fetch := forex.ObservationFetch{FetchedAt: d.Add(18 * time.Hour), Endpoint: "/v2/rates", HTTPStatus: 200, Latency: 120 * time.Millisecond}
	for i, want := range []int{2, 0} {
		n, err := store.RecordFXObservations(ctx, fetch, cells)
		if err != nil || n != want {
			t.Fatalf("fetch %d: changed=%d err=%v, want %d", i, n, err, want)
		}
	}
	cells[1].Rate = "89600"
	if n, err := store.RecordFXObservations(ctx, fetch, cells); err != nil || n != 1 {
		t.Fatalf("revised fetch: changed=%d err=%v, want 1", n, err)
	}
	if n, err := store.RecordFXObservations(ctx, forex.ObservationFetch{FetchedAt: fetch.FetchedAt, Endpoint: "/v2/rates", HTTPStatus: 429, Error: "rate limited"}, nil); err != nil || n != 0 {
		t.Fatalf("failed fetch: changed=%d err=%v", n, err)
	}

	var fetches, obs int
	var blendText string
	if err := db.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM fx_observation_fetches), (SELECT count(*) FROM fx_observations),
		(SELECT rate::text FROM fx_observations WHERE series = 'blend')`).Scan(&fetches, &obs, &blendText); err != nil {
		t.Fatal(err)
	}
	if fetches != 4 || obs != 3 || blendText != "89500.0" {
		t.Errorf("fetches=%d observations=%d blend=%q, want 4/3/\"89500.0\"", fetches, obs, blendText)
	}
	var sum int
	if err := db.QueryRowContext(ctx, `SELECT sum(cells_changed) FROM fx_observation_fetches`).Scan(&sum); err != nil || sum != obs {
		t.Errorf("sum(cells_changed)=%d err=%v, want %d", sum, err, obs)
	}

	rows, err := store.FXSourcePolicies(ctx)
	if err != nil {
		t.Fatalf("FXSourcePolicies: %v", err)
	}
	policies := forex.PoliciesFromRows(rows)
	for _, p := range policies {
		if err := p.Validate(); err != nil {
			t.Errorf("seeded policy %s does not validate: %v", p.Ticker, err)
		}
	}
	if aed, ok := forex.PolicyAt(policies, d)["AED"]; !ok || aed.Kind != forex.PolicyPeg || aed.PegTickerUnits != "3.6725" {
		t.Errorf("AED policy = %+v, want the 3.6725 peg", aed)
	}
}
