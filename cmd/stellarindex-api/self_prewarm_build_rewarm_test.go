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
	if !strings.Contains(out, `level=DEBUG msg="explorer build rewarm cycle" cycle=1 paths=3 status="200=3"`) {
		t.Errorf("per-cycle debug line not logged:\n%s", out)
	}
	if want := fmt.Sprintf(`level=INFO msg="explorer build rewarm finished" cycles=%d status="200=%d"`, cycles, 3*cycles); !strings.Contains(out, want) {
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
	w.rewarm(context.Background())
	if got := (*sleeps)[warmSleeps:]; len(got) != 1 || got[0] != buildRewarmPeriod {
		t.Errorf("rewarm sleeps %v, want only the first period: each overrunning cycle is followed at once", got)
	}
	if f.maxActive > 1 {
		t.Errorf("a path was asked by %d cycles at once, want no overlap", f.maxActive)
	}
	if out := logs.String(); !strings.Contains(out, `level=WARN msg="explorer build rewarm cycle outlasted the asset-detail TTL; entries may have lapsed" cycle=1 duration=2m20s ttl=2m0s`) {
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
	w.rewarm(context.Background())
	cycles := int(buildRewarmWindow/buildRewarmPeriod) - 1
	if got := f.asked("/v1/assets/NEWASSET"); got != cycles {
		t.Errorf("an asset entering the listing was asked %d times, want once a cycle (%d)", got, cycles)
	}
	if got := f.asked(testBuildReads[1]); got != 1 {
		t.Errorf("an asset leaving the listing was asked %d times, want the warm's 1 only", got)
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
	w.rewarmPeriod = 10 * time.Millisecond
	w.rewarmEnd, w.rewarmRows = time.Now().Add(time.Hour), buildWarmListing{{AssetID: "native"}}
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
	w.rewarmPeriod = time.Millisecond
	w.rewarmEnd, w.rewarmRows = time.Now().Add(200*time.Millisecond), rows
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
