// Copyright (c) 2026 Stellar Index contributors.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"go.uber.org/goleak"

	v1 "github.com/Stellar-Index/StellarIndex/internal/api/v1"
)

// TestRunBuildWarm_PanicReportsIncomplete: a warm that panics reports incomplete instead of leaving readyz on running, which would
// hold the deploy's wait to its 40-minute cap.
func TestRunBuildWarm_PanicReportsIncomplete(t *testing.T) {
	var got []string
	runBuildWarm(context.Background(), slog.Default(), func(context.Context) string { panic("boom") },
		func(s string) { got = append(got, s) })
	if len(got) != 1 || got[0] != v1.BuildWarmIncomplete {
		t.Fatalf("reported %v, want [incomplete]", got)
	}
}

// TestBuildWarmer_CancelMidWarmLeavesNoGoroutine: cancelling the context while reads are being refused and retried ends the warm
// promptly, not done, with no lane or listing goroutine left behind.
func TestBuildWarmer_CancelMidWarmLeavesNoGoroutine(t *testing.T) {
	ignore := goleak.IgnoreCurrent()
	f := &fakeAPI{script: map[string][]any{
		"/v1/assets/native": {http.StatusServiceUnavailable},
		"/v1/pools?asset=native&limit=100&order_by=volume_24h_usd_desc": {http.StatusServiceUnavailable},
	}, header: http.Header{"Retry-After": {"1"}}, asks: map[string]int{}}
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
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan string, 1)
	go func() { done <- w.run(ctx) }()
	time.Sleep(300 * time.Millisecond)
	cancel()
	select {
	case state := <-done:
		if state == v1.BuildWarmDone {
			t.Errorf("state %q after cancellation, want not done", state)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("warm still running 5 s after cancellation")
	}
	srv.Close()
	transport.CloseIdleConnections()
	goleak.VerifyNone(t, ignore)
}

func TestRunBuildWarm_ReportsVerdictUnlessStopping(t *testing.T) {
	var got []string
	report := func(s string) { got = append(got, s) }
	runBuildWarm(context.Background(), slog.Default(), func(context.Context) string { return v1.BuildWarmDone }, report)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	runBuildWarm(ctx, slog.Default(), func(context.Context) string { return v1.BuildWarmIncomplete }, report)
	if len(got) != 1 || got[0] != v1.BuildWarmDone {
		t.Fatalf("reported %v, want [done] only", got)
	}
}
