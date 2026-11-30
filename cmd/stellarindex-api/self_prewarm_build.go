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
	"pairChart":     "/v1/chart?asset={base}&quote={quote}&timeframe=24h&granularity=1h",
}

const (
	// buildWarmLanes caps the warm's reads in flight.
	buildWarmLanes = 4
	// buildWarmFillLanes caps its /v1/pools and /v1/markets reads in flight. Each can start a markets-cache fill that keeps one of the
	// six shared fill slots for up to 30 s after its request answers 503 at 8 s. A lane refused 503 re-asks the SAME path, joining
	// that fill, before it takes another, so the warm never holds more than this many slots and leaves four to real clients.
	buildWarmFillLanes = 2
	// buildWarmFillHold bounds those re-asks: one 30 s fill budget plus margin. Past it the path's fill has ended, so a path still
	// refused (a scan outlasting the budget) goes back to the next pass instead of pinning the lane for the whole warm.
	buildWarmFillHold = 40 * time.Second
	// buildWarmBudget bounds the whole warm, retries included; past it the verdict is incomplete and the deploy proceeds.
	buildWarmBudget = 15 * time.Minute
	// buildWarmBackoffMin/Max space the retry passes and listing re-asks.
	buildWarmBackoffMin = 5 * time.Second
	buildWarmBackoffMax = 60 * time.Second
	// buildWarmRetryAfterCap bounds a server-sent Retry-After.
	buildWarmRetryAfterCap = 60 * time.Second
	// buildWarmEmptyListingTries is how many 200s with no rows make a listing legitimately empty (a network with no markets).
	buildWarmEmptyListingTries = 3
	// buildWarmDonePercent is the share of reads that must answer 200 for the verdict to be done.
	buildWarmDonePercent = 98
	// buildRewarmPeriod spaces the re-warm's cycles start to start, half the asset-detail TTL so a cycle may overrun it and still
	// refresh each entry before it lapses.
	buildRewarmPeriod = v1.AssetDetailCacheTTL / 2
	// buildRewarmWindow, from the warm's end, covers the explorer build the deploy starts once readyz reports the warm: it has
	// begun minutes after the warm ended and read for ten more.
	buildRewarmWindow = 30 * time.Minute
	// buildChartRewarmPeriod spaces the pair-chart re-warm on the wall-clock multiples of 10 minutes: one cycle starts as each
	// hourly bucket closes (when every 24h/1h chart entry expires), and each rebuild lands well inside the 15-minute refresh
	// bound that otherwise ends an hourly entry.
	buildChartRewarmPeriod = 10 * time.Minute
)

// buildWarmListing is the rows of a listing the build enumerates: asset_id for /v1/assets, base/quote for /v1/markets.
type buildWarmListing []struct {
	AssetID string `json:"asset_id"`
	Base    string `json:"base"`
	Quote   string `json:"quote"`
}

// buildWarmer warms every [explorerBuildWarmSet] read for every row of the listings the build enumerates, retrying a listing
// until it answers and a read until it answers 200, within [buildWarmBudget].
type buildWarmer struct {
	logger *slog.Logger
	get    func(string) *http.Response
	budget time.Duration
	now    func() time.Time
	// sleep waits d, reporting false when ctx ended first.
	sleep func(ctx context.Context, d time.Duration) bool
	// lanes and fillLanes are the [buildWarmLanes] and [buildWarmFillLanes] slots, shared by both listings' reads.
	lanes, fillLanes chan struct{}
	// rewarmPeriod, chartRewarmPeriod and rewarmWindow are [buildRewarmPeriod], [buildChartRewarmPeriod] and [buildRewarmWindow].
	rewarmPeriod, chartRewarmPeriod, rewarmWindow time.Duration
	// rewarmEnd is when [buildWarmer.rewarm] stops; rewarms the reads it keeps warm, one per listing that answered.
	rewarmEnd time.Time
	rewarms   []rewarmReads
}

func newBuildWarmer(logger *slog.Logger, get func(string) *http.Response) *buildWarmer {
	return &buildWarmer{
		logger: logger, get: get, budget: buildWarmBudget, now: time.Now, sleep: sleepCtx,
		lanes: make(chan struct{}, buildWarmLanes), fillLanes: make(chan struct{}, buildWarmFillLanes),
		rewarmPeriod: buildRewarmPeriod, chartRewarmPeriod: buildChartRewarmPeriod, rewarmWindow: buildRewarmWindow,
	}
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

// fillBacked reports a read served from the markets cache, whose cold fill holds a shared fill slot.
func fillBacked(path string) bool {
	return strings.HasPrefix(path, "/v1/pools") || strings.HasPrefix(path, "/v1/markets")
}

// buildWarmPhase is one listing's outcome: whether the listing answered, and its reads' final statuses.
type buildWarmPhase struct {
	listingOK   bool
	total, ok   int
	passes      int
	finalCounts map[int]int
	rows        buildWarmListing
}

// run warms both listings' reads at once and returns [v1.BuildWarmDone] when both listings answered (rows, or legitimately empty)
// and at least [buildWarmDonePercent] of the reads answered 200, else [v1.BuildWarmIncomplete]. It logs each pass's and the final
// per-status counts.
func (w *buildWarmer) run(ctx context.Context) string {
	start := w.now()
	deadline := start.Add(w.budget)
	var assets, markets buildWarmPhase
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		defer recoverBackgroundWorker(w.logger, "self-prewarm-build-assets")
		assets = w.phase(ctx, "assetListing", deadline)
	}()
	go func() {
		defer wg.Done()
		defer recoverBackgroundWorker(w.logger, "self-prewarm-build-markets")
		markets = w.phase(ctx, "marketListing", deadline)
	}()
	wg.Wait()
	total, ok := assets.total+markets.total, assets.ok+markets.ok
	final := map[int]int{}
	for _, p := range []buildWarmPhase{assets, markets} {
		for code, n := range p.finalCounts {
			final[code] += n
		}
	}
	state := v1.BuildWarmIncomplete
	if ctx.Err() == nil && assets.listingOK && markets.listingOK && ok*100 >= buildWarmDonePercent*total {
		state = v1.BuildWarmDone
	}
	// The build runs after an incomplete warm too, so a listing's reads stay warm whenever it answered.
	if ctx.Err() == nil {
		w.rewarmEnd = w.now().Add(w.rewarmWindow)
		if assets.listingOK {
			w.rewarms = append(w.rewarms, rewarmReads{
				name: "asset_detail", listingKey: "assetListing", template: "assetDetail",
				period: w.rewarmPeriod, bound: v1.AssetDetailCacheTTL, rows: assets.rows,
			})
		}
		if markets.listingOK {
			w.rewarms = append(w.rewarms, rewarmReads{
				name: "pair_chart", listingKey: "marketListing", template: "pairChart",
				period: w.chartRewarmPeriod, aligned: true, bound: w.chartRewarmPeriod, rows: markets.rows,
			})
		}
	}
	w.logger.Info("explorer build warm finished", "state", state, "paths", total, "ok", ok,
		"asset_listing_ok", assets.listingOK, "market_listing_ok", markets.listingOK,
		"passes", max(assets.passes, markets.passes), "status", statusBreakdown(final),
		"duration", w.now().Sub(start).Round(time.Second).String())
	return state
}

// rewarmReads is one listing's re-warmed reads: its template's read for every row, re-asked each period.
type rewarmReads struct {
	name, listingKey, template string
	period                     time.Duration
	// aligned starts cycles on the wall-clock multiples of period, so one starts as each bucket of that grid closes.
	aligned bool
	// bound is the cycle length past which entries may have lapsed.
	bound time.Duration
	rows  buildWarmListing
}

// rewarm runs every [rewarmReads] the warm left until [buildRewarmWindow] after it ended: the warm is one-shot, and a prewarm ask
// rebuilds and re-stores its entry, so without it the build reads entries that lapsed after the warm. Both share the warm's lanes.
func (w *buildWarmer) rewarm(ctx context.Context) {
	defer recoverBackgroundWorker(w.logger, "self-prewarm-build-rewarm")
	var wg sync.WaitGroup
	for _, rr := range w.rewarms {
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer recoverBackgroundWorker(w.logger, "self-prewarm-build-rewarm-"+rr.name)
			w.rewarmLoop(ctx, rr)
		}()
	}
	wg.Wait()
}

// rewarmLoop re-reads rr's listing and re-asks its read for each current row (the last answered set when the listing does not
// answer, so a row entering the list is covered) every period, start to start: a cycle that overran is followed at once, never
// by a catch-up burst.
func (w *buildWarmer) rewarmLoop(ctx context.Context, rr rewarmReads) {
	end, rows := w.rewarmEnd, rr.rows
	cycles, longest, totals := 0, time.Duration(0), map[int]int{}
	nextAfter := func(t time.Time) time.Time {
		if rr.aligned {
			return t.Truncate(rr.period).Add(rr.period)
		}
		return t.Add(rr.period)
	}
	for next := nextAfter(w.now()); ; {
		if wait := next.Sub(w.now()); wait > 0 && !w.sleepUntil(ctx, wait, end) {
			break
		}
		if ctx.Err() != nil || !w.now().Before(end) {
			break
		}
		start := w.now()
		fresh, code, ok := w.rewarmListing(ctx, rr.listingKey)
		if !ok {
			break
		}
		if len(fresh) > 0 {
			rows = fresh
		}
		counts := map[int]int{code: 1}
		paths := buildWarmPaths(map[string]string{rr.template: explorerBuildWarmSet[rr.template]}, rows, rows)
		for _, c := range w.pass(ctx, paths, end) {
			counts[c]++
		}
		for c, n := range counts {
			totals[c] += n
		}
		cycles++
		took := w.now().Sub(start)
		longest = max(longest, took)
		w.logger.Debug("explorer build rewarm cycle", "reads", rr.name, "cycle", cycles, "paths", 1+len(paths),
			"status", statusBreakdown(counts), "duration", took.Round(time.Millisecond).String())
		if took > rr.bound {
			w.logger.Warn("explorer build rewarm cycle outlasted its bound; entries may have lapsed", "reads", rr.name,
				"cycle", cycles, "duration", took.Round(time.Second).String(), "bound", rr.bound.String())
		}
		next = nextAfter(start)
	}
	w.logger.Info("explorer build rewarm finished", "reads", rr.name, "cycles", cycles, "status", statusBreakdown(totals),
		"longest_cycle", longest.Round(time.Second).String())
}

// rewarmListing reads a listing once within the lanes: its rows when it answered, and its status; ok is false when ctx ended
// before a lane freed.
func (w *buildWarmer) rewarmListing(ctx context.Context, listingKey string) (buildWarmListing, int, bool) {
	path := explorerBuildWarmSet[listingKey]
	fill := fillBacked(path)
	if !w.acquire(ctx, fill) {
		return nil, 0, false
	}
	defer w.release(fill)
	rows, code, _, _ := w.readListing(path)
	return rows, code, true
}

// phase reads one listing, then asks the reads its rows fill in passes until every one answered 200 or the deadline passes.
func (w *buildWarmer) phase(ctx context.Context, listingKey string, deadline time.Time) buildWarmPhase {
	rows, listingOK := w.listing(ctx, explorerBuildWarmSet[listingKey], deadline)
	var pending []string
	if listingKey == "assetListing" {
		pending = buildWarmPaths(explorerBuildWarmSet, rows, nil)
	} else {
		pending = buildWarmPaths(explorerBuildWarmSet, nil, rows)
	}
	res := buildWarmPhase{listingOK: listingOK, total: len(pending), finalCounts: map[int]int{}, rows: rows}
	backoff := buildWarmBackoffMin
	for len(pending) > 0 && ctx.Err() == nil && w.now().Before(deadline) {
		res.passes++
		codes := w.pass(ctx, pending, deadline)
		passCounts, retry := map[int]int{}, pending[:0:0]
		for i, code := range codes {
			passCounts[code]++
			if code == http.StatusOK {
				res.ok++
			} else {
				retry = append(retry, pending[i])
			}
		}
		w.logger.Info("explorer build warm pass", "listing", listingKey, "pass", res.passes, "paths", len(pending),
			"status", statusBreakdown(passCounts))
		pending = retry
		if len(pending) == 0 || !w.sleepUntil(ctx, backoff, deadline) {
			break
		}
		backoff = min(2*backoff, buildWarmBackoffMax)
	}
	res.finalCounts[http.StatusOK] = res.ok
	res.finalCounts[-1] = len(pending) // never answered 200 within the budget
	return res
}

// pass asks each path once, within the shared lane caps, and returns each path's status (0: no response, or not sent before the
// deadline or cancellation).
func (w *buildWarmer) pass(ctx context.Context, paths []string, deadline time.Time) []int {
	codes := make([]int, len(paths))
	var wg sync.WaitGroup
	for i, path := range paths {
		fill := fillBacked(path)
		if !w.acquire(ctx, fill) {
			break
		}
		if !w.now().Before(deadline) {
			w.release(fill)
			break
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer w.release(fill)
			defer recoverBackgroundWorker(w.logger, "self-prewarm-build-lane")
			codes[i] = w.askUntilAnswered(ctx, path, fill, deadline)
		}()
	}
	wg.Wait()
	return codes
}

// acquire takes a lane (and a fill lane for a fill-backed read), false when ctx ended first.
func (w *buildWarmer) acquire(ctx context.Context, fill bool) bool {
	select {
	case w.lanes <- struct{}{}:
	case <-ctx.Done():
		return false
	}
	if !fill {
		return true
	}
	select {
	case w.fillLanes <- struct{}{}:
		return true
	case <-ctx.Done():
		<-w.lanes
		return false
	}
}

func (w *buildWarmer) release(fill bool) {
	if fill {
		<-w.fillLanes
	}
	<-w.lanes
}

// askUntilAnswered asks path and, while it is refused (429, 503, no response), holds off for Retry-After while keeping its lane.
// A fill-backed read then asks the SAME path again, joining the fill its refused ask started, instead of starting another; any
// other read, or one still refused after [buildWarmFillHold], returns its refusal for a later pass.
func (w *buildWarmer) askUntilAnswered(ctx context.Context, path string, fill bool, deadline time.Time) int {
	start := w.now()
	for {
		code, wait := w.ask(path)
		if wait == 0 {
			return code
		}
		if !w.sleepUntil(ctx, wait, deadline) || !fill || w.now().Sub(start) >= buildWarmFillHold {
			return code
		}
	}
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

// listing reads one listing until it answers 200 with rows, or with no rows [buildWarmEmptyListingTries] times (legitimately
// empty), or the deadline passes; ok reports it answered. It asks within the lane caps and, like a fill-backed read, keeps its lane
// across re-asks for up to [buildWarmFillHold], so the fill a refused ask started counts against them.
func (w *buildWarmer) listing(ctx context.Context, path string, deadline time.Time) (buildWarmListing, bool) {
	fill, held, heldSince := fillBacked(path), false, time.Time{}
	defer func() {
		if held {
			w.release(fill)
		}
	}()
	backoff, empty := buildWarmBackoffMin, 0
	for attempt := 1; ; attempt++ {
		if !held {
			if !w.acquire(ctx, fill) {
				return nil, false
			}
			held, heldSince = true, w.now()
		}
		rows, code, answered, wait := w.readListing(path)
		if answered || w.now().Sub(heldSince) >= buildWarmFillHold {
			w.release(fill)
			held = false
		}
		if len(rows) > 0 {
			return rows, true
		}
		if answered {
			if empty++; empty >= buildWarmEmptyListingTries {
				w.logger.Info("explorer build warm listing empty", "path", path, "attempts", attempt)
				return nil, true
			}
		}
		w.logger.Info("explorer build warm listing not ready", "path", path, "attempt", attempt, "status", code)
		if !w.sleepUntil(ctx, max(wait, backoff), deadline) {
			return nil, false
		}
		backoff = min(2*backoff, buildWarmBackoffMax)
	}
}

// readListing GETs a listing; answered is a 200 whose body decoded.
func (w *buildWarmer) readListing(path string) (rows buildWarmListing, code int, answered bool, wait time.Duration) {
	resp := w.get(path)
	if resp == nil {
		return nil, 0, false, 0
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, resp.StatusCode, false, refusalWait(resp)
	}
	var body struct {
		Data buildWarmListing `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return nil, resp.StatusCode, false, 0
	}
	return body.Data, resp.StatusCode, true, 0
}

// sleepUntil waits d unless that would pass deadline; false when it did not wait the full d.
func (w *buildWarmer) sleepUntil(ctx context.Context, d time.Duration, deadline time.Time) bool {
	if ctx.Err() != nil || !w.now().Add(d).Before(deadline) {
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
