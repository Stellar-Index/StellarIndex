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
	"strconv"
	"strings"
	"sync"
	"time"

	v1 "github.com/Stellar-Index/StellarIndex/internal/api/v1"
)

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

const (
	// explorerBuildWarmConcurrency bounds the warm below the markets cache's six shared fill slots, so a cold /v1/pools read from a
	// real client still finds one free.
	explorerBuildWarmConcurrency = 4
	// buildWarmBudget bounds the whole warm, retries included; past it the verdict is incomplete and the deploy proceeds.
	buildWarmBudget = 15 * time.Minute
	// buildWarmBackoffMin/Max space the retry passes. A /v1/pools fill outlives its request by up to 30 s, so a retry soon after a
	// 503 mostly finds it filled.
	buildWarmBackoffMin = 5 * time.Second
	buildWarmBackoffMax = 60 * time.Second
	// buildWarmRetryAfterCap bounds a server-sent Retry-After.
	buildWarmRetryAfterCap = 60 * time.Second
	// buildWarmDonePercent is the share of reads that must answer 200 for the verdict to be done.
	buildWarmDonePercent = 98
)

// buildWarmListing is the rows of a listing the build enumerates: asset_id for /v1/assets, base/quote for /v1/markets.
type buildWarmListing []struct {
	AssetID string `json:"asset_id"`
	Base    string `json:"base"`
	Quote   string `json:"quote"`
}

// buildWarmer warms every [explorerBuildWarmSet] read for every row of the listings the build enumerates, retrying a listing
// until it has rows and a read until it answers 200, within [buildWarmBudget].
type buildWarmer struct {
	logger *slog.Logger
	get    func(string) *http.Response
	budget time.Duration
	now    func() time.Time
	// sleep waits d, reporting false when ctx ended first.
	sleep func(ctx context.Context, d time.Duration) bool
}

func newBuildWarmer(logger *slog.Logger, get func(string) *http.Response) *buildWarmer {
	return &buildWarmer{logger: logger, get: get, budget: buildWarmBudget, now: time.Now, sleep: sleepCtx}
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// run warms the set and returns [v1.BuildWarmDone] when both listings returned rows and at least [buildWarmDonePercent] of the
// reads answered 200, else [v1.BuildWarmIncomplete]. It logs each pass's and the final per-status counts.
func (w *buildWarmer) run(ctx context.Context) string {
	start := w.now()
	deadline := start.Add(w.budget)
	assets, assetsOK := w.listing(ctx, explorerBuildWarmSet["assetListing"], deadline)
	markets, marketsOK := w.listing(ctx, explorerBuildWarmSet["marketListing"], deadline)
	pending := buildWarmPaths(explorerBuildWarmSet, assets, markets)
	total := len(pending)
	final := map[int]int{}
	backoff := buildWarmBackoffMin
	pass := 0
	for len(pending) > 0 && ctx.Err() == nil && w.now().Before(deadline) {
		pass++
		codes := w.pass(ctx, pending, deadline)
		passCounts, retry := map[int]int{}, pending[:0:0]
		for i, code := range codes {
			passCounts[code]++
			if code == http.StatusOK {
				final[code]++
			} else {
				retry = append(retry, pending[i])
			}
		}
		w.logger.Info("explorer build warm pass", "pass", pass, "paths", len(pending), "status", statusBreakdown(passCounts))
		pending = retry
		if len(pending) == 0 || !w.sleepUntil(ctx, backoff, deadline) {
			break
		}
		backoff = min(2*backoff, buildWarmBackoffMax)
	}
	if len(pending) > 0 {
		final[-1] = len(pending) // never answered 200 within the budget
	}
	state := v1.BuildWarmIncomplete
	if assetsOK && marketsOK && total > 0 && final[http.StatusOK]*100 >= buildWarmDonePercent*total {
		state = v1.BuildWarmDone
	}
	w.logger.Info("explorer build warm finished", "state", state, "paths", total, "ok", final[http.StatusOK],
		"asset_listing_ok", assetsOK, "market_listing_ok", marketsOK, "passes", pass,
		"status", statusBreakdown(final), "duration", w.now().Sub(start).Round(time.Second).String())
	return state
}

// pass asks each path once over [explorerBuildWarmConcurrency] lanes and returns each path's status (0: no response, or not sent
// before the deadline). A lane refused with 429 or 503 waits the server's Retry-After before its next ask, so the warm backs off
// to the capacity the API reports instead of turning every following ask into a refusal.
func (w *buildWarmer) pass(ctx context.Context, paths []string, deadline time.Time) []int {
	codes := make([]int, len(paths))
	var (
		mu   sync.Mutex
		next int
		wg   sync.WaitGroup
	)
	take := func() int {
		mu.Lock()
		defer mu.Unlock()
		if next >= len(paths) || ctx.Err() != nil || !w.now().Before(deadline) {
			return -1
		}
		next++
		return next - 1
	}
	for range min(explorerBuildWarmConcurrency, len(paths)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer recoverBackgroundWorker(w.logger, "self-prewarm-build-lane")
			for i := take(); i >= 0; i = take() {
				code, wait := w.ask(paths[i])
				codes[i] = code
				if wait > 0 && !w.sleep(ctx, wait) {
					return
				}
			}
		}()
	}
	wg.Wait()
	return codes
}

// ask GETs path and returns its status (0 with no response) and how long to hold off before the next ask.
func (w *buildWarmer) ask(path string) (int, time.Duration) {
	resp := w.get(path)
	if resp == nil {
		return 0, buildWarmBackoffMin
	}
	_ = resp.Body.Close()
	return resp.StatusCode, refusalWait(resp)
}

// listing reads one listing until it answers 200 with rows or the deadline passes; ok reports rows were read.
func (w *buildWarmer) listing(ctx context.Context, path string, deadline time.Time) (buildWarmListing, bool) {
	backoff := buildWarmBackoffMin
	for attempt := 1; ; attempt++ {
		rows, code, wait := w.readListing(path)
		if len(rows) > 0 {
			return rows, true
		}
		w.logger.Info("explorer build warm listing not ready", "path", path, "attempt", attempt, "status", code, "rows", len(rows))
		if !w.sleepUntil(ctx, max(wait, backoff), deadline) {
			return nil, false
		}
		backoff = min(2*backoff, buildWarmBackoffMax)
	}
}

func (w *buildWarmer) readListing(path string) (buildWarmListing, int, time.Duration) {
	resp := w.get(path)
	if resp == nil {
		return nil, 0, 0
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, resp.StatusCode, refusalWait(resp)
	}
	var body struct {
		Data buildWarmListing `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return nil, resp.StatusCode, 0
	}
	return body.Data, resp.StatusCode, 0
}

// sleepUntil waits d unless that would pass deadline; false when it did not wait the full d.
func (w *buildWarmer) sleepUntil(ctx context.Context, d time.Duration, deadline time.Time) bool {
	if !w.now().Add(d).Before(deadline) {
		return false
	}
	return w.sleep(ctx, d)
}

// refusalWait is the hold-off a 429 or 503 asks for: its Retry-After seconds, capped, else [buildWarmBackoffMin]; zero otherwise.
func refusalWait(resp *http.Response) time.Duration {
	if resp.StatusCode != http.StatusTooManyRequests && resp.StatusCode != http.StatusServiceUnavailable {
		return 0
	}
	if secs, err := strconv.Atoi(strings.TrimSpace(resp.Header.Get("Retry-After"))); err == nil && secs >= 0 {
		return min(time.Duration(secs)*time.Second, buildWarmRetryAfterCap)
	}
	return buildWarmBackoffMin
}

// statusBreakdown renders per-status counts as "200=480 503=20"; 0 is no response, -1 never answered 200 within the budget.
func statusBreakdown(counts map[int]int) string {
	parts := make([]string, 0, len(counts))
	for _, code := range slices.Sorted(maps.Keys(counts)) {
		if counts[code] > 0 {
			parts = append(parts, fmt.Sprintf("%d=%d", code, counts[code]))
		}
	}
	return strings.Join(parts, " ")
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
