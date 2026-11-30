package v1

import (
	"bytes"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/api/v1/middleware"
	"github.com/Stellar-Index/StellarIndex/internal/obs"
	"github.com/Stellar-Index/StellarIndex/internal/pricingguard"
)

// readResponseCacheTTL is the life of a cached /v1/chart, /v1/ohlc or /v1/history 200. These routes' shared-cache band is
// s-maxage=5 (middleware.shortBandPolicy), so a body replayed from here is no older than one the CDN may already serve: one
// 5 s ledger of trades for /v1/history and the trailing /v1/ohlc bar, under one closed 1m bucket for /v1/chart. A scam flag
// or an exclusion change reaches a cached body within the same bound.
const readResponseCacheTTL = 5 * time.Second

// readResponseCacheMaxEntries bounds the cache: the key carries client-controlled values (assets, cursors, windows).
const readResponseCacheMaxEntries = 4096

// readResponseMaxBody caps what one entry holds; a larger body is served but not cached.
const readResponseMaxBody = 4 << 20

// buildNonceParam is the explorer build's per-build CDN-bypass query parameter (web/explorer/src/lib/buildFetch.ts). No handler
// reads it, so it is left out of the key, or every build read would miss.
const buildNonceParam = "b"

// readResponseCache caches whole 200 responses of the uncached series reads for [readResponseCacheTTL], keyed by path and every
// query parameter, and collapses concurrent identical misses into one handler run. It caches only a clean answer (200, not
// no-store, not stale, nothing unread or withheld) under an empty source-exclusion set, and serves one only while the set is
// still empty, so the body is the one a fresh run would build. as_of stays that of the run that built it.
type readResponseCache struct {
	ttl     time.Duration
	now     func() time.Time
	mu      sync.Mutex
	entries map[string]*readResponseEntry
}

type readResponseEntry struct {
	// flight is closed when the leader's run ends; ok then reports whether it left a cacheable answer.
	flight   chan struct{}
	ok       bool
	body     []byte
	header   http.Header
	cost     int
	cachedAt time.Time
}

func newReadResponseCache(ttl time.Duration) *readResponseCache {
	return &readResponseCache{ttl: ttl, now: time.Now, entries: map[string]*readResponseEntry{}}
}

func (c *readResponseCache) count(op, result string) {
	obs.APICacheOpsTotal.WithLabelValues("read_response", op, result).Inc()
}

// readResponseKey is the request's path and query without the build nonce; url.Values.Encode sorts the names, so parameter
// order never splits an entry, while every value the handler may read separates one.
func readResponseKey(r *http.Request) string {
	q := r.URL.Query()
	q.Del(buildNonceParam)
	return r.URL.Path + "?" + q.Encode()
}

// claim returns key's fresh entry, the flight to wait on, or a new entry the caller leads.
func (c *readResponseCache) claim(key string) (e *readResponseEntry, leader bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e, ok := c.entries[key]; ok {
		select {
		case <-e.flight:
			if e.ok && c.now().Sub(e.cachedAt) < c.ttl {
				return e, false
			}
		default:
			return e, false
		}
	}
	if _, ok := c.entries[key]; !ok && len(c.entries) >= readResponseCacheMaxEntries {
		c.evictLocked()
	}
	e = &readResponseEntry{flight: make(chan struct{})}
	c.entries[key] = e
	return e, true
}

// settle ends a leader's run: a cacheable answer is stored, anything else is dropped so the next request runs the handler.
func (c *readResponseCache) settle(key string, e *readResponseEntry, rec *readResponseRecorder, cost int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if rec.cacheable() {
		e.ok, e.body, e.header, e.cost, e.cachedAt = true, rec.body.Bytes(), rec.headerDelta(), cost, c.now()
	} else if c.entries[key] == e {
		delete(c.entries, key)
	}
	close(e.flight)
}

// evictLocked drops every expired or failed entry, else the oldest filled one; flights in progress are kept. Caller holds mu.
func (c *readResponseCache) evictLocked() {
	now := c.now()
	oldestKey, oldestAt := "", time.Time{}
	for k, e := range c.entries {
		select {
		case <-e.flight:
		default:
			continue
		}
		if !e.ok || now.Sub(e.cachedAt) >= c.ttl {
			delete(c.entries, k)
			continue
		}
		if oldestKey == "" || e.cachedAt.Before(oldestAt) {
			oldestKey, oldestAt = k, e.cachedAt
		}
	}
	if len(c.entries) >= readResponseCacheMaxEntries && oldestKey != "" {
		delete(c.entries, oldestKey)
		c.count("evict", "evicted")
	}
}

// cachedRead serves next through c (see [readResponseCache]). A replay charges the rate limit the cost its run was priced at.
func (s *Server) cachedRead(c *readResponseCache, op string, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if c == nil || c.ttl <= 0 || !s.exclusionsEmpty(r) {
			next(w, r)
			return
		}
		key := readResponseKey(r)
		e, leader := c.claim(key)
		if leader {
			c.count(op, "miss")
			rec := newReadResponseRecorder(w)
			defer func() { c.settle(key, e, rec, middleware.ChargedCost(r)) }()
			next(rec, r)
			// A run its caller abandoned may have built over reads it cut short.
			if r.Context().Err() != nil || !s.exclusionsEmpty(r) {
				rec.uncacheable = true
			}
			return
		}
		select {
		case <-e.flight:
		case <-r.Context().Done():
			next(w, r)
			return
		}
		if !e.ok {
			next(w, r)
			return
		}
		c.count(op, "hit")
		if !middleware.ChargeRateLimit(w, r, e.cost) {
			return
		}
		for k, v := range e.header {
			w.Header()[k] = slices.Clone(v)
		}
		w.Header().Set("X-Stellarindex-Cache", "HIT")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(e.body)
	}
}

// exclusionsEmpty reports a readable, empty source-exclusion set: with one to judge, a cached series could carry a bucket a
// newly added exclusion covers.
func (s *Server) exclusionsEmpty(r *http.Request) bool {
	_, judge, v := s.exclusionSnapshot(r.Context())
	return !judge && v == pricingguard.NotWithheld
}

// readResponseRecorder passes a response through to the client while keeping its status, body and the headers the handler set.
type readResponseRecorder struct {
	http.ResponseWriter
	before      http.Header
	status      int
	body        bytes.Buffer
	uncacheable bool
}

func newReadResponseRecorder(w http.ResponseWriter) *readResponseRecorder {
	return &readResponseRecorder{ResponseWriter: w, before: w.Header().Clone()}
}

func (r *readResponseRecorder) WriteHeader(code int) {
	if r.status == 0 {
		r.status = code
	}
	r.ResponseWriter.WriteHeader(code)
}

func (r *readResponseRecorder) Write(p []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	if r.body.Len()+len(p) > readResponseMaxBody {
		r.uncacheable = true
	} else if !r.uncacheable {
		r.body.Write(p)
	}
	return r.ResponseWriter.Write(p)
}

// Unwrap lets obs.MarkResponseFlags and http.ResponseController reach the writer below.
func (r *readResponseRecorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

// cacheable reports a clean answer: a 200 JSON body not marked no-store (how a degraded answer is marked) whose flags carry no
// stale, unread or withheld marker.
func (r *readResponseRecorder) cacheable() bool {
	h := r.Header()
	if r.uncacheable || r.status != http.StatusOK || !strings.HasPrefix(h.Get("Content-Type"), "application/json") ||
		strings.Contains(h.Get("Cache-Control"), "no-store") {
		return false
	}
	var env struct {
		Unread []string `json:"unread"`
		Stale  []string `json:"stale"`
		Flags  struct {
			Stale               bool     `json:"stale"`
			IncludesUnread      []string `json:"includes_unread"`
			FillsWithheldReason string   `json:"fills_withheld_reason"`
		} `json:"flags"`
	}
	if json.Unmarshal(r.body.Bytes(), &env) != nil {
		return false
	}
	return !env.Flags.Stale && len(env.Flags.IncludesUnread) == 0 && env.Flags.FillsWithheldReason == "" &&
		len(env.Unread) == 0 && len(env.Stale) == 0
}

// headerDelta is the headers the handler set or changed, less the rate limiter's, which a replay sets for its own request.
func (r *readResponseRecorder) headerDelta() http.Header {
	out := http.Header{}
	for k, v := range r.Header() {
		if strings.HasPrefix(k, "X-Ratelimit-") || k == "Retry-After" || slices.Equal(r.before[k], v) {
			continue
		}
		out[k] = slices.Clone(v)
	}
	return out
}
