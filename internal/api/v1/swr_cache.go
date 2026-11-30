package v1

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/api/swrverdict"
	"github.com/Stellar-Index/StellarIndex/internal/obs"
)

// swrCache is a keyed TTL cache with single-flight fills and stale-while-revalidate: once a key has filled, an expired value is
// served (dated by its fill time) while one detached fill replaces it, and a failed refresh keeps the old value. A served value
// is flagged stale per [swrverdict.Stale]: its refresh failed, or it is older than ttl+min(ttl, cacheFillBudget).
type swrCache[V any] struct {
	logger     *slog.Logger // sinks a failed refresh and a panic recovered in a detached fill
	cache      string       // APICacheOpsTotal cache label
	fillName   string
	ttl        time.Duration
	ttlOf      func(V) time.Duration // per-value TTL; nil = ttl
	maxEntries int                   // 0 = unbounded; set it whenever keys carry client-controlled parts
	now        func() time.Time

	mu      sync.Mutex
	entries map[string]*swrEntry[V]
}

type swrEntry[V any] struct {
	at     time.Time
	flight chan struct{}
	val    V
	// err is set before close(flight) on a failed cold fill; waiters hold the same entry, so they read it after it is deleted.
	err error
	// refreshFailed: the latest refresh of a filled value failed, so val is a last-good copy until one succeeds.
	refreshFailed bool
	flightAt      time.Time
}

func newSWRCache[V any](logger *slog.Logger, cache, fillName string, ttl time.Duration, maxEntries int) *swrCache[V] {
	if logger == nil {
		logger = slog.Default()
	}
	return &swrCache[V]{
		logger: logger, cache: cache, fillName: fillName, ttl: ttl, maxEntries: maxEntries, now: time.Now,
		entries: map[string]*swrEntry[V]{},
	}
}

// withTTLOf sets a per-value TTL, so a value worth refreshing sooner does not live the full ttl.
func (c *swrCache[V]) withTTLOf(f func(V) time.Duration) *swrCache[V] {
	c.ttlOf = f
	return c
}

func (c *swrCache[V]) entryTTL(v V) time.Duration {
	if c.ttlOf == nil {
		return c.ttl
	}
	return c.ttlOf(v)
}

func (c *swrCache[V]) count(op, result string) {
	obs.APICacheOpsTotal.WithLabelValues(c.cache, op, result).Inc()
}

// get returns key's value, its fill time and whether it is a last-good copy per [swrverdict.Stale]. Only a key with no successful fill makes the caller wait,
// and then only on the fill or its own ctx: fills run detached (runDetachedFill), so one caller's abort cannot fail the others.
func (c *swrCache[V]) get(ctx context.Context, op, key string, upstream func(context.Context) (V, error)) (V, time.Time, bool, error) {
	var zero V
	r := c.lookup(op, key, upstream)
	if r.entry == nil {
		if r.refresh != nil && awaitsRefresh(ctx) {
			return c.awaitRefresh(ctx, r)
		}
		return r.val, r.at, r.stale, nil
	}
	select {
	case <-r.flight:
		c.mu.Lock()
		val, at, err := r.entry.val, r.entry.at, r.entry.err
		c.mu.Unlock()
		if err != nil {
			if !r.leader {
				c.count(op, "miss")
			}
			return zero, time.Time{}, false, err
		}
		if !r.leader {
			c.count(op, "hit")
		}
		return val, at, false, nil
	case <-ctx.Done():
		return zero, time.Time{}, false, ctx.Err()
	}
}

type awaitRefreshKey struct{}

// withAwaitRefresh marks ctx's reads as having no latency constraint (the self-prewarm): an expired value is refreshed before
// it is returned, so the render they build, and cache, does not carry a value that a read cadence above the bound aged past it.
func withAwaitRefresh(ctx context.Context) context.Context {
	return context.WithValue(ctx, awaitRefreshKey{}, true)
}

func awaitsRefresh(ctx context.Context) bool {
	v, _ := ctx.Value(awaitRefreshKey{}).(bool)
	return v
}

// awaitRefresh waits for r's refresh (or ctx) and returns the entry as it then stands, judged per [swrverdict.Stale]: refreshed
// it is clean; a failed refresh, or one ctx gave up on past the bound, is still flagged.
func (c *swrCache[V]) awaitRefresh(ctx context.Context, r lookupResult[V]) (V, time.Time, bool, error) {
	select {
	case <-r.flight:
	case <-ctx.Done():
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	e := r.refresh
	return e.val, e.at, swrverdict.Stale(c.now().Sub(e.at), c.entryTTL(e.val), cacheFillBudget, e.refreshFailed), nil
}

// refresh is get for the self-prewarm: a filled key is rebuilt now, fresh or not, and waited for, so the prewarm's cadence
// rather than reader traffic bounds the value's age. A key not yet filled is filled as get fills it.
func (c *swrCache[V]) refresh(ctx context.Context, op, key string, upstream func(context.Context) (V, error)) (V, time.Time, bool, error) {
	c.mu.Lock()
	e, ok := c.entries[key]
	if !ok || e.at.IsZero() {
		c.mu.Unlock()
		return c.get(ctx, op, key, upstream)
	}
	if e.flight == nil {
		e.flight, e.flightAt = make(chan struct{}), c.now()
		//nolint:gosec,contextcheck // G118 / contextcheck: intentional detached fill — see runDetachedFill.
		go runDetachedFill(c.logger, c.fillName, cacheFillBudget, e.flight, upstream, c.settle(op, key, e))
	}
	r := lookupResult[V]{refresh: e, flight: e.flight}
	c.mu.Unlock()
	return c.awaitRefresh(ctx, r)
}

// peek is get without the wait: where get would block on a first fill (starting it if none is in flight), peek reports a miss.
func (c *swrCache[V]) peek(op, key string, upstream func(context.Context) (V, error)) (V, time.Time, bool, bool) {
	r := c.lookup(op, key, upstream)
	if r.entry != nil {
		var zero V
		return zero, time.Time{}, false, false
	}
	return r.val, r.at, r.stale, true
}

// filled reports whether key holds a value (fresh or stale), without starting a fill.
func (c *swrCache[V]) filled(key string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[key]
	return ok && !e.at.IsZero()
}

// lastGood names why key's value is a last-good copy ([lastGoodCause]), "" when it is not or key holds no value.
func (c *swrCache[V]) lastGood(key string, budget time.Duration) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[key]
	if !ok || e.at.IsZero() {
		return ""
	}
	return lastGoodCause(e.refreshFailed, e.flight != nil, c.now().Sub(e.flightAt), budget)
}

// lastGoodCause names why a filled cache entry is a last-good copy, "" when it is not: its latest refresh failed, or the refresh
// in flight has run past budget. A value merely past its TTL is not: an idle key refreshes on demand, so expiry alone says
// nothing about whether its refreshes work.
func lastGoodCause(refreshFailed, inFlight bool, flightAge, budget time.Duration) string {
	switch {
	case refreshFailed:
		return obs.DegradedRefreshFailed
	case inFlight && flightAge >= budget:
		return obs.DegradedRefreshOverrun
	}
	return ""
}

// lookupResult is a filled value (entry nil) or the cold-fill entry to wait on. An expired value also carries its entry in
// refresh and that refresh's flight.
type lookupResult[V any] struct {
	val     V
	at      time.Time
	stale   bool
	entry   *swrEntry[V]
	flight  chan struct{}
	leader  bool
	refresh *swrEntry[V]
}

// lookup is get's locked step: a fresh or stale value returns at once (a stale one starts at most one refresh); otherwise it joins
// the first fill in flight or starts it.
func (c *swrCache[V]) lookup(op, key string, upstream func(context.Context) (V, error)) lookupResult[V] {
	c.mu.Lock()
	e, ok := c.entries[key]

	if ok && e.flight == nil && c.now().Sub(e.at) < c.entryTTL(e.val) {
		out, at := e.val, e.at
		c.mu.Unlock()
		c.count(op, "hit")
		return lookupResult[V]{val: out, at: at}
	}

	if ok && !e.at.IsZero() {
		out, at := e.val, e.at
		if e.flight == nil {
			e.flight, e.flightAt = make(chan struct{}), c.now()
			//nolint:gosec,contextcheck // G118 / contextcheck: intentional detached fill — see runDetachedFill.
			go runDetachedFill(c.logger, c.fillName, cacheFillBudget, e.flight, upstream, c.settle(op, key, e))
		}
		stale := swrverdict.Stale(c.now().Sub(e.at), c.entryTTL(e.val), cacheFillBudget, e.refreshFailed)
		flight := e.flight
		c.mu.Unlock()
		c.count(op, "stale")
		return lookupResult[V]{val: out, at: at, stale: stale, refresh: e, flight: flight}
	}

	entry, leader := e, false
	if !ok || e.flight == nil {
		c.evictOldest(op)
		entry, leader = &swrEntry[V]{flight: make(chan struct{})}, true
		c.entries[key] = entry
		//nolint:gosec,contextcheck // G118 / contextcheck: intentional detached fill — see runDetachedFill.
		go runDetachedFill(c.logger, c.fillName, cacheFillBudget, entry.flight, upstream, c.settle(op, key, entry))
	}
	ch := entry.flight
	c.mu.Unlock()
	if leader {
		c.count(op, "miss")
	}
	return lookupResult[V]{entry: entry, flight: ch, leader: leader}
}

// settle applies a fill: cache on success; a failed refresh keeps the old value, a failed cold fill hands err to its waiters and
// drops the entry, so errors are never cached.
func (c *swrCache[V]) settle(op, key string, entry *swrEntry[V]) func(V, error) {
	return func(val V, err error) {
		c.mu.Lock()
		defer c.mu.Unlock()
		if err != nil {
			if !entry.at.IsZero() {
				entry.flight, entry.refreshFailed = nil, true
				c.count(op, "refresh_error")
				c.logger.Warn("cache refresh failed; serving stale value", "cache", c.cache, "op", op, "key", key, "err", err)
				return
			}
			entry.err = err
			if c.entries[key] == entry {
				delete(c.entries, key)
			}
			return
		}
		entry.at = c.now()
		entry.val = val
		entry.flight, entry.refreshFailed = nil, false
	}
}

// evictOldest drops the oldest-filled entry at capacity; caller holds mu. Cold fills in flight are never evicted (waiters orphaned).
func (c *swrCache[V]) evictOldest(op string) {
	if c.maxEntries <= 0 || len(c.entries) < c.maxEntries {
		return
	}
	var oldestKey string
	var oldestAt time.Time
	for k, e := range c.entries {
		if e.at.IsZero() {
			continue
		}
		if oldestKey == "" || e.at.Before(oldestAt) {
			oldestKey, oldestAt = k, e.at
		}
	}
	if oldestKey != "" {
		delete(c.entries, oldestKey)
		c.count(op, "evicted")
	}
}
