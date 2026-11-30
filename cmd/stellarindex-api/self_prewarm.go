// Copyright (c) 2026 Stellar Index contributors.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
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
// handler touches with byte-identical arguments; after the first pass it warms the explorer build's reads once, then calls
// buildWarmDone.
func selfPrewarmAssetEndpoints(ctx context.Context, logger *slog.Logger, listenAddr string, verifiedAssetIDs []string, buildWarmDone func()) {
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
		// latency histogram and SLO.
		req.Header.Set("User-Agent", "stellarindex-prewarm/1")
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
	start := time.Now()
	sent, notOK := warmExplorerBuildSet(ctx, logger, get)
	if ctx.Err() != nil {
		return
	}
	logger.Info("explorer build warm done", "paths", sent, "not_ok", notOK, "duration", time.Since(start).Round(time.Second).String())
	buildWarmDone()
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

// explorerBuildWarmSet is web/explorer/src/lib/build-warm-set.json, the reads the explorer's static build makes per listed asset
// and per listed market minutes after each deploy restart (TestExplorerBuildWarmSet_MatchesExplorer compares the two). Unwarmed,
// each /v1/pools read was a cold trades scan of up to 8 s and the burst tripped the latency SLO. A template's {asset} slot takes
// every assetListing row, {base}/{quote} every marketListing row.
var explorerBuildWarmSet = map[string]string{
	"assetListing":  "/v1/assets?limit=500&include=sparkline24h,sparkline7d",
	"assetDetail":   "/v1/assets/{asset}",
	"assetPools":    "/v1/pools?asset={asset}&limit=100&order_by=volume_24h_usd_desc",
	"marketListing": "/v1/markets?limit=500&order_by=volume_24h_usd_desc",
	"pairPools":     "/v1/pools?base={base}&quote={quote}&limit=50",
}

// explorerBuildWarmConcurrency bounds the one-shot warm below the markets cache's shared fill slots, so a cold /v1/pools read
// from a real client still finds one free.
const explorerBuildWarmConcurrency = 4

// buildWarmListing is the rows of a listing the build enumerates: asset_id for /v1/assets, base/quote for /v1/markets.
type buildWarmListing []struct {
	AssetID string `json:"asset_id"`
	Base    string `json:"base"`
	Quote   string `json:"quote"`
}

// warmExplorerBuildSet asks every [explorerBuildWarmSet] read once for every row of the listings the build enumerates, and returns
// how many reads it sent and how many did not answer 200. Once is enough for /v1/pools: its cache serves a filled page (flagged
// stale past its bound) while one refresh runs, so the build never waits on a scan.
func warmExplorerBuildSet(ctx context.Context, logger *slog.Logger, get func(string) *http.Response) (sent, notOK int) {
	assets := fetchBuildWarmListing(get, explorerBuildWarmSet["assetListing"])
	markets := fetchBuildWarmListing(get, explorerBuildWarmSet["marketListing"])
	paths := buildWarmPaths(explorerBuildWarmSet, assets, markets)
	var failed atomic.Int64
	sem := make(chan struct{}, explorerBuildWarmConcurrency)
	var wg sync.WaitGroup
	for _, path := range paths {
		if ctx.Err() != nil {
			break
		}
		sem <- struct{}{}
		wg.Add(1)
		sent++
		go func(path string) {
			defer func() { <-sem; wg.Done() }()
			defer recoverBackgroundWorker(logger, "self-prewarm-build-set")
			resp := get(path)
			if resp == nil {
				failed.Add(1)
				return
			}
			if resp.StatusCode != http.StatusOK {
				failed.Add(1)
			}
			_ = resp.Body.Close()
		}(path)
	}
	wg.Wait()
	return sent, int(failed.Load())
}

// buildWarmPaths expands every per-row template of set over the listings' rows; listing templates are skipped and a template
// whose slots no listing fills expands to nothing.
func buildWarmPaths(set map[string]string, assets, markets buildWarmListing) []string {
	var paths []string
	for _, key := range slices.Sorted(maps.Keys(set)) {
		tmpl := set[key]
		switch {
		case strings.HasSuffix(key, "Listing"):
		case strings.Contains(tmpl, "{asset}"):
			for _, row := range assets {
				if row.AssetID != "" {
					paths = append(paths, strings.ReplaceAll(tmpl, "{asset}", escapeSlot(tmpl, row.AssetID)))
				}
			}
		case strings.Contains(tmpl, "{base}"):
			for _, row := range markets {
				if row.Base != "" && row.Quote != "" {
					r := strings.NewReplacer("{base}", url.QueryEscape(row.Base), "{quote}", url.QueryEscape(row.Quote))
					paths = append(paths, r.Replace(tmpl))
				}
			}
		}
	}
	return paths
}

// escapeSlot escapes v for the {asset} slot of tmpl: a path segment before the query, a query value after it.
func escapeSlot(tmpl, v string) string {
	if q := strings.IndexByte(tmpl, '?'); q >= 0 && q < strings.Index(tmpl, "{asset}") {
		return url.QueryEscape(v)
	}
	return url.PathEscape(v)
}

// fetchBuildWarmListing reads one listing's rows; a failed read yields none, so the warm skips that listing's reads.
func fetchBuildWarmListing(get func(string) *http.Response, path string) buildWarmListing {
	resp := get(path)
	if resp == nil {
		return nil
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil
	}
	var body struct {
		Data buildWarmListing `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return nil
	}
	return body.Data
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
