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
// every assetListing row, {base}/{quote} every marketListing row, {ticker} every fiat currencyListing row.
var explorerBuildWarmSet = map[string]string{
	"assetListing":    "/v1/assets?limit=500&include=sparkline24h,sparkline7d",
	"assetDetail":     "/v1/assets/{asset}",
	"assetPools":      "/v1/pools?asset={asset}&limit=100&order_by=volume_24h_usd_desc",
	"assetChart":      "/v1/chart?asset={asset}&quote=fiat:USD&timeframe=24h&granularity=1h",
	"marketListing":   "/v1/markets?limit=500&order_by=volume_24h_usd_desc",
	"pairPools":       "/v1/pools?base={base}&quote={quote}&limit=50",
	"pairChart":       "/v1/chart?asset={base}&quote={quote}&timeframe=24h&granularity=1h",
	"currencyListing": "/v1/assets/verified",
	"currencyChart":   "/v1/chart?asset=fiat:{ticker}&quote=fiat:USD&timeframe=1w&granularity=1d",
}

// buildWarmSlots is the template slot each listing's rows fill.
var buildWarmSlots = map[string]string{"assetListing": "{asset}", "marketListing": "{base}", "currencyListing": "{ticker}"}

const (
	// buildWarmLanes caps the warm's reads in flight.
	buildWarmLanes = 4
	// buildWarmFillLanes caps its /v1/pools and /v1/markets reads in flight. Each can start a markets-cache fill that keeps one of the
	// six shared fill slots for up to 30 s after its request answers 503 at 8 s. A lane refused 503 re-asks the SAME path, joining
	// that fill, before it takes another, so the warm never holds more than this many slots and leaves four to real clients.
	buildWarmFillLanes = 2
	// buildChartRewarmLanes is the pair-chart re-warm's own lane, apart from the asset-detail re-warm's, so a slow chart cycle
	// never stretches an asset cycle past its TTL. One lane rebuilds 500 pairs inside the 10-minute period at up to 1.2 s a cold
	// read (past it the cycle warns). Every entry expires at the hour close, so pair n, in listing (volume) order, is cold for n
	// reads' time after it; past 1.8 s a read a cycle outlasts the 15-minute refresh bound and the tail lapses between rebuilds.
	buildChartRewarmLanes = 1
	// buildEmbedChartRewarmLanes is the embed charts' re-warm lane, beside the pair charts' full one: the asset charts of listed
	// assets with no 24h sparkline (at most 500) and ~44 fiat tickers, so at most ~544 reads a cycle, 10.9 min at 1.2 s a cold
	// read, inside the 15-minute refresh bound. Each warm lane holds at most one of the API's eight chart rebuild slots.
	buildEmbedChartRewarmLanes = 1
	// buildEmbedChartRewarmBound is that refresh bound: an embed cycle longer than it warns that entries may have lapsed.
	buildEmbedChartRewarmBound = 15 * time.Minute
	// buildWarmFillHold bounds those re-asks, counted from the first refusal: a fill outlives that answer by at most its 30 s
	// budget, so past it (with margin) the fill has ended. A path still refused then (a scan outlasting the budget) goes back to
	// the next pass instead of pinning the lane for the whole warm.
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
	// buildWarmClientErrorPercent is the share of reads past which client errors make the verdict incomplete.
	buildWarmClientErrorPercent = 2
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

// buildWarmListing is the rows of a listing the build enumerates: asset_id for /v1/assets, base/quote for /v1/markets,
// ticker/class for /v1/assets/verified.
type buildWarmListing []struct {
	AssetID string `json:"asset_id"`
	Base    string `json:"base"`
	Quote   string `json:"quote"`
	Ticker  string `json:"ticker"`
	Class   string `json:"class"`
	// PriceHistory24h is only counted: the asset embed reads its chart only when the listing row has none.
	PriceHistory24h []struct{} `json:"price_history_24h"`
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
	// lanes and fillLanes are the [buildWarmLanes] and [buildWarmFillLanes] slots, shared by every listing's reads; chartLanes is
	// [buildChartRewarmLanes], embedChartLanes [buildEmbedChartRewarmLanes].
	lanes, fillLanes, chartLanes, embedChartLanes chan struct{}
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
		chartLanes: make(chan struct{}, buildChartRewarmLanes), embedChartLanes: make(chan struct{}, buildEmbedChartRewarmLanes),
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

// buildWarmPhase is one listing's outcome: whether the listing answered, and its reads' final statuses. clientErrors are reads
// refused for good ([clientError]), answered and left out of the verdict's share.
type buildWarmPhase struct {
	listingOK               bool
	total, ok, clientErrors int
	passes                  int
	finalCounts             map[int]int
	rows                    buildWarmListing
}

// run warms every listing's reads at once and returns [v1.BuildWarmDone] when every listing answered (rows, or legitimately empty)
// and at least [buildWarmDonePercent] of the reads answered 200, else [v1.BuildWarmIncomplete]. It logs each pass's and the final
// per-status counts.
func (w *buildWarmer) run(ctx context.Context) string {
	start := w.now()
	deadline := start.Add(w.budget)
	var assets, markets, currencies buildWarmPhase
	var wg sync.WaitGroup
	wg.Add(3)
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
	go func() {
		defer wg.Done()
		defer recoverBackgroundWorker(w.logger, "self-prewarm-build-currencies")
		currencies = w.phase(ctx, "currencyListing", deadline)
	}()
	wg.Wait()
	w.warmPriceBatches(ctx, deadline, assets.rows, markets.rows)
	phases := []buildWarmPhase{assets, markets, currencies}
	var total, ok, clientErrors int
	final := map[int]int{}
	for _, p := range phases {
		total, ok, clientErrors = total+p.total, ok+p.ok, clientErrors+p.clientErrors
		for code, n := range p.finalCounts {
			final[code] += n
		}
	}
	state := v1.BuildWarmIncomplete
	tooMany := w.warnClientErrors("explorer build warm: client errors past their share", final, total)
	mostlyNotFound := false
	for i, key := range []string{"assetListing", "marketListing", "currencyListing"} {
		mostlyNotFound = w.warnNotFound(key, phases[i]) || mostlyNotFound
	}
	answered := ok > 0 || total == 0
	if ctx.Err() == nil && assets.listingOK && markets.listingOK && currencies.listingOK && !tooMany && !mostlyNotFound &&
		answered && ok*100 >= buildWarmDonePercent*(total-clientErrors) {
		state = v1.BuildWarmDone
	}
	// The build runs after an incomplete warm too, so a listing's reads stay warm whenever it answered.
	if ctx.Err() == nil {
		w.rewarmEnd = w.now().Add(w.rewarmWindow)
		if assets.listingOK {
			w.rewarms = append(w.rewarms, rewarmReads{
				name: "asset_detail", listingKey: "assetListing", template: "assetDetail", lanes: w.lanes,
				period: w.rewarmPeriod, bound: v1.AssetDetailCacheTTL, rows: assets.rows,
			})
		}
		// The charts re-warm on the chart grid, each cycle starting as an hour bucket closes; the pair charts fill their lane,
		// so the embed charts take their own, bounded by the refresh bound their worst-case cycle fits.
		for _, c := range []struct {
			name, listingKey, template string
			p                          buildWarmPhase
			lanes                      chan struct{}
			bound                      time.Duration
		}{
			{"asset_chart", "assetListing", "assetChart", assets, w.embedChartLanes, buildEmbedChartRewarmBound},
			{"pair_chart", "marketListing", "pairChart", markets, w.chartLanes, w.chartRewarmPeriod},
			{"currency_chart", "currencyListing", "currencyChart", currencies, w.embedChartLanes, buildEmbedChartRewarmBound},
		} {
			if c.p.listingOK {
				w.rewarms = append(w.rewarms, rewarmReads{
					name: c.name, listingKey: c.listingKey, template: c.template, lanes: c.lanes,
					period: w.chartRewarmPeriod, aligned: true, bound: c.bound, rows: c.p.rows,
				})
			}
		}
	}
	w.logger.Info("explorer build warm finished", "state", state, "paths", total, "ok", ok, "client_errors", clientErrors,
		"asset_listing_ok", assets.listingOK, "market_listing_ok", markets.listingOK, "currency_listing_ok", currencies.listingOK,
		"passes", max(assets.passes, markets.passes, currencies.passes), "status", statusBreakdown(final),
		"duration", w.now().Sub(start).Round(time.Second).String())
	return state
}

// rewarmReads is one listing's re-warmed reads: its template's read for every row, re-asked each period.
type rewarmReads struct {
	name, listingKey, template string
	// lanes are the slots its reads take: the asset re-warm keeps the warm's, the chart re-warms a chart lane.
	lanes  chan struct{}
	period time.Duration
	// aligned starts cycles on the wall-clock multiples of period, so one starts as each bucket of that grid closes.
	aligned bool
	// bound is the cycle length past which entries may have lapsed.
	bound time.Duration
	rows  buildWarmListing
}

// rewarm runs every [rewarmReads] the warm left until [buildRewarmWindow] after it ended: the warm is one-shot, and a prewarm ask
// rebuilds and re-stores its entry, so without it the build reads entries that lapsed after the warm.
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
		fresh, code, ok := w.rewarmListing(ctx, rr.lanes, rr.listingKey)
		if !ok {
			break
		}
		if len(fresh) > 0 {
			rows = fresh
		}
		counts := map[int]int{code: 1}
		paths := buildWarmPaths(map[string]string{rr.template: explorerBuildWarmSet[rr.template]}, rr.listingKey, rows)
		for _, c := range w.pass(ctx, rr.lanes, paths, end) {
			counts[c]++
		}
		for c, n := range counts {
			totals[c] += n
		}
		cycles++
		w.warnClientErrors("explorer build rewarm cycle: client errors past their share", counts, 1+len(paths),
			"reads", rr.name, "cycle", cycles)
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

// rewarmListing reads a listing once within lanes: its rows when it answered, and its status; ok is false when ctx ended
// before a lane freed.
func (w *buildWarmer) rewarmListing(ctx context.Context, lanes chan struct{}, listingKey string) (buildWarmListing, int, bool) {
	path := explorerBuildWarmSet[listingKey]
	fill := fillBacked(path)
	if !w.acquire(ctx, lanes, fill) {
		return nil, 0, false
	}
	defer w.release(lanes, fill)
	rows, code, _, _ := w.readListing(path)
	return rows, code, true
}

// clientError is a status the API will repeat for the same read: a 4xx but 408 and 429, such as the 404 for a listed pair whose
// chart is withheld. It is answered, so never retried.
func clientError(code int) bool {
	return code >= 400 && code < 500 && code != http.StatusRequestTimeout && code != http.StatusTooManyRequests
}

// warnClientErrors logs msg at WARN with the per-status counts when the [clientError] statuses in counts other than 404 are
// over [buildWarmClientErrorPercent] of total reads (the API refusing the warm's own spellings), and reports whether they
// were. A 404 is the answer for a listed pair with no chart, however many there are. attrs lead the log line.
func (w *buildWarmer) warnClientErrors(msg string, counts map[int]int, total int, attrs ...any) bool {
	errs, n := map[int]int{}, 0
	for code, c := range counts {
		if clientError(code) && code != http.StatusNotFound {
			errs[code], n = c, n+c
		}
	}
	if n == 0 || n*100 <= buildWarmClientErrorPercent*total {
		return false
	}
	w.logger.Warn(msg, append(attrs, "client_errors", n, "paths", total, "status", statusBreakdown(errs))...)
	return true
}

// warnNotFound logs at WARN with p's per-status counts, and reports true, when 404s are over half of p's reads: a few
// listed pairs have no chart, but most of a phase not resolving means the warm's spellings no longer match the API's.
func (w *buildWarmer) warnNotFound(listingKey string, p buildWarmPhase) bool {
	n := p.finalCounts[http.StatusNotFound]
	if n*2 <= p.total {
		return false
	}
	w.logger.Warn("explorer build warm: most reads not found", "listing", listingKey, "not_found", n, "paths", p.total,
		"status", statusBreakdown(p.finalCounts))
	return true
}

// phase reads one listing, then asks the reads its rows fill in passes until every one answered 200 or a [clientError], or the
// deadline passes.
func (w *buildWarmer) phase(ctx context.Context, listingKey string, deadline time.Time) buildWarmPhase {
	rows, listingOK := w.listing(ctx, explorerBuildWarmSet[listingKey], deadline)
	pending := buildWarmPaths(explorerBuildWarmSet, listingKey, rows)
	res := buildWarmPhase{listingOK: listingOK, total: len(pending), finalCounts: map[int]int{}, rows: rows}
	backoff := buildWarmBackoffMin
	for len(pending) > 0 && ctx.Err() == nil && w.now().Before(deadline) {
		res.passes++
		codes := w.pass(ctx, w.lanes, pending, deadline)
		passCounts, retry := map[int]int{}, pending[:0:0]
		for i, code := range codes {
			passCounts[code]++
			switch {
			case code == http.StatusOK:
				res.ok++
			case clientError(code):
				res.clientErrors++
				res.finalCounts[code]++
			default:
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
func (w *buildWarmer) pass(ctx context.Context, lanes chan struct{}, paths []string, deadline time.Time) []int {
	codes := make([]int, len(paths))
	var wg sync.WaitGroup
	for i, path := range paths {
		fill := fillBacked(path)
		if !w.acquire(ctx, lanes, fill) {
			break
		}
		if !w.now().Before(deadline) {
			w.release(lanes, fill)
			break
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer w.release(lanes, fill)
			defer recoverBackgroundWorker(w.logger, "self-prewarm-build-lane")
			codes[i] = w.askUntilAnswered(ctx, path, fill, deadline)
		}()
	}
	wg.Wait()
	return codes
}

// acquire takes one of lanes (and a fill lane for a fill-backed read), false when ctx ended first.
func (w *buildWarmer) acquire(ctx context.Context, lanes chan struct{}, fill bool) bool {
	select {
	case lanes <- struct{}{}:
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
		<-lanes
		return false
	}
}

func (w *buildWarmer) release(lanes chan struct{}, fill bool) {
	if fill {
		<-w.fillLanes
	}
	<-lanes
}

// askUntilAnswered asks path and, while it is refused (429, 503, no response), holds off for Retry-After while keeping its lane.
// A fill-backed read then asks the SAME path again, joining the fill its refused ask started, instead of starting another; any
// other read, or one still refused after [buildWarmFillHold], returns its refusal for a later pass.
func (w *buildWarmer) askUntilAnswered(ctx context.Context, path string, fill bool, deadline time.Time) int {
	var refused time.Time
	for {
		code, wait := w.ask(path)
		if wait == 0 {
			return code
		}
		refused = w.firstAt(refused)
		if !w.sleepUntil(ctx, wait, deadline) || !fill || w.now().Sub(refused) >= buildWarmFillHold {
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
			w.release(w.lanes, fill)
		}
	}()
	backoff, empty := buildWarmBackoffMin, 0
	for attempt := 1; ; attempt++ {
		if !held {
			if !w.acquire(ctx, w.lanes, fill) {
				return nil, false
			}
			held, heldSince = true, time.Time{}
		}
		rows, code, answered, wait := w.readListing(path)
		heldSince = w.firstAt(heldSince)
		if answered || w.now().Sub(heldSince) >= buildWarmFillHold {
			w.release(w.lanes, fill)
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

// firstAt is t, or now when t is unset: the time of the first of a series of answers.
func (w *buildWarmer) firstAt(t time.Time) time.Time {
	if t.IsZero() {
		return w.now()
	}
	return t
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

// buildWarmPaths expands every per-row template of set whose slot listingKey's rows fill ([buildWarmSlots]); listing templates
// are skipped. As the build reads them: assetChart only for a row with no 24h sparkline, and {ticker} only for a fiat row other
// than USD (fiat:USD against itself is refused as an identity pair).
func buildWarmPaths(set map[string]string, listingKey string, rows buildWarmListing) []string {
	slot := buildWarmSlots[listingKey]
	var paths []string
	for _, key := range slices.Sorted(maps.Keys(set)) {
		tmpl := set[key]
		if slot == "" || strings.HasSuffix(key, "Listing") || !strings.Contains(tmpl, slot) {
			continue
		}
		for _, row := range rows {
			switch {
			case slot == "{asset}" && row.AssetID != "" && (key != "assetChart" || len(row.PriceHistory24h) == 0):
				paths = append(paths, strings.ReplaceAll(tmpl, "{asset}", escapeSlot(tmpl, row.AssetID)))
			case slot == "{base}" && row.Base != "" && row.Quote != "":
				r := strings.NewReplacer("{base}", url.QueryEscape(row.Base), "{quote}", url.QueryEscape(row.Quote))
				paths = append(paths, r.Replace(tmpl))
			case slot == "{ticker}" && row.Ticker != "" && row.Class == "fiat" && !strings.EqualFold(row.Ticker, "USD"):
				paths = append(paths, strings.ReplaceAll(tmpl, "{ticker}", url.QueryEscape(row.Ticker)))
			}
		}
	}
	return paths
}

// warmPriceBatches asks the build's price batches once each, after the per-row reads. Best effort and outside the verdict: a
// batch that does not answer only leaves its dormant pairs for the build to walk.
func (w *buildWarmer) warmPriceBatches(ctx context.Context, deadline time.Time, assets, markets buildWarmListing) {
	paths := append(buildWarmPriceBatchPaths("assetListing", assets), buildWarmPriceBatchPaths("marketListing", markets)...)
	if len(paths) == 0 || ctx.Err() != nil {
		return
	}
	counts := map[int]int{}
	for _, code := range w.pass(ctx, w.lanes, paths, deadline) {
		counts[code]++
	}
	w.logger.Info("explorer build warm price batches", "paths", len(paths), "status", statusBreakdown(counts))
}

// buildWarmPriceBatchChunk is the build's ids per /v1/price/batch read (PRICE_BATCH_GET_MAX_IDS in web/explorer/src/lib/price-batch.ts).
const buildWarmPriceBatchChunk = 100

// buildWarmPriceBatchPaths is the price batches the build makes over a listing (buildFetchPriceBatch in
// web/explorer/src/lib/buildFetch.ts): every listed asset against fiat:USD and against native, and per listed quote every base against it, as
// sorted ids in chunks. A batch row is not cached, but the store's dormant-pair walks it runs are, per pair.
func buildWarmPriceBatchPaths(listingKey string, rows buildWarmListing) []string {
	byQuote := map[string][]string{}
	for _, row := range rows {
		switch {
		case listingKey == "assetListing" && row.AssetID != "":
			// An asset page with no USD price asks the whole listing against native.
			byQuote["fiat:USD"] = append(byQuote["fiat:USD"], row.AssetID)
			byQuote["native"] = append(byQuote["native"], row.AssetID)
		case listingKey == "marketListing" && row.Base != "" && row.Quote != "":
			byQuote[row.Quote] = append(byQuote[row.Quote], row.Base)
		}
	}
	var paths []string
	for _, quote := range slices.Sorted(maps.Keys(byQuote)) {
		ids := slices.DeleteFunc(byQuote[quote], func(id string) bool {
			return id == quote || id == "unknown_asset" || strings.HasPrefix(id, "pool:")
		})
		slices.Sort(ids)
		ids = slices.Compact(ids)
		for chunk := range slices.Chunk(ids, buildWarmPriceBatchChunk) {
			paths = append(paths, "/v1/price/batch?asset_ids="+url.QueryEscape(strings.Join(chunk, ","))+"&quote="+url.QueryEscape(quote))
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
