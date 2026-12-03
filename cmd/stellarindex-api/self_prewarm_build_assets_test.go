// Copyright (c) 2026 Stellar Index contributors.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	v1 "github.com/Stellar-Index/StellarIndex/internal/api/v1"
)

// TestExplorerBuildWarmSet_MatchesExplorer: the warm asks exactly the reads the explorer build makes. The build takes its paths
// from build-warm-set.json, so a read added there and not here fails this test instead of reaching the API cold.
func TestExplorerBuildWarmSet_MatchesExplorer(t *testing.T) {
	raw, err := os.ReadFile("../../web/explorer/src/lib/build-warm-set.json")
	if err != nil {
		t.Fatal(err)
	}
	var explorer map[string]string
	if err := json.Unmarshal(raw, &explorer); err != nil {
		t.Fatal(err)
	}
	if !maps.Equal(explorer, explorerBuildWarmSet) {
		t.Fatalf("explorerBuildWarmSet = %v\nexplorer build reads %v", explorerBuildWarmSet, explorer)
	}
	// Every per-row read must expand from exactly one listing, or the warm would skip a read the build makes.
	rows := buildWarmListing{{AssetID: "native", Base: "native", Quote: "fiat:USD", Ticker: "EUR", Class: "fiat"}}
	for key, tmpl := range explorerBuildWarmSet {
		if strings.HasSuffix(key, "Listing") {
			continue
		}
		var got []string
		for listing := range buildWarmSlots {
			got = append(got, buildWarmPaths(map[string]string{key: tmpl}, listing, rows)...)
		}
		if len(got) != 1 || strings.Contains(got[0], "{") {
			t.Errorf("%s (%s) expands to %v; the warm cannot fill its slots", key, tmpl, got)
		}
	}
}

const testUSDC = "USDC-GA5ZSEJYB37JRC5AVCIA5MOP4RHTM335X2KGX3IHOJAPP5RE34K4KZVN"

const (
	// USDC has a 24h sparkline, so its embed reads no chart.
	testAssetRows  = `{"data":[{"asset_id":"native"},{"asset_id":"` + testUSDC + `","price_history_24h":[{"t":"x","p":"1"}]},{"asset_id":""}]}`
	testMarketRows = `{"data":[{"base":"native","quote":"` + testUSDC + `"},{"base":"crypto:BTC","quote":"fiat:USD"},{"base":"","quote":"x"}]}`
	// Only a fiat row has a currency page, and USD's reads no chart.
	testCurrencyRows = `{"data":[{"ticker":"EUR","class":"fiat"},{"ticker":"USD","class":"fiat"},{"ticker":"USDC","class":"stablecoin"},{"ticker":"","class":"fiat"}]}`
)

var testBuildReads = []string{
	"/v1/assets/native",
	"/v1/assets/" + testUSDC,
	"/v1/pools?asset=native&limit=100&order_by=volume_24h_usd_desc",
	"/v1/pools?asset=" + testUSDC + "&limit=100&order_by=volume_24h_usd_desc",
	"/v1/pools?base=native&quote=" + testUSDC + "&limit=50",
	"/v1/pools?base=crypto%3ABTC&quote=fiat%3AUSD&limit=50",
	"/v1/chart?asset=native&quote=" + testUSDC + "&timeframe=24h&granularity=1h",
	"/v1/chart?asset=crypto%3ABTC&quote=fiat%3AUSD&timeframe=24h&granularity=1h",
	"/v1/chart?asset=native&quote=fiat:USD&timeframe=24h&granularity=1h",
	"/v1/chart?asset=fiat:EUR&quote=fiat:USD&timeframe=1w&granularity=1d",
}

// testUnwarmedReads are reads the build never makes: USDC's embed uses its listing sparkline, and USD has no chart against itself.
var testUnwarmedReads = []string{
	"/v1/chart?asset=" + testUSDC + "&quote=fiat:USD&timeframe=24h&granularity=1h",
	"/v1/chart?asset=fiat:USD&quote=fiat:USD&timeframe=1w&granularity=1d",
}

// fakeAPI answers each path from a script: the i-th ask of a path gets script[path][i] (the last entry repeats), where an entry is
// a status (body: the listing rows for a listing path) or a literal body served 200. Unscripted paths answer 200, except fill-backed
// ones (/v1/pools, the /v1/markets listing) under fillFor, which models the markets cache: a cold ask starts a fill lasting fillFor and answers 503 (the request gave up),
// an ask during it joins it (503), an ask after it answers 200.
type fakeAPI struct {
	mu      sync.Mutex
	script  map[string][]any
	asks    map[string]int
	header  http.Header
	fillFor time.Duration
	now     func() time.Time

	fillEnd           map[string]time.Time
	filled            map[string]bool
	inFlight, maxFill int

	// cost, when set, is how far an ask of a path moves the fake clock (advance); maxActive is the most asks of one path in
	// flight at once.
	cost      func(path string) time.Duration
	advance   func(time.Duration)
	active    map[string]int
	maxActive int
}

func (f *fakeAPI) setCost(cost func(string) time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cost = cost
}

func (f *fakeAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := r.URL.RequestURI()
	f.mu.Lock()
	if f.active == nil {
		f.active = map[string]int{}
	}
	f.active[path]++
	f.maxActive = max(f.maxActive, f.active[path])
	var spent time.Duration
	if f.cost != nil {
		spent = f.cost(path)
	}
	f.mu.Unlock()
	if spent > 0 {
		f.advance(spent)
	}
	defer func() { f.mu.Lock(); f.active[path]--; f.mu.Unlock() }()
	f.mu.Lock()
	n := f.asks[path]
	f.asks[path]++
	entries := f.script[path]
	var entry any = http.StatusOK
	if len(entries) > 0 {
		entry = entries[min(n, len(entries)-1)]
	} else if f.fillFor > 0 && fillBacked(path) {
		entry = f.fillLocked(path)
	}
	f.mu.Unlock()
	for k, v := range f.header {
		w.Header()[k] = v
	}
	switch e := entry.(type) {
	case string:
		_, _ = w.Write([]byte(e))
	case int:
		w.WriteHeader(e)
		if e == http.StatusOK {
			switch path {
			case explorerBuildWarmSet["assetListing"]:
				_, _ = w.Write([]byte(testAssetRows))
			case explorerBuildWarmSet["marketListing"]:
				_, _ = w.Write([]byte(testMarketRows))
			case explorerBuildWarmSet["currencyListing"]:
				_, _ = w.Write([]byte(testCurrencyRows))
			}
		}
	}
}

func (f *fakeAPI) fillLocked(path string) int {
	now := f.now()
	for p, end := range f.fillEnd {
		if !now.Before(end) {
			delete(f.fillEnd, p)
			f.filled[p] = true
			f.inFlight--
		}
	}
	switch {
	case f.filled[path]:
		return http.StatusOK
	case !f.fillEnd[path].IsZero():
		return http.StatusServiceUnavailable
	}
	f.fillEnd[path] = now.Add(f.fillFor)
	f.inFlight++
	f.maxFill = max(f.maxFill, f.inFlight)
	return http.StatusServiceUnavailable
}

func (f *fakeAPI) asked(path string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.asks[path]
}

// runWarm runs a buildWarmer against f on a fake clock that advances by each sleep, returning the verdict, the log and the sleeps.
func runWarm(t *testing.T, f *fakeAPI) (string, string, []time.Duration) {
	t.Helper()
	w, logs, sleeps := fakeClockWarmer(t, f)
	state := w.run(context.Background())
	return state, logs.String(), *sleeps
}

// fakeClockWarmer is a buildWarmer against f on a fake clock that advances by each sleep, logging at debug to the returned
// buffer and recording each sleep.
func fakeClockWarmer(t *testing.T, f *fakeAPI) (*buildWarmer, *bytes.Buffer, *[]time.Duration) {
	t.Helper()
	var (
		logs   bytes.Buffer
		mu     sync.Mutex
		clock  = time.Unix(0, 0)
		sleeps []time.Duration
	)
	now := func() time.Time { mu.Lock(); defer mu.Unlock(); return clock }
	f.asks, f.now, f.fillEnd, f.filled = map[string]int{}, now, map[string]time.Time{}, map[string]bool{}
	f.advance = func(d time.Duration) { mu.Lock(); defer mu.Unlock(); clock = clock.Add(d) }
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	logger := slog.New(slog.NewTextHandler(&syncWriter{w: &logs}, &slog.HandlerOptions{Level: slog.LevelDebug}))
	w := newBuildWarmer(logger, func(path string) *http.Response {
		resp, err := http.Get(srv.URL + path)
		if err != nil {
			t.Errorf("GET %s: %v", path, err)
			return nil
		}
		return resp
	})
	w.now = now
	w.sleep = func(_ context.Context, d time.Duration) bool {
		mu.Lock()
		defer mu.Unlock()
		clock = clock.Add(d)
		sleeps = append(sleeps, d)
		return true
	}
	return w, &logs, &sleeps
}

type syncWriter struct {
	mu sync.Mutex
	w  *bytes.Buffer
}

func (s *syncWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.w.Write(p)
}

// TestBuildWarmer_WarmsEveryBuildRead: each listed asset gets its detail and pools reads, each listed market its pools read,
// spelled as the explorer spells them so they share the handler's cache key; all 200 is done.
func TestBuildWarmer_WarmsEveryBuildRead(t *testing.T) {
	f := &fakeAPI{}
	state, logs, _ := runWarm(t, f)
	if state != v1.BuildWarmDone {
		t.Fatalf("state %q, want done; log:\n%s", state, logs)
	}
	for _, p := range testBuildReads {
		if f.asked(p) != 1 {
			t.Errorf("%s asked %d times, want 1", p, f.asked(p))
		}
	}
	for _, p := range testUnwarmedReads {
		if f.asked(p) != 0 {
			t.Errorf("%s asked %d times; the build never reads it", p, f.asked(p))
		}
	}
	for _, p := range testBuildPriceBatches {
		if f.asked(p) != 1 {
			t.Errorf("%s asked %d times, want 1", p, f.asked(p))
		}
	}
	if got := len(f.asks); got != len(testBuildReads)+len(testBuildPriceBatches)+3 {
		t.Errorf("asked %d distinct paths, want %d reads + %d price batches + 3 listings: %v",
			got, len(testBuildReads), len(testBuildPriceBatches), f.asks)
	}
}

// testBuildPriceBatches is the price batches the build makes over the test listings: the assets against fiat:USD and against
// native, and each market quote's bases.
var testBuildPriceBatches = []string{
	"/v1/price/batch?asset_ids=" + testUSDC + "%2Cnative&quote=fiat%3AUSD",
	"/v1/price/batch?asset_ids=crypto%3ABTC&quote=fiat%3AUSD",
	"/v1/price/batch?asset_ids=" + testUSDC + "&quote=native",
	"/v1/price/batch?asset_ids=native&quote=" + testUSDC,
}

// The batches follow the build's own: sorted distinct ids in chunks of 100 per quote, without the quote itself or an id the
// pricing API cannot parse (either would 400 the whole batch).
func TestBuildWarmPriceBatchPaths_ChunksAsTheBuildDoes(t *testing.T) {
	var rows buildWarmListing
	add := func(base, quote string) {
		rows = append(rows, struct {
			AssetID         string     `json:"asset_id"`
			Base            string     `json:"base"`
			Quote           string     `json:"quote"`
			Ticker          string     `json:"ticker"`
			Class           string     `json:"class"`
			PriceHistory24h []struct{} `json:"price_history_24h"`
		}{Base: base, Quote: quote})
	}
	for i := 249; i >= 0; i-- {
		add(fmt.Sprintf("T%03d-%s", i, strings.TrimPrefix(testUSDC, "USDC-")), "native")
	}
	add("T000-"+strings.TrimPrefix(testUSDC, "USDC-"), "native") // listed twice
	add("native", "native")
	add("pool:abc", "native")
	add("unknown_asset", "native")
	add("native", testUSDC)
	paths := buildWarmPriceBatchPaths("marketListing", rows)
	if len(paths) != 4 {
		t.Fatalf("%d paths, want 3 chunks of the 250 native-quoted bases and 1 for the other quote: %v", len(paths), paths)
	}
	var ids []string
	for i, p := range paths[1:] {
		u, err := url.Parse(p)
		if err != nil || u.Path != "/v1/price/batch" || u.Query().Get("quote") != "native" {
			t.Fatalf("path %d: %q (%v)", i, p, err)
		}
		chunk := strings.Split(u.Query().Get("asset_ids"), ",")
		if len(chunk) > buildWarmPriceBatchChunk {
			t.Errorf("chunk %d has %d ids, over the batch cap", i, len(chunk))
		}
		ids = append(ids, chunk...)
	}
	if len(ids) != 250 || !slices.IsSorted(ids) || slices.Contains(ids, "native") {
		t.Errorf("%d native-quoted ids (sorted=%v); want the 250 distinct bases, sorted, without the quote", len(ids), slices.IsSorted(ids))
	}
	rows[0].AssetID, rows[1].AssetID = "native", testUSDC
	want := []string{
		"/v1/price/batch?asset_ids=" + testUSDC + "%2Cnative&quote=fiat%3AUSD",
		"/v1/price/batch?asset_ids=" + testUSDC + "&quote=native",
	}
	if got := buildWarmPriceBatchPaths("assetListing", rows); !slices.Equal(got, want) {
		t.Errorf("asset listing batches %v, want %v", got, want)
	}
	// The chunk size is the explorer's own.
	src, err := os.ReadFile("../../web/explorer/src/lib/price-batch.ts")
	if err != nil {
		t.Fatal(err)
	}
	if decl := fmt.Sprintf("export const PRICE_BATCH_GET_MAX_IDS = %d;", buildWarmPriceBatchChunk); !strings.Contains(string(src), decl) {
		t.Errorf("web/explorer/src/lib/price-batch.ts does not declare %q", decl)
	}
	if got := buildWarmPriceBatchPaths("currencyListing", rows); len(got) != 0 {
		t.Errorf("currency listing asked price batches: %v", got)
	}
}

// A price batch that never answers leaves the warm's verdict alone.
func TestBuildWarmer_FailingPriceBatchesDoNotChangeTheVerdict(t *testing.T) {
	f := &fakeAPI{script: map[string][]any{}}
	for _, p := range testBuildPriceBatches {
		f.script[p] = []any{http.StatusServiceUnavailable}
	}
	state, logs, _ := runWarm(t, f)
	if state != v1.BuildWarmDone {
		t.Fatalf("state %q, want done; log:\n%s", state, logs)
	}
	for _, p := range testBuildPriceBatches {
		if f.asked(p) != 1 {
			t.Errorf("%s asked %d times, want once and no retry", p, f.asked(p))
		}
	}
	if !strings.Contains(logs, `msg="explorer build warm price batches" paths=4 status="503=4"`) {
		t.Errorf("price batch outcome not logged:\n%s", logs)
	}
}

// TestBuildWarmer_HoldsAtMostTwoFills: a cold /v1/pools or /v1/markets fill outlives its request (503 at once, filled 30 s
// later), the markets listing's included. The warm
// re-asks the same path until it fills rather than starting another, so it never has more than two fills running and leaves the
// rest of the markets cache's six fill slots to real clients.
func TestBuildWarmer_HoldsAtMostTwoFills(t *testing.T) {
	f := &fakeAPI{fillFor: 30 * time.Second, header: http.Header{"Retry-After": {"5"}}}
	state, logs, _ := runWarm(t, f)
	if state != v1.BuildWarmDone {
		t.Fatalf("state %q, want done; log:\n%s", state, logs)
	}
	if f.maxFill > 2 || f.maxFill == 0 {
		t.Errorf("warm ran up to %d fills at once, want 1..2", f.maxFill)
	}
}

// TestBuildWarmer_FillHoldCountsFromTheRefusal: a fill starts when its ask reaches the API, which can be well after the lane
// took it (here 15 s), so the lane keeps re-asking until [buildWarmFillHold] after the refusal and sees the fill end; counting
// from before the ask it handed back the lane with the fill still running, and the next path started a third.
func TestBuildWarmer_FillHoldCountsFromTheRefusal(t *testing.T) {
	path := testBuildReads[2]
	f := &fakeAPI{fillFor: 30 * time.Second, header: http.Header{"Retry-After": {"5"}}}
	w, logs, _ := fakeClockWarmer(t, f)
	first := true
	f.setCost(func(string) time.Duration {
		if first {
			first = false
			return 15 * time.Second
		}
		return 0
	})
	if code := w.askUntilAnswered(context.Background(), path, true, w.now().Add(time.Hour)); code != http.StatusOK {
		t.Fatalf("returned %d with the fill still running; log:\n%s", code, logs)
	}
}

// TestBuildWarmer_RetriesAListingUntilItHasRows: a listing refused (503) at start is asked again until it has rows, so its
// per-row reads are warmed rather than skipped.
func TestBuildWarmer_RetriesAListingUntilItHasRows(t *testing.T) {
	markets := explorerBuildWarmSet["marketListing"]
	f := &fakeAPI{script: map[string][]any{markets: {http.StatusServiceUnavailable, `{"data":[]}`, http.StatusOK}}}
	state, logs, _ := runWarm(t, f)
	if state != v1.BuildWarmDone || f.asked(markets) != 3 {
		t.Fatalf("state %q after %d listing asks, want done after 3; log:\n%s", state, f.asked(markets), logs)
	}
	if f.asked("/v1/pools?base=crypto%3ABTC&quote=fiat%3AUSD&limit=50") != 1 {
		t.Error("the market's pools read was not warmed once its listing filled")
	}
}

// TestBuildWarmer_EmptyListingIsDone: a listing that answers 200 with no rows three times is legitimately empty (a network with
// no markets), so the warm is done once the other listing's reads are.
func TestBuildWarmer_EmptyListingIsDone(t *testing.T) {
	markets := explorerBuildWarmSet["marketListing"]
	f := &fakeAPI{script: map[string][]any{markets: {`{"data":[]}`}}}
	state, logs, _ := runWarm(t, f)
	if state != v1.BuildWarmDone || f.asked(markets) != buildWarmEmptyListingTries {
		t.Fatalf("state %q after %d listing asks, want done after %d; log:\n%s", state, f.asked(markets), buildWarmEmptyListingTries, logs)
	}
}

// TestBuildWarmer_RetriesAReadUntil200: a read refused at start is asked again until it answers 200, and each pass logs its
// status counts.
func TestBuildWarmer_RetriesAReadUntil200(t *testing.T) {
	read := "/v1/assets/native"
	f := &fakeAPI{script: map[string][]any{read: {http.StatusServiceUnavailable, http.StatusServiceUnavailable, http.StatusOK}}}
	state, logs, _ := runWarm(t, f)
	if state != v1.BuildWarmDone || f.asked(read) != 3 {
		t.Fatalf("state %q after %d asks of %s, want done after 3; log:\n%s", state, f.asked(read), read, logs)
	}
	if !strings.Contains(logs, `listing=assetListing pass=1 paths=5 status="200=4 503=1"`) ||
		!strings.Contains(logs, `listing=assetListing pass=3 paths=1 status="200=1"`) {
		t.Errorf("pass status breakdown not logged:\n%s", logs)
	}
}

// TestBuildWarmer_PersistentFailureIsIncomplete: a read that never answers 200 is retried until the budget ends and the verdict is
// incomplete (9 of 10 is under 98%), with the final breakdown naming it.
func TestBuildWarmer_PersistentFailureIsIncomplete(t *testing.T) {
	read := "/v1/assets/native"
	f := &fakeAPI{script: map[string][]any{read: {http.StatusServiceUnavailable}}}
	state, logs, _ := runWarm(t, f)
	if state != v1.BuildWarmIncomplete {
		t.Fatalf("state %q, want incomplete; log:\n%s", state, logs)
	}
	if f.asked(read) < 5 {
		t.Errorf("%s asked %d times within the budget, want repeated retries", read, f.asked(read))
	}
	if !strings.Contains(logs, `msg="explorer build warm finished" state=incomplete paths=10 ok=9`) ||
		!strings.Contains(logs, `status="-1=1 200=9"`) {
		t.Errorf("final breakdown not logged:\n%s", logs)
	}
}

// TestBuildWarmer_ClientErrorIsAnsweredNotRetried: a read the API refuses for good (/v1/markets lists a pair whose chart is
// withheld: 404; any 4xx but 408 and 429) is asked once and logged by status. One 400 in ten is past its share, so incomplete.
func TestBuildWarmer_ClientErrorIsAnsweredNotRetried(t *testing.T) {
	gone, bad, limited := testBuildReads[6], testBuildReads[7], testBuildReads[0]
	f := &fakeAPI{script: map[string][]any{
		gone:    {http.StatusNotFound},
		bad:     {http.StatusBadRequest},
		limited: {http.StatusTooManyRequests, http.StatusOK},
	}}
	_, logs, _ := runWarm(t, f)
	if f.asked(gone) != 1 || f.asked(bad) != 1 {
		t.Errorf("asked the 404 %d and the 400 %d times, want once each", f.asked(gone), f.asked(bad))
	}
	if f.asked(limited) != 2 {
		t.Errorf("asked the 429 %d times, want it retried to its 200", f.asked(limited))
	}
	if !strings.Contains(logs, `msg="explorer build warm finished" state=incomplete paths=10 ok=8 client_errors=2`) ||
		!strings.Contains(logs, `status="200=8 400=1 404=1"`) {
		t.Errorf("client errors not logged by status:\n%s", logs)
	}
}

// TestBuildWarmer_ClientErrorsPastTheirShareAreIncomplete: client errors leave the verdict's share only while they are a few;
// a warm whose every read answers 400 is incomplete and warns with the counts, not done on 0 of 0.
func TestBuildWarmer_ClientErrorsPastTheirShareAreIncomplete(t *testing.T) {
	script := map[string][]any{}
	for _, p := range testBuildReads {
		script[p] = []any{http.StatusBadRequest}
	}
	w, buf, _ := fakeClockWarmer(t, &fakeAPI{script: script})
	if state := w.run(context.Background()); state != v1.BuildWarmIncomplete {
		t.Fatalf("state %q with every read 400, want incomplete; log:\n%s", state, buf)
	}
	onlyRewarm(t, w, "asset_detail")
	w.rewarm(context.Background())
	logs := buf.String()
	if !strings.Contains(logs, `level=WARN msg="explorer build warm: client errors past their share" client_errors=10 paths=10 status="400=10"`) {
		t.Errorf("client-error warning not logged:\n%s", logs)
	}
	if !strings.Contains(logs, `level=WARN msg="explorer build rewarm cycle: client errors past their share" reads=asset_detail cycle=1 client_errors=2 paths=3 status="400=2"`) {
		t.Errorf("rewarm client-error warning not logged:\n%s", logs)
	}
}

// TestBuildWarmer_NotFoundIsAnsweredWhateverItsShare: a 404 is the API's answer for a listed pair with no chart (85 of 500 in
// production), so however many there are the warm is done and nothing warns; the count is still logged by status.
func TestBuildWarmer_NotFoundIsAnsweredWhateverItsShare(t *testing.T) {
	script := map[string][]any{
		testBuildReads[6]: {http.StatusNotFound},
		testBuildReads[7]: {http.StatusNotFound},
	}
	w, buf, _ := fakeClockWarmer(t, &fakeAPI{script: script})
	if state := w.run(context.Background()); state != v1.BuildWarmDone {
		t.Fatalf("state %q with 2 of 10 reads 404, want done; log:\n%s", state, buf)
	}
	onlyRewarm(t, w, "pair_chart")
	w.rewarm(context.Background())
	logs := buf.String()
	if !strings.Contains(logs, `state=done paths=10 ok=8 client_errors=2`) || !strings.Contains(logs, `status="200=8 404=2"`) {
		t.Errorf("404s not logged by status:\n%s", logs)
	}
	if strings.Contains(logs, "past their share") {
		t.Errorf("warned for 404s:\n%s", logs)
	}
}

// testAssetListing is an asset listing of n rows A0..A(n-1).
func testAssetListing(n int) string {
	var rows strings.Builder
	rows.WriteString(`{"data":[`)
	for i := range n {
		if i > 0 {
			rows.WriteByte(',')
		}
		fmt.Fprintf(&rows, `{"asset_id":"A%d"}`, i)
	}
	rows.WriteString(`]}`)
	return rows.String()
}

// TestBuildWarmer_AllNotFoundIsIncomplete: a warm in which nothing answered 200 is not done on 0 of 0, and a phase whose reads
// are mostly 404 (the warm's spellings no longer resolving, not a few unpriced pairs) warns with its counts.
func TestBuildWarmer_AllNotFoundIsIncomplete(t *testing.T) {
	script := map[string][]any{}
	for _, p := range testBuildReads {
		script[p] = []any{http.StatusNotFound}
	}
	state, logs, _ := runWarm(t, &fakeAPI{script: script})
	if state != v1.BuildWarmIncomplete {
		t.Fatalf("state %q with every read 404, want incomplete; log:\n%s", state, logs)
	}
	for listing, n := range map[string]string{"assetListing": "5", "marketListing": "4", "currencyListing": "1"} {
		if want := `level=WARN msg="explorer build warm: most reads not found" listing=` + listing + ` not_found=` + n + ` paths=` + n + ` status="404=` + n + `"`; !strings.Contains(logs, want) {
			t.Errorf("%s: %q not logged:\n%s", listing, want, logs)
		}
	}
}

// TestBuildWarmer_ProductionNotFoundShareIsDone: 85 of 500 reads 404, as the market reads did at the v0.154.0 deploy, is done
// and warns nothing.
func TestBuildWarmer_ProductionNotFoundShareIsDone(t *testing.T) {
	script := map[string][]any{explorerBuildWarmSet["assetListing"]: {testAssetListing(250)}}
	for i := range 85 {
		script[fmt.Sprintf("/v1/assets/A%d", i)] = []any{http.StatusNotFound}
	}
	state, logs, _ := runWarm(t, &fakeAPI{script: script})
	if state != v1.BuildWarmDone || strings.Contains(logs, "level=WARN") {
		t.Fatalf("state %q, want done with no warning; log:\n%s", state, logs)
	}
}

// TestBuildWarmer_AFewClientErrorsAreDone: five 400s among about 500 reads (1 %) leave the warm done.
func TestBuildWarmer_AFewClientErrorsAreDone(t *testing.T) {
	var rows strings.Builder
	rows.WriteString(`{"data":[`)
	for i := range 250 {
		if i > 0 {
			rows.WriteByte(',')
		}
		fmt.Fprintf(&rows, `{"asset_id":"A%d"}`, i)
	}
	rows.WriteString(`]}`)
	script := map[string][]any{explorerBuildWarmSet["assetListing"]: {rows.String()}}
	for i := range 5 {
		script[fmt.Sprintf("/v1/assets/A%d", i)] = []any{http.StatusBadRequest}
	}
	state, logs, _ := runWarm(t, &fakeAPI{script: script})
	if state != v1.BuildWarmDone || !strings.Contains(logs, "paths=755 ok=750 client_errors=5") {
		t.Fatalf("state %q, want done with 5 client errors among 755; log:\n%s", state, logs)
	}
	if strings.Contains(logs, "past their share") {
		t.Errorf("warned for 1 %% client errors:\n%s", logs)
	}
}

// TestBuildWarmer_StuckFillReadsDoNotPinTheFillLanes: two /v1/pools reads that never answer (a scan outlasting its fill) are
// handed back to the next pass after one fill's worth of re-asks, so the other fill-backed reads still get the lanes and the
// verdict counts only the two.
func TestBuildWarmer_StuckFillReadsDoNotPinTheFillLanes(t *testing.T) {
	f := &fakeAPI{script: map[string][]any{
		testBuildReads[2]: {http.StatusServiceUnavailable},
		testBuildReads[3]: {http.StatusServiceUnavailable},
		// The markets listing answers after a retry, so its reads queue behind the stuck ones.
		explorerBuildWarmSet["marketListing"]: {http.StatusServiceUnavailable, http.StatusOK},
	}}
	state, logs, _ := runWarm(t, f)
	if state != v1.BuildWarmIncomplete || !strings.Contains(logs, "paths=10 ok=8") {
		t.Fatalf("state %q, want incomplete with paths=10 ok=8; log:\n%s", state, logs)
	}
	// Handed back: later passes retry them, rather than one pass re-asking them for the whole budget.
	if !strings.Contains(logs, "listing=assetListing pass=3 paths=2") {
		t.Errorf("the stuck reads were not handed back to later passes:\n%s", logs)
	}
	for _, p := range testBuildReads[4:] {
		if f.asked(p) != 1 {
			t.Errorf("%s asked %d times, want 1 beside the stuck reads", p, f.asked(p))
		}
	}
}

// TestBuildWarmer_ListingNeverAnswersIsIncomplete: a listing still refused at the end of the budget is incomplete, and does not
// hold back the other listing's reads, which are warmed meanwhile.
func TestBuildWarmer_ListingNeverAnswersIsIncomplete(t *testing.T) {
	f := &fakeAPI{script: map[string][]any{explorerBuildWarmSet["marketListing"]: {http.StatusServiceUnavailable}}}
	state, logs, _ := runWarm(t, f)
	if state != v1.BuildWarmIncomplete || !strings.Contains(logs, "market_listing_ok=false") {
		t.Fatalf("state %q, want incomplete with market_listing_ok=false; log:\n%s", state, logs)
	}
	for _, p := range testBuildReads[:4] {
		if f.asked(p) != 1 {
			t.Errorf("asset read %s asked %d times, want 1 while the markets listing is refused", p, f.asked(p))
		}
	}
}

// TestBuildWarmer_HonoursRetryAfter: a lane refused with 429 or 503 holds off for the server's Retry-After before its next ask.
func TestBuildWarmer_HonoursRetryAfter(t *testing.T) {
	read := "/v1/assets/native"
	f := &fakeAPI{script: map[string][]any{read: {http.StatusTooManyRequests, http.StatusOK}}, header: http.Header{"Retry-After": {"7"}}}
	state, logs, sleeps := runWarm(t, f)
	if state != v1.BuildWarmDone {
		t.Fatalf("state %q, want done; log:\n%s", state, logs)
	}
	if !slices.Contains(sleeps, 7*time.Second) {
		t.Errorf("sleeps %v, want a 7 s hold-off from Retry-After", sleeps)
	}
}
