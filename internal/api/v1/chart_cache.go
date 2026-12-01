package v1

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/canonical"
	"github.com/Stellar-Index/StellarIndex/internal/obs"
	"github.com/Stellar-Index/StellarIndex/internal/pricingguard"
	"github.com/Stellar-Index/StellarIndex/internal/worker"
)

// chartCacheCap bounds a cached /v1/chart body whatever its grain. It is the coarsest refresh cadence behind a sub-daily
// grain (prices_1h, twap_1h), and bounds what a bucket close does not: the thin-market label, the FX primary switching in
// place at forex.switch_at, and late trades restating a closed daily bucket.
const chartCacheCap = 15 * time.Minute

// chartCacheMaxEntries bounds the cache's entry count: the key carries client-chosen assets.
const chartCacheMaxEntries = 4096

// chartCacheMaxBytes bounds the bodies held in all; past it the soonest to expire go first.
const chartCacheMaxBytes = 256 << 20

// chartCacheMaxBody caps what one entry holds (about 25,000 points); a larger body is served but not cached.
const chartCacheMaxBody = 2 << 20

// chartCacheGrace is how long past its expiry a body is still replayed while one rebuild runs behind it. Every hourly entry
// expires at the same bucket close; without it, each read in that instant rebuilt at once (573 in one minute at a deploy).
// In the grace a replay can trail a fresh read by what the expiry marked: the bucket that left the window's start, or the
// one a view refresh materialized.
const chartCacheGrace = time.Minute

// chartRebuildSlots caps the cached chart builds in flight at once; chartRebuildWait is the most a reader with no body to
// replay waits for a slot before building without one.
const (
	chartRebuildSlots = 8
	chartRebuildWait  = 2 * time.Second
)

// chartResponseCache holds clean /v1/chart bodies until the series could next change (see [chartBodyExpiry]), collapsing
// concurrent identical misses into one build. A hit replays the body byte for byte: as_of is the build's, and a body is
// stored only when nothing in it is stale, withheld or missing. Past its expiry a body is replayed only inside
// [chartCacheGrace] and never past [chartCacheCap] from its build, while one rebuild replaces it.
type chartResponseCache struct {
	now     func() time.Time
	mu      sync.Mutex
	entries map[string]*chartCacheEntry
	bytes   int // bodies held by entries
	// slots are the [chartRebuildSlots]; slotWait is [chartRebuildWait].
	slots    chan struct{}
	slotWait time.Duration
}

type chartCacheEntry struct {
	// flight is closed when the build ends; ok then reports whether it left a body to replay.
	flight     chan struct{}
	ok         bool
	body       []byte
	expiresAt  time.Time // when a fresh read may first differ
	staleUntil time.Time // the end of its grace
	refreshing bool      // a rebuild behind the stale body is running
}

func newChartResponseCache() *chartResponseCache {
	return &chartResponseCache{
		now: time.Now, entries: map[string]*chartCacheEntry{},
		slots: make(chan struct{}, chartRebuildSlots), slotWait: chartRebuildWait,
	}
}

func (c *chartResponseCache) count(result string) {
	obs.APICacheOpsTotal.WithLabelValues("chart_response", "chart", result).Inc()
}

// chartCacheKey is every input the series is built from, parsed: the request's own spellings of asset and quote (XLM's
// spellings serve different venue sets), timeframe, served granularity ([chartWindowGranularity]) and price type. The build
// reads only the served grain, so requests snapped or coarsened onto one grain share a body.
func chartCacheKey(pair canonical.Pair, tfRaw, servedGran, priceType string) string {
	return strings.Join([]string{pair.Base.String(), pair.Quote.String(), tfRaw, servedGran, priceType}, "|")
}

// chartRefreshEvery is how often the view behind a served grain is re-materialized (migration 0187's refresh policies): a
// fresh read shows a new or restated closed bucket only after a refresh, so a body held this long is at most one refresh
// behind one. Zero for a grain with no view (the cap applies).
func chartRefreshEvery(gran string, twap bool) time.Duration {
	if twap {
		switch gran {
		case "1h":
			return 15 * time.Minute
		case "1d":
			return 6 * time.Hour
		}
		return 0
	}
	switch gran {
	case "1m":
		return 30 * time.Second
	case "15m":
		return 5 * time.Minute
	case "1h":
		return 15 * time.Minute
	case "4h":
		return time.Hour
	case "1d":
		return 6 * time.Hour
	case "1w", "1mo":
		return 24 * time.Hour
	}
	return 0
}

// chartBodyExpiry is when a series built at `at` could next differ from a fresh build: the next instant a bucket of the served
// grain closes or the window's start passes one (both on the grid of gcd(grain, window)), one view refresh after `at`, or
// [chartCacheCap], whichever is first. Calendar grains (1w, 1mo) and every window are whole days, so their grid is the UTC day.
// A fiat:fiat series reads closed UTC days of fx_quotes, which change only at midnight and at the cap.
func chartBodyExpiry(at time.Time, pair canonical.Pair, servedGran string, window time.Duration, twap bool) time.Time {
	expiry := at.Add(chartCacheCap)
	fiat := pair.Base.Type == canonical.AssetFiat && pair.Quote.Type == canonical.AssetFiat
	step, fixed := chartFixedBucketWidth(servedGran)
	// A week bucket starts on Monday, which Truncate's epoch grid (a Thursday) does not; its day grid is exact.
	if !fixed || fiat || step > 24*time.Hour {
		step = 24 * time.Hour
	}
	if window > 0 {
		step = gcdDuration(step, window)
	}
	if next := at.UTC().Truncate(step).Add(step); next.Before(expiry) {
		expiry = next
	}
	if every := chartRefreshEvery(servedGran, twap); every > 0 && !fiat && at.Add(every).Before(expiry) {
		expiry = at.Add(every)
	}
	return expiry
}

func gcdDuration(a, b time.Duration) time.Duration {
	for b != 0 {
		a, b = b, a%b
	}
	return a
}

func (e *chartCacheEntry) settled() bool {
	select {
	case <-e.flight:
		return true
	default:
		return false
	}
}

// chartClaim is what [chartResponseCache.claim] hands a request.
type chartClaim struct {
	e *chartCacheEntry
	// leader: build e (in the map, or a slot of its own beside a live body). stale: replay e's body, past its expiry but in
	// its grace. refresh: this request starts the one rebuild behind a stale body. Neither leader nor stale: wait on e.
	leader, stale, refresh bool
}

// claim returns key's live entry, its stale body inside the grace, the build to wait on, or a new entry the caller builds. A
// prewarm always builds over a live entry, so its cadence, not reader traffic, bounds an entry's age; it builds into a slot
// of its own, so readers replay the live body meanwhile and a failed rebuild leaves it in place. Past expiry, inside the
// grace, exactly one request (reader or prewarm) rebuilds while every other replays the prior body.
func (c *chartResponseCache) claim(key string, prewarm bool) chartClaim {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	if cur, ok := c.entries[key]; ok {
		switch {
		case !cur.settled():
			return chartClaim{e: cur}
		case cur.ok && now.Before(cur.expiresAt):
			if !prewarm {
				return chartClaim{e: cur}
			}
			return chartClaim{e: &chartCacheEntry{flight: make(chan struct{})}, leader: true}
		case cur.ok && now.Before(cur.staleUntil):
			refresh := !cur.refreshing
			cur.refreshing = true
			return chartClaim{e: cur, stale: true, refresh: refresh}
		}
		c.removeLocked(key, cur)
	}
	if len(c.entries) >= chartCacheMaxEntries {
		c.evictLocked(1)
	}
	e := &chartCacheEntry{flight: make(chan struct{})}
	c.entries[key] = e
	return chartClaim{e: e, leader: true}
}

// refreshed ends the rebuild behind e's stale body, so a later reader in the grace may start another if it failed.
func (c *chartResponseCache) refreshed(e *chartCacheEntry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e.refreshing = false
}

// settle ends a build. A body with a future expiry becomes key's entry unless another build of key is still in flight; a
// failed build drops only its own placeholder, never a live body. The body is replayed until expiresAt, then inside the
// grace until min(expiresAt + [chartCacheGrace], builtAt + [chartCacheCap]).
func (c *chartResponseCache) settle(key string, e *chartCacheEntry, body []byte, builtAt, expiresAt time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	defer close(e.flight)
	cur, held := c.entries[key]
	if body == nil || !c.now().Before(expiresAt) {
		if held && cur == e {
			delete(c.entries, key)
		}
		return
	}
	e.ok, e.body, e.expiresAt = true, body, expiresAt
	e.staleUntil = expiresAt.Add(chartCacheGrace)
	if capAt := builtAt.Add(chartCacheCap); capAt.Before(e.staleUntil) {
		e.staleUntil = capAt
	}
	switch {
	case held && cur != e && !cur.settled():
		return
	case held && cur != e:
		c.removeLocked(key, cur)
	}
	c.entries[key] = e
	c.bytes += len(body)
	c.evictLocked(0)
}

func (c *chartResponseCache) removeLocked(key string, e *chartCacheEntry) {
	delete(c.entries, key)
	if e.ok {
		c.bytes -= len(e.body)
	}
}

// evictLocked drops expired entries, then the soonest to expire until the cache is under both bounds with room for `room`
// more entries; builds in flight are kept. Caller holds mu.
func (c *chartResponseCache) evictLocked(room int) {
	now := c.now()
	for k, e := range c.entries {
		if e.settled() && !now.Before(e.staleUntil) {
			c.removeLocked(k, e)
		}
	}
	for c.bytes > chartCacheMaxBytes || len(c.entries)+room > chartCacheMaxEntries {
		soonestKey, soonest := "", (*chartCacheEntry)(nil)
		for k, e := range c.entries {
			if e.settled() && (soonest == nil || e.expiresAt.Before(soonest.expiresAt)) {
				soonestKey, soonest = k, e
			}
		}
		if soonest == nil {
			return
		}
		c.removeLocked(soonestKey, soonest)
		c.count("evicted")
	}
}

// serveChartCached answers from c, or runs build and keeps its body until [chartBodyExpiry]. Nothing is stored or replayed
// while a source exclusion is set: a cached series could carry a bucket a new exclusion covers.
func (s *Server) serveChartCached(
	w http.ResponseWriter, r *http.Request, c *chartResponseCache, key string,
	expiry func(at time.Time, servedGran string) time.Time, build func(http.ResponseWriter, *http.Request),
) {
	timing := chartTimingOf(r.Context())
	if c == nil || !s.exclusionsEmpty(r) {
		timing.setCache("bypass")
		build(w, r)
		return
	}
	result := func(name string) {
		c.count(name)
		timing.setCache(name)
	}
	cl := c.claim(key, isPrewarmRequest(r))
	switch {
	case cl.leader:
		result("miss")
		s.buildChartEntry(w, r, c, key, cl.e, expiry, build, c.slotWait, true)
		return
	case cl.stale && cl.refresh && isPrewarmRequest(r):
		result("refresh")
		defer c.refreshed(cl.e)
		s.buildChartEntry(w, r, c, key, &chartCacheEntry{flight: make(chan struct{})}, expiry, build, c.slotWait, true)
		return
	case cl.stale:
		if cl.refresh {
			c.count("refresh")
			// The clone is taken here, before the reader's handler returns and its request is recycled. No server-wide
			// shutdown context reaches this package, so a rebuild in flight at shutdown ends on [chartRefreshBudget].
			go func(detached *http.Request) {
				// refreshChartEntry's own defers release the refreshing marker and settle its entry while a panic unwinds.
				defer worker.Recover(s.logger, "api-chart-cache-refresh")
				s.refreshChartEntry(detached, c, key, cl.e, expiry, build)
			}(r.Clone(context.WithoutCancel(r.Context())))
		}
		result("stale")
		replayChart(w, cl.e.body, "STALE")
		return
	}
	// A read that finds another request's build in flight waits for it: "coalesced", not "hit", so its wait is visible.
	served := "hit"
	select {
	case <-cl.e.flight:
	default:
		served = "coalesced"
		waitStart := time.Now()
		select {
		case <-cl.e.flight:
			timing.since(chartPhaseFlight, waitStart)
		case <-r.Context().Done():
			return
		}
	}
	if !cl.e.ok {
		result("miss")
		s.buildThroughSlots(w, r, c, build, c.slotWait, true)
		return
	}
	result(served)
	replayChart(w, cl.e.body, "HIT")
}

func replayChart(w http.ResponseWriter, body []byte, state string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Stellarindex-Cache", state)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

// buildThroughSlots runs build holding one of c's rebuild slots, so a boundary cannot fan out into more than
// [chartRebuildSlots] concurrent builds. Past wait without a slot, a reader (must) builds without one, so none is held
// longer, and a background rebuild gives up. Nothing is built once r's context has ended: its client is gone.
func (s *Server) buildThroughSlots(
	w http.ResponseWriter, r *http.Request, c *chartResponseCache, build func(http.ResponseWriter, *http.Request),
	wait time.Duration, must bool,
) {
	t := time.NewTimer(wait)
	defer t.Stop()
	waitStart, timing := time.Now(), chartTimingOf(r.Context())
	waited := func() {
		obs.APIChartSlotWaitSeconds.Observe(time.Since(waitStart).Seconds())
		timing.since(chartPhaseSlot, waitStart)
	}
	select {
	case c.slots <- struct{}{}:
		waited()
		defer func() { <-c.slots }()
	case <-t.C:
		waited()
		c.count("slot_timeout")
		if !must {
			return
		}
	case <-r.Context().Done():
		waited()
		return
	}
	if r.Context().Err() != nil {
		return
	}
	build(w, r)
}

// buildChartEntry builds e through the slots and settles it: a clean body is kept until expiry(at, its grain).
func (s *Server) buildChartEntry(
	w http.ResponseWriter, r *http.Request, c *chartResponseCache, key string, e *chartCacheEntry,
	expiry func(at time.Time, servedGran string) time.Time, build func(http.ResponseWriter, *http.Request),
	wait time.Duration, must bool,
) {
	at := c.now()
	rec := &chartRecorder{ResponseWriter: w}
	var body []byte
	var expiresAt time.Time
	defer func() { c.settle(key, e, body, at, expiresAt) }()
	s.buildThroughSlots(rec, r, c, build, wait, must)
	// A build its caller abandoned may have cut its reads short.
	if gran, ok := rec.clean(); ok && r.Context().Err() == nil && s.exclusionsEmpty(r) {
		body, expiresAt = rec.body.Bytes(), expiry(at, gran)
	}
}

// chartRefreshBudget bounds a background rebuild, slot wait included; the build's own reads stop at 8 s, and the slot wait
// is the remainder, chartRefreshSlotWait.
const (
	chartRefreshBudget   = 10 * time.Second
	chartRefreshSlotWait = 2 * time.Second
)

// refreshChartEntry rebuilds key behind stale's body, detached from the reader that started it (detached is that reader's
// request without cancellation): its abort must not cut the rebuild short. The new body replaces stale only if clean;
// otherwise stale stays until its grace ends, and the next reader in it starts another.
func (s *Server) refreshChartEntry(
	detached *http.Request, c *chartResponseCache, key string, stale *chartCacheEntry,
	expiry func(at time.Time, servedGran string) time.Time, build func(http.ResponseWriter, *http.Request),
) {
	defer c.refreshed(stale)
	ctx, cancel := context.WithTimeout(detached.Context(), chartRefreshBudget)
	defer cancel()
	s.buildChartEntry(&discardWriter{h: http.Header{}}, detached.WithContext(withoutChartTiming(ctx)), c, key,
		&chartCacheEntry{flight: make(chan struct{})}, expiry, build, chartRefreshSlotWait, false)
}

// discardWriter is the client of a background rebuild: nobody reads its answer but the cache.
type discardWriter struct{ h http.Header }

func (d *discardWriter) Header() http.Header         { return d.h }
func (d *discardWriter) Write(p []byte) (int, error) { return len(p), nil }
func (d *discardWriter) WriteHeader(int)             {}

// exclusionsEmpty reports a readable, empty source-exclusion set.
func (s *Server) exclusionsEmpty(r *http.Request) bool {
	_, judge, v := s.exclusionSnapshot(r.Context())
	return !judge && v == pricingguard.NotWithheld
}

// chartRecorder passes a chart response through to the client while keeping its status and body.
type chartRecorder struct {
	http.ResponseWriter
	status   int
	body     bytes.Buffer
	overflow bool
}

func (r *chartRecorder) WriteHeader(code int) {
	if r.status == 0 {
		r.status = code
	}
	r.ResponseWriter.WriteHeader(code)
}

func (r *chartRecorder) Write(p []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	if r.body.Len()+len(p) > chartCacheMaxBody {
		r.overflow = true
	} else if !r.overflow {
		r.body.Write(p)
	}
	return r.ResponseWriter.Write(p)
}

// Unwrap lets obs.MarkResponseFlags and http.ResponseController reach the writer below.
func (r *chartRecorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

// clean reports a body fit to replay and its served granularity: a 200 JSON series not marked no-store (how a degraded answer
// is marked), not stale, nothing withheld, and with points. An empty series is never kept: its coverage annotation comes from a
// probe that may not have finished, and a refused market-cap series is empty.
func (r *chartRecorder) clean() (string, bool) {
	h := r.Header()
	if r.overflow || r.status != http.StatusOK || !strings.HasPrefix(h.Get("Content-Type"), "application/json") ||
		strings.Contains(h.Get("Cache-Control"), "no-store") {
		return "", false
	}
	var env struct {
		Data struct {
			Granularity string            `json:"granularity"`
			Points      []json.RawMessage `json:"points"`
		} `json:"data"`
		Flags struct {
			Stale               bool   `json:"stale"`
			FillsWithheldReason string `json:"fills_withheld_reason"`
		} `json:"flags"`
	}
	if json.Unmarshal(r.body.Bytes(), &env) != nil || env.Flags.Stale || env.Flags.FillsWithheldReason != "" ||
		len(env.Data.Points) == 0 || env.Data.Granularity == "" {
		return "", false
	}
	return env.Data.Granularity, true
}
