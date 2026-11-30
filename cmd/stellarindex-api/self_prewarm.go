// Copyright (c) 2026 Stellar Index contributors.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	v1 "github.com/Stellar-Index/StellarIndex/internal/api/v1"
	"github.com/Stellar-Index/StellarIndex/internal/api/v1/middleware"
)

// selfPrewarmAdmitted reports whether authMode lets the credential-less self-prewarm through Auth; under apikey and sep10 it would 401
// and burn the loopback failed-auth budget. Unknown modes are refused.
func selfPrewarmAdmitted(authMode string) bool {
	switch authMode {
	case "", "none", "apikey_optional":
		return true
	}
	return false
}

// selfPrewarmAssetEndpoints GETs every [selfPrewarmPaths] path every 60 s against our own listener, warming every cache the real
// handler touches with byte-identical arguments. After the first pass it starts the one-shot warm of the explorer build's reads
// alongside the loop, hands its verdict ([v1.BuildWarmDone] or [v1.BuildWarmIncomplete]) to buildWarmDone and, when done, keeps
// its short-lived reads fresh through the build that follows ([buildWarmer.rewarm]).
func selfPrewarmAssetEndpoints(ctx context.Context, logger *slog.Logger, listenAddr string, verifiedAssetIDs []string, buildWarmDone func(string)) {
	// Guarded here because it runs on a detached goroutine and exercises more code than any other
	// warmer.
	defer recoverBackgroundWorker(logger, "self-prewarm")
	select {
	case <-time.After(3 * time.Second):
	case <-ctx.Done():
		return
	}

	baseURL := fmt.Sprintf("http://%s", listenAddr)
	client := &http.Client{Timeout: 30 * time.Second}
	paths := selfPrewarmPaths(verifiedAssetIDs)

	get := func(path string) *http.Response {
		start := time.Now()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+path, nil)
		if err != nil {
			logger.Debug("self-prewarm request build failed", "path", path, "err", err)
			return nil
		}
		// Marked synthetic so obs.HTTPMetrics keeps these cold requests out of the customer
		// latency histogram and SLO. The token keeps them off the loopback IP's anonymous budget (middleware.SkipRateLimit).
		req.Header.Set("User-Agent", "stellarindex-prewarm/1")
		req.Header.Set(middleware.HeaderPrewarmToken, middleware.PrewarmToken())
		resp, err := client.Do(req)
		elapsed := time.Since(start)
		if err != nil {
			if ctx.Err() == nil {
				logger.Debug("self-prewarm GET failed", "path", path, "err", err, "elapsed", elapsed.String())
			}
			return nil
		}
		logger.Debug("self-prewarm", "path", path, "status", resp.StatusCode, "elapsed", elapsed.String())
		return resp
	}
	warm := func(path string) {
		if resp := get(path); resp != nil {
			_ = resp.Body.Close()
		}
	}
	runPass := func() {
		for _, path := range paths {
			if ctx.Err() != nil {
				return
			}
			warm(path)
		}
	}

	// 60 s matches lightCadence so the readers' 1-2 minute TTLs do not lapse between cycles.
	runPass()
	go func() {
		defer recoverBackgroundWorker(logger, "self-prewarm-build")
		warmer := newBuildWarmer(logger, get)
		runBuildWarm(ctx, logger, warmer.run, buildWarmDone)
		warmer.rewarm(ctx)
	}()
	ticker := time.NewTicker(60 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			runPass()
		}
	}
}

// runBuildWarm reports run's verdict, or [v1.BuildWarmIncomplete] when run panics, so readyz never stays on running and holds the
// deploy's wait to its cap. Nothing is reported once ctx ended: the process is stopping.
func runBuildWarm(ctx context.Context, logger *slog.Logger, run func(context.Context) string, report func(string)) {
	state := v1.BuildWarmIncomplete
	defer func() {
		if ctx.Err() == nil {
			report(state)
		}
	}()
	defer recoverBackgroundWorker(logger, "self-prewarm-build-set")
	state = run(ctx)
}

// explorerAssetListingPaths are the /v1/assets listing reads explorer pages fire on first load (home, /assets, /rwa), copied from
// their hooks' default params. The listing's response cache lapses after 2 minutes idle, and a cold build with sparklines takes
// seconds, so the first visitor after a quiet spell would pay it.
var explorerAssetListingPaths = []string{
	"/v1/assets?asset_class=all&limit=100&include=sparkline7d&include_thin=true",
	"/v1/assets?limit=10&order_by=volume_24h_usd_desc&include_thin=true",
	"/v1/assets?limit=50",
	"/v1/assets?asset_class=stablecoin&limit=100",
}

// lendingProtocolsPath has too little traffic to keep its own cache warm; the prewarm rebuilds it every pass.
const lendingProtocolsPath = "/v1/lending/protocols"

// selfPrewarmPaths is one pass of the self-prewarm: the lending protocols totals, /v1/assets/<id> for native (the explorer's landing)
// and each verified currency, the explorer's listing reads, and one price batch over the same assets (batch rows read Postgres
// uncached; cold after a restart).
func selfPrewarmPaths(verifiedAssetIDs []string) []string {
	// The explorer opts into include_thin, which is its own cache entry. The entry-changes first page is
	// one cache entry at any limit, and a liquid asset's walk outlasts a cold page view.
	queries := []string{"", "?include_thin=true", "/entry-changes"}
	targets := append([]string{"native"}, verifiedAssetIDs...)
	paths := make([]string, 0, 1+len(targets)*len(queries)+len(explorerAssetListingPaths))
	// First, so its rebuild runs at a fixed offset from the tick: the route's 1-minute TTL leaves 30 s of grace, less than the
	// jitter of a slot later in the pass.
	paths = append(paths, lendingProtocolsPath)
	for _, id := range targets {
		for _, query := range queries {
			paths = append(paths, "/v1/assets/"+id+query)
		}
	}
	paths = append(paths, explorerAssetListingPaths...)
	return append(paths, "/v1/price/batch?asset_ids="+strings.Join(targets, ","))
}
