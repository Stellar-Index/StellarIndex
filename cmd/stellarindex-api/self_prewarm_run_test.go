// Copyright (c) 2026 Stellar Index contributors.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"log/slog"
	"testing"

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
