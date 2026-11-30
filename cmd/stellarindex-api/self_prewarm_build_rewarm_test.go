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

// TestBuildRewarm_KeepsShortLivedReadsFreshUntilWindow: after a done warm the asset listing and every asset detail are re-asked
// once per period until the window from the warm's start closes; the long-lived pools reads and the markets listing are not.
func TestBuildRewarm_KeepsShortLivedReadsFreshUntilWindow(t *testing.T) {
	f := &fakeAPI{}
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
	for _, p := range append([]string{explorerBuildWarmSet["marketListing"]}, testBuildReads[2:]...) {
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
	if want := fmt.Sprintf(`level=INFO msg="explorer build rewarm finished" cycles=%d paths=3 status="200=%d"`, cycles, 3*cycles); !strings.Contains(out, want) {
		t.Errorf("summary %q not logged:\n%s", want, out)
	}
}

// TestBuildRewarm_NotAfterIncompleteWarm: an incomplete warm means the API is struggling; the rewarm adds no load then.
func TestBuildRewarm_NotAfterIncompleteWarm(t *testing.T) {
	f := &fakeAPI{script: map[string][]any{"/v1/assets/native": {http.StatusServiceUnavailable}}}
	w, logs, _ := fakeClockWarmer(t, f)
	if state := w.run(context.Background()); state != v1.BuildWarmIncomplete {
		t.Fatalf("state %q, want incomplete; log:\n%s", state, logs)
	}
	before := f.asked(testBuildReads[1])
	w.rewarm(context.Background())
	if got := f.asked(testBuildReads[1]); got != before {
		t.Errorf("%s asked %d more times after an incomplete warm, want none", testBuildReads[1], got-before)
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
	w.rewarmPeriod, w.rewarmWindow = 10*time.Millisecond, time.Hour
	w.started, w.rewarmPaths = time.Now(), testBuildReads[:2]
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
	paths := make([]string, 40)
	for i := range paths {
		paths[i] = fmt.Sprintf("/v1/assets/A%d", i)
	}
	w.rewarmPeriod, w.rewarmWindow = time.Millisecond, 200*time.Millisecond
	w.started, w.rewarmPaths = time.Now(), paths
	w.rewarm(context.Background())
	mu.Lock()
	defer mu.Unlock()
	if maxSeen > buildWarmLanes || maxSeen < 2 {
		t.Errorf("up to %d reads in flight, want 2..%d", maxSeen, buildWarmLanes)
	}
	if asks < 2*len(paths) {
		t.Errorf("%d asks, want at least two cycles of %d", asks, len(paths))
	}
}
