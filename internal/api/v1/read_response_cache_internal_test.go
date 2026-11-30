package v1

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const readCacheCleanBody = `{"data":{"points":[]},"as_of":"2026-01-01T00:00:00Z","flags":{"stale":false}}` + "\n"

// readCacheFixture is a cachedRead over a handler that counts its runs and answers what answer says, on a fake clock.
type readCacheFixture struct {
	s     *Server
	c     *readResponseCache
	h     http.HandlerFunc
	runs  atomic.Int32
	clock time.Time
	mu    sync.Mutex
	// answer writes the handler's response; nil writes a clean 200.
	answer func(w http.ResponseWriter)
}

func newReadCacheFixture() *readCacheFixture {
	f := &readCacheFixture{s: &Server{}, clock: time.Unix(1_700_000_000, 0)}
	f.c = newReadResponseCache(readResponseCacheTTL)
	f.c.now = func() time.Time { f.mu.Lock(); defer f.mu.Unlock(); return f.clock }
	f.h = f.s.cachedRead(f.c, "chart", func(w http.ResponseWriter, _ *http.Request) {
		f.runs.Add(1)
		if f.answer != nil {
			f.answer(w)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(readCacheCleanBody))
	})
	return f
}

func (f *readCacheFixture) get(path string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	f.h(rec, httptest.NewRequest(http.MethodGet, path, nil))
	return rec
}

func (f *readCacheFixture) advance(d time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.clock = f.clock.Add(d)
}

// TestReadResponseCache_HitReplaysTheRun: a second identical read within the TTL replays the first run's body byte for byte
// (as_of included) without running the handler; parameter order and the build nonce do not split the entry.
func TestReadResponseCache_HitReplaysTheRun(t *testing.T) {
	f := newReadCacheFixture()
	first := f.get("/v1/chart?asset=native&quote=fiat:USD")
	for _, p := range []string{
		"/v1/chart?asset=native&quote=fiat:USD",
		"/v1/chart?quote=fiat:USD&asset=native",
		"/v1/chart?asset=native&quote=fiat:USD&b=abc123",
	} {
		got := f.get(p)
		if got.Code != http.StatusOK || got.Body.String() != first.Body.String() || got.Header().Get("X-Stellarindex-Cache") != "HIT" {
			t.Errorf("%s: %d %q cache=%q, want the first run's body replayed as a HIT", p, got.Code, got.Body.String(), got.Header().Get("X-Stellarindex-Cache"))
		}
		if got.Header().Get("Content-Type") != "application/json" {
			t.Errorf("%s: Content-Type %q not replayed", p, got.Header().Get("Content-Type"))
		}
	}
	if n := f.runs.Load(); n != 1 {
		t.Errorf("handler ran %d times, want 1", n)
	}
}

// TestReadResponseCache_EveryParameterSeparates: a different value of any parameter that shapes the body, or another route, is
// its own entry.
func TestReadResponseCache_EveryParameterSeparates(t *testing.T) {
	f := newReadCacheFixture()
	paths := []string{
		"/v1/chart?asset=native",
		"/v1/chart?asset=crypto:XLM",
		"/v1/chart?asset=native&quote=fiat:EUR",
		"/v1/chart?asset=native&timeframe=1w",
		"/v1/chart?asset=native&granularity=1h",
		"/v1/chart?asset=native&price_type=twap",
		"/v1/chart?asset=native&include_thin=true",
		"/v1/history?base=native&quote=fiat:USD",
		"/v1/history?base=fiat:USD&quote=native",
		"/v1/history?base=native&quote=fiat:USD&limit=50",
		"/v1/history?base=native&quote=fiat:USD&cursor=abc",
		"/v1/history?base=native&quote=fiat:USD&source=sdex",
		"/v1/history?base=native&quote=fiat:USD&from=2026-01-01T00:00:00Z",
		"/v1/history?base=native&quote=fiat:USD&to=2026-01-02T00:00:00Z",
		"/v1/ohlc?base=native&quote=fiat:USD",
		"/v1/ohlc?base=native&quote=fiat:USD&interval=1h",
		"/v1/ohlc?base=native&quote=fiat:USD&outlier_sigma=3",
	}
	for _, p := range paths {
		if got := f.get(p); got.Header().Get("X-Stellarindex-Cache") == "HIT" {
			t.Errorf("%s replayed another request's entry", p)
		}
	}
	if n := int(f.runs.Load()); n != len(paths) {
		t.Errorf("handler ran %d times for %d distinct requests", n, len(paths))
	}
}

// TestReadResponseCache_OnlyCleanAnswersCached: an error, a degraded (no-store) answer, or one flagged stale, unread or
// withheld is never replayed.
func TestReadResponseCache_OnlyCleanAnswersCached(t *testing.T) {
	cases := map[string]func(w http.ResponseWriter){
		"503": func(w http.ResponseWriter) {
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(http.StatusServiceUnavailable)
		},
		"404": func(w http.ResponseWriter) { w.WriteHeader(http.StatusNotFound) },
		"no-store": func(w http.ResponseWriter) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Cache-Control", "no-store")
			_, _ = w.Write([]byte(readCacheCleanBody))
		},
		"stale": func(w http.ResponseWriter) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":{},"flags":{"stale":true}}`))
		},
		"withheld": func(w http.ResponseWriter) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":{},"flags":{"fills_withheld_reason":"source_excluded"}}`))
		},
		"includes unread": func(w http.ResponseWriter) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":{},"flags":{"includes_unread":["x"]}}`))
		},
	}
	for name, answer := range cases {
		f := newReadCacheFixture()
		f.answer = answer
		f.get("/v1/chart?asset=native")
		if got := f.get("/v1/chart?asset=native"); got.Header().Get("X-Stellarindex-Cache") == "HIT" || f.runs.Load() != 2 {
			t.Errorf("%s: replayed (runs %d), want every request to run the handler", name, f.runs.Load())
		}
	}
}

// TestReadResponseCache_AbandonedRunNotCached: a run whose caller went away may have built over reads it cut short.
func TestReadResponseCache_AbandonedRunNotCached(t *testing.T) {
	f := newReadCacheFixture()
	ctx, cancel := context.WithCancel(context.Background())
	f.answer = func(w http.ResponseWriter) {
		cancel()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(readCacheCleanBody))
	}
	f.h(httptest.NewRecorder(), httptest.NewRequestWithContext(ctx, http.MethodGet, "/v1/chart?asset=native", nil))
	f.answer = nil
	if got := f.get("/v1/chart?asset=native"); got.Header().Get("X-Stellarindex-Cache") == "HIT" || f.runs.Load() != 2 {
		t.Errorf("replayed an abandoned run (runs %d)", f.runs.Load())
	}
}

// TestReadResponseCache_Expires: an entry is replayed until the TTL and rebuilt at it.
func TestReadResponseCache_Expires(t *testing.T) {
	f := newReadCacheFixture()
	f.get("/v1/chart?asset=native")
	f.advance(readResponseCacheTTL - time.Millisecond)
	f.get("/v1/chart?asset=native")
	if n := f.runs.Load(); n != 1 {
		t.Fatalf("handler ran %d times inside the TTL, want 1", n)
	}
	f.advance(time.Millisecond)
	if got := f.get("/v1/chart?asset=native"); got.Header().Get("X-Stellarindex-Cache") == "HIT" || f.runs.Load() != 2 {
		t.Errorf("replayed at the TTL (runs %d), want a rebuild", f.runs.Load())
	}
}

// TestReadResponseCache_ConcurrentMissesRunOnce: identical reads arriving while the first runs wait for it and replay its answer.
func TestReadResponseCache_ConcurrentMissesRunOnce(t *testing.T) {
	f := newReadCacheFixture()
	entered, release := make(chan struct{}), make(chan struct{})
	f.answer = func(w http.ResponseWriter) {
		close(entered)
		<-release
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(readCacheCleanBody))
	}
	const n = 8
	var wg sync.WaitGroup
	results := make([]*httptest.ResponseRecorder, n)
	wg.Add(1)
	go func() { defer wg.Done(); results[0] = f.get("/v1/ohlc?base=native&quote=fiat:USD") }()
	<-entered
	for i := 1; i < n; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); results[i] = f.get("/v1/ohlc?base=native&quote=fiat:USD") }()
	}
	time.Sleep(50 * time.Millisecond)
	close(release)
	wg.Wait()
	if got := f.runs.Load(); got != 1 {
		t.Errorf("handler ran %d times for %d concurrent identical reads, want 1", got, n)
	}
	for i, r := range results {
		if r.Code != http.StatusOK || r.Body.String() != readCacheCleanBody {
			t.Errorf("read %d: %d %q, want the leader's answer", i, r.Code, r.Body.String())
		}
	}
}

// TestReadResponseCache_BypassedUnderExclusions: with a source exclusion to judge, a cached series could carry a bucket it covers,
// so nothing is stored or replayed.
func TestReadResponseCache_BypassedUnderExclusions(t *testing.T) {
	f := newReadCacheFixture()
	f.s.Exclusions = rtExclusions(time.Now(), "native")
	f.get("/v1/chart?asset=native")
	if got := f.get("/v1/chart?asset=native"); got.Header().Get("X-Stellarindex-Cache") == "HIT" || f.runs.Load() != 2 {
		t.Errorf("replayed under a non-empty exclusion set (runs %d)", f.runs.Load())
	}
}
