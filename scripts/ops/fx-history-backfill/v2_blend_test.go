package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/sources/external/forex"
	"github.com/Stellar-Index/StellarIndex/internal/sources/external/frankfurter"
)

// TestSnapshotV2_BlendHistoryAndCoverage: a blend ticker and a non-ECB provider ticker get history from the blend request, a
// ticker the responses never carry is reported NONE, and a re-run is served from the chunk cache.
func TestSnapshotV2_BlendHistoryAndCoverage(t *testing.T) {
	rangeBody, err := os.ReadFile("../../../internal/sources/external/frankfurter/testdata/v2_rates_range_providers.json")
	if err != nil {
		t.Fatal(err)
	}
	rangeBody = []byte(strings.Replace(string(rangeBody), "[", `[{"date":"2026-11-27","base":"USD","quote":"GBP","rate":0.76244},`, 1))
	ecbBody, err := os.ReadFile("../../../internal/sources/external/forex/testdata/frankfurter_ecb_eur.json")
	if err != nil {
		t.Fatal(err)
	}
	var hits []string
	srv := rangeServer(t, map[string][]byte{"/rates": rangeBody, "/providers/ECB/rates": ecbBody}, &hits, 0)
	from := time.Date(1999, 1, 1, 0, 0, 0, 0, time.UTC)
	row := func(p forex.SourcePolicy) forex.SourcePolicy {
		p.EffectiveFrom, p.Citation = from, "c"
		return p
	}
	policies := []forex.SourcePolicy{
		row(forex.SourcePolicy{Ticker: "EUR", Kind: forex.PolicyProvider, ProviderKey: "ECB"}),
		row(forex.SourcePolicy{Ticker: "LBP", Kind: forex.PolicyProvider, ProviderKey: "BDL"}),
		row(forex.SourcePolicy{Ticker: "GBP", Kind: forex.PolicyBlend}),
		row(forex.SourcePolicy{Ticker: "XYZ", Kind: forex.PolicyBlend}),
	}
	cfg := backfillConfig{
		from: time.Date(2026, 11, 26, 0, 0, 0, 0, time.UTC), to: time.Date(2026, 11, 27, 0, 0, 0, 0, time.UTC),
		chunkYears: 5, dryRun: true, snapshotOut: filepath.Join(t.TempDir(), "snap.csv"),
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	var out bytes.Buffer
	v2 := frankfurter.NewV2().WithBase(srv.URL)
	if err := snapshotV2(context.Background(), logger, v2, policies, cfg, &out); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"GBP\t2026-11-27", "LBP\t2026-11-26", "XYZ\tNONE"} {
		if !strings.Contains(out.String(), want+"\n") {
			t.Errorf("coverage lacks %q:\n%s", want, out.String())
		}
	}
	if _, err := os.Stat(cfg.snapshotOut); !os.IsNotExist(err) {
		t.Errorf("dry run wrote the snapshot (stat err %v)", err)
	}
	n := len(hits)
	cfg.dryRun = false
	if err := snapshotV2(context.Background(), logger, v2, policies, cfg, io.Discard); err != nil {
		t.Fatal(err)
	}
	if len(hits) != n {
		t.Errorf("re-run made %d requests, want none (cached)", len(hits)-n)
	}
	b, err := os.ReadFile(cfg.snapshotOut)
	if err != nil || !strings.Contains(string(b), "2026-11-27,GBP,0.76244,frankfurter-historical") {
		t.Errorf("snapshot lacks the GBP blend row (err %v):\n%s", err, b)
	}
}

// TestChunkCache_KeyedByQueryAndCheckedBeforeCaching: the same range under a different ticker set is a cache miss, and a
// response cut short (a 200 missing its last record) is an error that caches nothing.
func TestChunkCache_KeyedByQueryAndCheckedBeforeCaching(t *testing.T) {
	body, err := os.ReadFile("../../../internal/sources/external/frankfurter/testdata/v2_rates_range_providers.json")
	if err != nil {
		t.Fatal(err)
	}
	body = []byte(strings.Replace(string(body), "[", `[{"date":"2026-11-27","base":"USD","quote":"GBP","rate":0.76244},`, 1))
	from, to := time.Date(2026, 11, 26, 0, 0, 0, 0, time.UTC), time.Date(2026, 11, 27, 0, 0, 0, 0, time.UTC)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	ctx := context.Background()

	var hits []string
	v2 := frankfurter.NewV2().WithBase(rangeServer(t, map[string][]byte{"/rates": body}, &hits, 0).URL)
	cache, err := newChunkCache(t.TempDir(), logger)
	if err != nil {
		t.Fatal(err)
	}
	cache.spacing = 0
	for i, tickers := range [][]string{{"LBP"}, {"LBP"}, {"GBP", "LBP"}} {
		if _, err := fetchBlend(ctx, v2, cache, tickers, from, to); err != nil {
			t.Fatalf("fetch %d %v: %v", i, tickers, err)
		}
	}
	if len(hits) != 2 {
		t.Errorf("%d requests, want 2: the repeat cached, the wider ticker set a miss", len(hits))
	}

	dir := t.TempDir()
	short := frankfurter.NewV2().WithBase(rangeServer(t, map[string][]byte{"/rates": body}, &hits, 1).URL)
	cut, err := newChunkCache(dir, logger)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fetchBlend(ctx, short, cut, []string{"GBP", "LBP"}, from, to); err == nil || !strings.Contains(err.Error(), "truncated") {
		t.Errorf("truncated response: err = %v, want it refused as truncated", err)
	}
	if left, _ := os.ReadDir(dir); len(left) != 0 {
		t.Errorf("truncated response cached %d file(s)", len(left))
	}
}

// TestCheckCoverage_ECBEdgesAndBlendDays: ECB may start or end up to four days inside its range (Easter) and step five days
// between business days; the blend must have every calendar day.
func TestCheckCoverage_ECBEdgesAndBlendDays(t *testing.T) {
	t.Parallel()
	day := func(d int) time.Time { return time.Date(2026, 4, d, 0, 0, 0, 0, time.UTC) }
	recs := func(base, quote string, days ...int) []frankfurter.Rate {
		out := make([]frankfurter.Rate, len(days))
		for i, d := range days {
			out[i] = frankfurter.Rate{Date: day(d).Format(time.DateOnly), Base: base, Quote: quote, Rate: "1"}
		}
		return out
	}
	ecb := frankfurter.RangeQuery{From: day(3), To: day(20), Base: "EUR"}
	blend := frankfurter.RangeQuery{From: day(3), To: day(6), Quotes: []string{"GBP"}}
	for _, c := range []struct {
		name string
		q    frankfurter.RangeQuery
		recs []frankfurter.Rate
		edge int
		step int
		ok   bool
	}{
		{"ECB Easter gap inside, edges within four days", ecb, recs("EUR", "USD", 7, 8, 9, 14, 15, 16), edgeGapDays, maxStepDays, true},
		{"ECB first date five days in", ecb, recs("EUR", "USD", 8, 9, 14, 16), edgeGapDays, maxStepDays, false},
		{"ECB last date five days short", ecb, recs("EUR", "USD", 3, 7, 10, 15), edgeGapDays, maxStepDays, false},
		{"ECB six-day hole", ecb, recs("EUR", "USD", 3, 9, 15, 20), edgeGapDays, maxStepDays, false},
		{"ECB wrong base", ecb, recs("USD", "GBP", 3, 7, 10, 15, 20), edgeGapDays, maxStepDays, false},
		{"blend every day", blend, recs("USD", "GBP", 3, 4, 5, 6), 0, 1, true},
		{"blend missing a day", blend, recs("USD", "GBP", 3, 5, 6), 0, 1, false},
		{"blend missing its last day", blend, recs("USD", "GBP", 3, 4, 5), 0, 1, false},
		{"blend ticker not asked for", blend, recs("USD", "EUR", 3, 4, 5, 6), 0, 1, false},
	} {
		if err := checkCoverage(c.q, c.recs, c.edge, c.step); (err == nil) != c.ok {
			t.Errorf("%s: err = %v, want ok=%v", c.name, err, c.ok)
		}
	}
}

// rangeServer answers each path from its body, keeping the records inside the request's from/to and quotes as the API does,
// and dropping the last `drop` of them.
func rangeServer(t *testing.T, bodies map[string][]byte, hits *[]string, drop int) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*hits = append(*hits, r.URL.Path)
		body, ok := bodies[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		var recs []map[string]any
		if err := json.Unmarshal(body, &recs); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		q := r.URL.Query()
		quotes := map[string]bool{}
		for _, s := range strings.Split(q.Get("quotes"), ",") {
			quotes[s] = s != ""
		}
		var keep []map[string]any
		for _, rec := range recs {
			d, quote := rec["date"].(string), rec["quote"].(string)
			if d >= q.Get("from") && d <= q.Get("to") && (q.Get("quotes") == "" || quotes[quote]) {
				keep = append(keep, rec)
			}
		}
		keep = keep[:max(0, len(keep)-drop)]
		if err := json.NewEncoder(w).Encode(keep); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}
