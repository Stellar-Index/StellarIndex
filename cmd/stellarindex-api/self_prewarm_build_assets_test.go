// Copyright (c) 2026 Stellar Index contributors.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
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
	// Every per-row read must expand, or the warm would skip a read the build makes.
	rows := buildWarmListing{{AssetID: "native", Base: "native", Quote: "fiat:USD"}}
	for key, tmpl := range explorerBuildWarmSet {
		if strings.HasSuffix(key, "Listing") {
			continue
		}
		if got := buildWarmPaths(map[string]string{key: tmpl}, rows, rows); len(got) != 1 || strings.Contains(got[0], "{") {
			t.Errorf("%s (%s) expands to %v; the warm cannot fill its slots", key, tmpl, got)
		}
	}
}

const testUSDC = "USDC-GA5ZSEJYB37JRC5AVCIA5MOP4RHTM335X2KGX3IHOJAPP5RE34K4KZVN"

const (
	testAssetRows  = `{"data":[{"asset_id":"native"},{"asset_id":"` + testUSDC + `"},{"asset_id":""}]}`
	testMarketRows = `{"data":[{"base":"native","quote":"` + testUSDC + `"},{"base":"crypto:BTC","quote":"fiat:USD"},{"base":"","quote":"x"}]}`
)

var testBuildReads = []string{
	"/v1/assets/native",
	"/v1/assets/" + testUSDC,
	"/v1/pools?asset=native&limit=100&order_by=volume_24h_usd_desc",
	"/v1/pools?asset=" + testUSDC + "&limit=100&order_by=volume_24h_usd_desc",
	"/v1/pools?base=native&quote=" + testUSDC + "&limit=50",
	"/v1/pools?base=crypto%3ABTC&quote=fiat%3AUSD&limit=50",
}

// fakeAPI answers each path from a script: the i-th ask of a path gets script[path][i] (the last entry repeats), where an entry is
// a status (body: the listing rows for a listing path) or a literal body served 200. Unscripted paths answer 200.
type fakeAPI struct {
	mu     sync.Mutex
	script map[string][]any
	asks   map[string]int
	header http.Header
}

func (f *fakeAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := r.URL.RequestURI()
	f.mu.Lock()
	n := f.asks[path]
	f.asks[path]++
	entries := f.script[path]
	f.mu.Unlock()
	var entry any = http.StatusOK
	if len(entries) > 0 {
		entry = entries[min(n, len(entries)-1)]
	}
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
			}
		}
	}
}

func (f *fakeAPI) asked(path string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.asks[path]
}

// runWarm runs a buildWarmer against f on a fake clock that advances by each sleep, returning the verdict, the log and the sleeps.
func runWarm(t *testing.T, f *fakeAPI) (string, string, []time.Duration) {
	t.Helper()
	if f.asks == nil {
		f.asks = map[string]int{}
	}
	srv := httptest.NewServer(f)
	defer srv.Close()
	var (
		logs   bytes.Buffer
		mu     sync.Mutex
		clock  = time.Unix(0, 0)
		sleeps []time.Duration
	)
	w := newBuildWarmer(slog.New(slog.NewTextHandler(&syncWriter{w: &logs}, nil)), func(path string) *http.Response {
		resp, err := http.Get(srv.URL + path)
		if err != nil {
			t.Errorf("GET %s: %v", path, err)
			return nil
		}
		return resp
	})
	w.now = func() time.Time { mu.Lock(); defer mu.Unlock(); return clock }
	w.sleep = func(_ context.Context, d time.Duration) bool {
		mu.Lock()
		defer mu.Unlock()
		clock = clock.Add(d)
		sleeps = append(sleeps, d)
		return true
	}
	state := w.run(context.Background())
	return state, logs.String(), sleeps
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
	if got := len(f.asks); got != len(testBuildReads)+2 {
		t.Errorf("asked %d distinct paths, want %d reads + 2 listings: %v", got, len(testBuildReads), f.asks)
	}
}

// TestBuildWarmer_RetriesAListingUntilItHasRows: a listing refused (503) or empty at start is asked again until it has rows, so
// its per-row reads are warmed rather than skipped.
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

// TestBuildWarmer_RetriesAReadUntil200: a read refused at start is asked again in a later pass until it answers 200, and each
// pass logs its status counts.
func TestBuildWarmer_RetriesAReadUntil200(t *testing.T) {
	read := "/v1/pools?asset=native&limit=100&order_by=volume_24h_usd_desc"
	f := &fakeAPI{script: map[string][]any{read: {http.StatusServiceUnavailable, http.StatusServiceUnavailable, http.StatusOK}}}
	state, logs, _ := runWarm(t, f)
	if state != v1.BuildWarmDone || f.asked(read) != 3 {
		t.Fatalf("state %q after %d asks of %s, want done after 3; log:\n%s", state, f.asked(read), read, logs)
	}
	if !strings.Contains(logs, `pass=1 paths=6 status="200=5 503=1"`) || !strings.Contains(logs, `pass=3 paths=1 status="200=1"`) {
		t.Errorf("pass status breakdown not logged:\n%s", logs)
	}
}

// TestBuildWarmer_PersistentFailureIsIncomplete: a read that never answers 200 is retried until the budget ends and the verdict is
// incomplete (5 of 6 is under 98%), with the final breakdown naming it.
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
	if !strings.Contains(logs, `msg="explorer build warm finished" state=incomplete paths=6 ok=5`) ||
		!strings.Contains(logs, `status="-1=1 200=5"`) {
		t.Errorf("final breakdown not logged:\n%s", logs)
	}
}

// TestBuildWarmer_ListingNeverFillsIsIncomplete: a listing still empty at the end of the budget is incomplete, whatever the other
// reads answered.
func TestBuildWarmer_ListingNeverFillsIsIncomplete(t *testing.T) {
	f := &fakeAPI{script: map[string][]any{explorerBuildWarmSet["marketListing"]: {`{"data":[]}`}}}
	if state, logs, _ := runWarm(t, f); state != v1.BuildWarmIncomplete || !strings.Contains(logs, "market_listing_ok=false") {
		t.Fatalf("state %q, want incomplete with market_listing_ok=false; log:\n%s", state, logs)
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
