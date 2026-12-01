// Copyright (c) 2026 Stellar Index contributors.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"go.uber.org/goleak"

	v1 "github.com/Stellar-Index/StellarIndex/internal/api/v1"
)

// TestBuildRewarm_PeriodUnderAssetDetailTTL: each cycle must re-store an asset-detail entry before the one it replaces lapses.
func TestBuildRewarm_PeriodUnderAssetDetailTTL(t *testing.T) {
	if buildRewarmPeriod <= 0 || 2*buildRewarmPeriod > v1.AssetDetailCacheTTL {
		t.Fatalf("rewarm period %v, want at most half the %v asset-detail TTL", buildRewarmPeriod, v1.AssetDetailCacheTTL)
	}
}

// TestBuildChartRewarmPeriod_OnTheHourInsideTheRefreshBound: a chart cycle starts as each hourly bucket closes, and rebuilds
// each hourly entry before its 15-minute refresh bound ends it.
func TestBuildChartRewarmPeriod_OnTheHourInsideTheRefreshBound(t *testing.T) {
	if buildChartRewarmPeriod <= 0 || time.Hour%buildChartRewarmPeriod != 0 || buildChartRewarmPeriod >= 15*time.Minute {
		t.Fatalf("chart rewarm period %v, want a divisor of an hour under 15 minutes", buildChartRewarmPeriod)
	}
}

// onlyRewarm keeps the one re-warm a test drives: the fake clock advances on every sleep, so two loops would share it.
func onlyRewarm(t *testing.T, w *buildWarmer, name string) {
	t.Helper()
	for _, rr := range w.rewarms {
		if rr.name == name {
			w.rewarms = []rewarmReads{rr}
			return
		}
	}
	t.Fatalf("no %s re-warm in %+v", name, w.rewarms)
}

// TestBuildRewarm_KeepsShortLivedReadsFreshUntilWindow: after the warm the asset listing and every asset detail are re-asked
// once per period until the window from the warm's END closes (here the warm spends over two periods on a refused markets
// listing); the long-lived pools reads and the markets listing are not re-asked.
func TestBuildRewarm_KeepsShortLivedReadsFreshUntilWindow(t *testing.T) {
	markets := explorerBuildWarmSet["marketListing"]
	refused := http.StatusServiceUnavailable
	f := &fakeAPI{script: map[string][]any{markets: {refused, refused, refused, refused, refused, http.StatusOK}}}
	w, logs, sleeps := fakeClockWarmer(t, f)
	if state := w.run(context.Background()); state != v1.BuildWarmDone {
		t.Fatalf("state %q, want done; log:\n%s", state, logs)
	}
	warmSleeps := len(*sleeps)
	onlyRewarm(t, w, "asset_detail")
	w.rewarm(context.Background())

	cycles := int(buildRewarmWindow/buildRewarmPeriod) - 1 // the last period would end on the window's close
	for _, p := range []string{explorerBuildWarmSet["assetListing"], testBuildReads[0], testBuildReads[1]} {
		if got := f.asked(p); got != 1+cycles {
			t.Errorf("%s asked %d times, want 1 warm + %d rewarm", p, got, cycles)
		}
	}
	if got := f.asked(markets); got != 6 {
		t.Errorf("%s asked %d times, want the warm's 6 only", markets, got)
	}
	for _, p := range testBuildReads[2:] {
		if got := f.asked(p); got != 1 {
			t.Errorf("%s asked %d times, want the warm's 1 only", p, got)
		}
	}
	for i, d := range (*sleeps)[warmSleeps:] {
		if d != buildRewarmPeriod {
			t.Errorf("rewarm sleep %d = %v, want %v", i, d, buildRewarmPeriod)
		}
	}
	out := logs.String()
	if !strings.Contains(out, `level=DEBUG msg="explorer build rewarm cycle" reads=asset_detail cycle=1 paths=3 status="200=3"`) {
		t.Errorf("per-cycle debug line not logged:\n%s", out)
	}
	if want := fmt.Sprintf(`level=INFO msg="explorer build rewarm finished" reads=asset_detail cycles=%d status="200=%d"`, cycles, 3*cycles); !strings.Contains(out, want) {
		t.Errorf("summary %q not logged:\n%s", want, out)
	}
	if strings.Contains(out, "outlasted") {
		t.Errorf("TTL warning logged for instant cycles:\n%s", out)
	}
}

// TestBuildRewarm_SlowCycleWarnsAndFollowsAtOnce: a cycle longer than the period is followed at once rather than after another
// period and never overlaps it, and one longer than the asset-detail TTL warns that entries may have lapsed.
func TestBuildRewarm_SlowCycleWarnsAndFollowsAtOnce(t *testing.T) {
	f := &fakeAPI{}
	w, logs, sleeps := fakeClockWarmer(t, f)
	if state := w.run(context.Background()); state != v1.BuildWarmDone {
		t.Fatalf("state %q, want done; log:\n%s", state, logs)
	}
	warmSleeps := len(*sleeps)
	f.setCost(func(path string) time.Duration {
		if path == testBuildReads[0] || path == testBuildReads[1] {
			return 70 * time.Second // two of them: 140 s a cycle, past the period and the TTL
		}
		return 0
	})
	onlyRewarm(t, w, "asset_detail")
	w.rewarm(context.Background())
	if got := (*sleeps)[warmSleeps:]; len(got) != 1 || got[0] != buildRewarmPeriod {
		t.Errorf("rewarm sleeps %v, want only the first period: each overrunning cycle is followed at once", got)
	}
	if f.maxActive > 1 {
		t.Errorf("a path was asked by %d cycles at once, want no overlap", f.maxActive)
	}
	if out := logs.String(); !strings.Contains(out, `level=WARN msg="explorer build rewarm cycle outlasted its bound; entries may have lapsed" reads=asset_detail cycle=1 duration=2m20s bound=2m0s`) {
		t.Errorf("TTL warning not logged:\n%s", out)
	}
}

// TestBuildRewarm_FollowsTheListing: each cycle warms the listing's current rows, so an asset entering it is covered.
func TestBuildRewarm_FollowsTheListing(t *testing.T) {
	listing := explorerBuildWarmSet["assetListing"]
	f := &fakeAPI{script: map[string][]any{listing: {http.StatusOK, `{"data":[{"asset_id":"native"},{"asset_id":"NEWASSET"}]}`}}}
	w, logs, _ := fakeClockWarmer(t, f)
	if state := w.run(context.Background()); state != v1.BuildWarmDone {
		t.Fatalf("state %q, want done; log:\n%s", state, logs)
	}
	onlyRewarm(t, w, "asset_detail")
	w.rewarm(context.Background())
	cycles := int(buildRewarmWindow/buildRewarmPeriod) - 1
	if got := f.asked("/v1/assets/NEWASSET"); got != cycles {
		t.Errorf("an asset entering the listing was asked %d times, want once a cycle (%d)", got, cycles)
	}
	if got := f.asked(testBuildReads[1]); got != 1 {
		t.Errorf("an asset leaving the listing was asked %d times, want the warm's 1 only", got)
	}
}

// TestBuildRewarm_ChartsOnTheTenMinuteGrid: the pair charts and their listing are re-asked on the wall-clock multiples of the
// chart period, the first after the warm's end, until the window closes; the asset reads are not.
func TestBuildRewarm_ChartsOnTheTenMinuteGrid(t *testing.T) {
	markets := explorerBuildWarmSet["marketListing"]
	refused := http.StatusServiceUnavailable
	// Five refusals hold the warm for 135 s (5+10+20+40+60 s of backoff), off the grid.
	f := &fakeAPI{script: map[string][]any{markets: {refused, refused, refused, refused, refused, http.StatusOK}}}
	w, logs, sleeps := fakeClockWarmer(t, f)
	if state := w.run(context.Background()); state != v1.BuildWarmDone {
		t.Fatalf("state %q, want done; log:\n%s", state, logs)
	}
	warmSleeps := len(*sleeps)
	onlyRewarm(t, w, "pair_chart")
	w.rewarm(context.Background())

	// The window runs to 135 s + 30 min; cycles start at 10, 20 and 30 minutes.
	want := []time.Duration{465 * time.Second, buildChartRewarmPeriod, buildChartRewarmPeriod}
	if got := (*sleeps)[warmSleeps:]; !slices.Equal(got, want) {
		t.Errorf("chart rewarm sleeps %v, want %v: cycles on the 10-minute grid", got, want)
	}
	if got := f.asked(markets); got != 6+3 {
		t.Errorf("%s asked %d times, want the warm's 6 plus 3 rewarm cycles", markets, got)
	}
	for _, p := range testBuildReads[6:8] {
		if got := f.asked(p); got != 1+3 {
			t.Errorf("%s asked %d times, want the warm's 1 plus 3 rewarm cycles", p, got)
		}
	}
	for _, p := range append([]string{explorerBuildWarmSet["assetListing"]}, slices.Concat(testBuildReads[:6], testBuildReads[8:])...) {
		if got := f.asked(p); got != 1 {
			t.Errorf("%s asked %d times, want the warm's 1 only", p, got)
		}
	}
	if !strings.Contains(logs.String(), `level=INFO msg="explorer build rewarm finished" reads=pair_chart cycles=3`) {
		t.Errorf("chart summary not logged:\n%s", logs.String())
	}
}

// TestBuildRewarm_EmbedChartsOnTheirOwnLane: the asset and currency embeds' charts expire on the same grid as the pair charts,
// so they are re-warmed each cycle too, on their own lane because the pair charts fill theirs.
func TestBuildRewarm_EmbedChartsOnTheirOwnLane(t *testing.T) {
	for name, reads := range map[string][]string{"asset_chart": testBuildReads[8:9], "currency_chart": testBuildReads[9:]} {
		f := &fakeAPI{}
		w, logs, _ := fakeClockWarmer(t, f)
		if state := w.run(context.Background()); state != v1.BuildWarmDone {
			t.Fatalf("state %q, want done; log:\n%s", state, logs)
		}
		onlyRewarm(t, w, name)
		if rr := w.rewarms[0]; rr.lanes != w.embedChartLanes || !rr.aligned || rr.bound != buildEmbedChartRewarmBound {
			t.Errorf("%s re-warms off the embed chart lane, the chart grid or the 15-minute bound", name)
		}
		w.rewarm(context.Background())
		for _, p := range reads {
			if got := f.asked(p); got < 1+2 {
				t.Errorf("%s: %s asked %d times, want the warm's 1 plus a rewarm each cycle", name, p, got)
			}
		}
	}
}

// TestBuildRewarm_AfterIncompleteWarm: the build runs after an incomplete warm too, so the asset reads are re-warmed whenever
// the asset listing answered, and not at all when it never did.
func TestBuildRewarm_AfterIncompleteWarm(t *testing.T) {
	f := &fakeAPI{script: map[string][]any{explorerBuildWarmSet["marketListing"]: {http.StatusServiceUnavailable}}}
	w, logs, _ := fakeClockWarmer(t, f)
	if state := w.run(context.Background()); state != v1.BuildWarmIncomplete {
		t.Fatalf("state %q, want incomplete; log:\n%s", state, logs)
	}
	before := f.asked(testBuildReads[1])
	w.rewarm(context.Background())
	if got := f.asked(testBuildReads[1]); got <= before {
		t.Errorf("%s not re-warmed after an incomplete warm whose asset listing answered", testBuildReads[1])
	}

	f = &fakeAPI{script: map[string][]any{explorerBuildWarmSet["assetListing"]: {http.StatusServiceUnavailable}}}
	w, logs, _ = fakeClockWarmer(t, f)
	if state := w.run(context.Background()); state != v1.BuildWarmIncomplete {
		t.Fatalf("state %q, want incomplete; log:\n%s", state, logs)
	}
	before = f.asked(explorerBuildWarmSet["assetListing"])
	w.rewarm(context.Background())
	if got := f.asked(explorerBuildWarmSet["assetListing"]); got != before {
		t.Errorf("rewarm ran with no asset listing: %d more listing asks, want none", got-before)
	}
}

// TestBuildRewarm_StopsOnCancel: cancelling mid-rewarm ends it promptly with no lane goroutine left behind.
func TestBuildRewarm_StopsOnCancel(t *testing.T) {
	ignore := goleak.IgnoreCurrent()
	f := &fakeAPI{asks: map[string]int{}}
	srv := httptest.NewServer(f)
	transport := &http.Transport{}
	client := &http.Client{Transport: transport}
	w := newBuildWarmer(slog.New(slog.DiscardHandler), func(path string) *http.Response {
		resp, err := client.Get(srv.URL + path)
		if err != nil {
			return nil
		}
		return resp
	})
	w.rewarmEnd = time.Now().Add(time.Hour)
	w.rewarms = []rewarmReads{{
		name: "asset_detail", listingKey: "assetListing", template: "assetDetail", lanes: w.lanes,
		period: 10 * time.Millisecond, bound: v1.AssetDetailCacheTTL, rows: buildWarmListing{{AssetID: "native"}},
	}}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { w.rewarm(ctx); close(done) }()
	time.Sleep(100 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("rewarm still running 5 s after cancellation")
	}
	if f.asked(testBuildReads[0]) < 2 {
		t.Errorf("%s asked %d times before cancellation, want repeated cycles", testBuildReads[0], f.asked(testBuildReads[0]))
	}
	srv.Close()
	transport.CloseIdleConnections()
	goleak.VerifyNone(t, ignore)
}

// TestBuildRewarm_SlowChartsDoNotDelayAssetCycles: the chart re-warm reads on its own single lane, so while every chart read
// hangs the asset-detail cycles keep running on theirs.
func TestBuildRewarm_SlowChartsDoNotDelayAssetCycles(t *testing.T) {
	const assetCycles = 5
	var (
		mu                      sync.Mutex
		assetAsks, chartsActive int
		chartsMax               int
	)
	release, assetsDone := make(chan struct{}), make(chan struct{})
	assetRows := make(buildWarmListing, 3)
	for i := range assetRows {
		assetRows[i].AssetID = fmt.Sprintf("A%d", i)
	}
	pairRows := make(buildWarmListing, 2*buildWarmLanes)
	for i := range pairRows {
		pairRows[i].Base, pairRows[i].Quote = fmt.Sprintf("B%d", i), "fiat:USD"
	}
	w := newBuildWarmer(slog.New(slog.DiscardHandler), func(path string) *http.Response {
		if strings.HasPrefix(path, "/v1/chart") {
			mu.Lock()
			chartsActive++
			chartsMax = max(chartsMax, chartsActive)
			mu.Unlock()
			<-release
			mu.Lock()
			chartsActive--
			mu.Unlock()
		} else if strings.HasPrefix(path, "/v1/assets") {
			mu.Lock()
			if assetAsks++; assetAsks == assetCycles*(1+len(assetRows)) {
				close(assetsDone)
			}
			mu.Unlock()
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(""))}
	})
	w.rewarmEnd = time.Now().Add(time.Minute)
	w.rewarms = []rewarmReads{
		{
			name: "asset_detail", listingKey: "assetListing", template: "assetDetail", lanes: w.lanes,
			period: time.Millisecond, bound: v1.AssetDetailCacheTTL, rows: assetRows,
		},
		{
			name: "pair_chart", listingKey: "marketListing", template: "pairChart", lanes: w.chartLanes,
			period: time.Millisecond, bound: buildChartRewarmPeriod, rows: pairRows,
		},
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); w.rewarm(ctx) }()
	select {
	case <-assetsDone:
	case <-time.After(10 * time.Second):
		t.Error("asset cycles stalled behind hanging chart reads")
	}
	cancel()
	close(release)
	<-done
	mu.Lock()
	defer mu.Unlock()
	if chartsMax != 1 {
		t.Errorf("%d chart reads in flight at once, want the one chart lane", chartsMax)
	}
}

// TestBuildRewarm_StaysWithinLanes: a cycle over many asset details never has more than [buildWarmLanes] reads in flight.
func TestBuildRewarm_StaysWithinLanes(t *testing.T) {
	var (
		mu                sync.Mutex
		inFlight, maxSeen int
		asks              int
	)
	w := newBuildWarmer(slog.New(slog.DiscardHandler), func(string) *http.Response {
		mu.Lock()
		inFlight++
		asks++
		maxSeen = max(maxSeen, inFlight)
		mu.Unlock()
		time.Sleep(2 * time.Millisecond)
		mu.Lock()
		inFlight--
		mu.Unlock()
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(""))}
	})
	// The listing answers with no decodable rows, so every cycle keeps these 40.
	rows := make(buildWarmListing, 40)
	for i := range rows {
		rows[i].AssetID = fmt.Sprintf("A%d", i)
	}
	w.rewarmEnd = time.Now().Add(200 * time.Millisecond)
	w.rewarms = []rewarmReads{{
		name: "asset_detail", listingKey: "assetListing", template: "assetDetail", lanes: w.lanes,
		period: time.Millisecond, bound: v1.AssetDetailCacheTTL, rows: rows,
	}}
	w.rewarm(context.Background())
	mu.Lock()
	defer mu.Unlock()
	if maxSeen > buildWarmLanes || maxSeen < 2 {
		t.Errorf("up to %d reads in flight, want 2..%d", maxSeen, buildWarmLanes)
	}
	if asks < 2*(1+len(rows)) {
		t.Errorf("%d asks, want at least two cycles of the listing and %d details", asks, len(rows))
	}
}
