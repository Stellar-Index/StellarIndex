package v1

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/canonical"
	"github.com/Stellar-Index/StellarIndex/internal/obs"
)

func chartCacheTestPair(t *testing.T, base, quote string) canonical.Pair {
	t.Helper()
	b, err := canonical.ParseAsset(base)
	if err != nil {
		t.Fatal(err)
	}
	q, err := canonical.ParseAsset(quote)
	if err != nil {
		t.Fatal(err)
	}
	return canonical.Pair{Base: b, Quote: q}
}

// TestChartBodyExpiry: a body lives until the next bucket close or window-start step on its grid, one view refresh, or the cap,
// whichever is first.
func TestChartBodyExpiry(t *testing.T) {
	onChain := chartCacheTestPair(t, "native", "fiat:USD")
	fiat := chartCacheTestPair(t, "fiat:EUR", "fiat:USD")
	at := func(hms string) time.Time {
		ts, err := time.Parse(time.RFC3339, "2026-11-30T"+hms+"Z")
		if err != nil {
			t.Fatal(err)
		}
		return ts
	}
	day := 24 * time.Hour
	cases := []struct {
		name   string
		pair   canonical.Pair
		gran   string
		window time.Duration
		twap   bool
		at     string
		want   string
	}{
		{"1m: the minute closes first", onChain, "1m", time.Hour, false, "12:34:56", "12:35:00"},
		{"1m: the 30 s refresh first", onChain, "1m", time.Hour, false, "12:34:10", "12:34:40"},
		{"15m: the 5 min refresh first", onChain, "15m", day, false, "12:34:56", "12:39:56"},
		{"15m: the bucket closes first", onChain, "15m", day, false, "12:43:00", "12:45:00"},
		{"1h: the 15 min refresh first", onChain, "1h", day, false, "12:34:56", "12:49:56"},
		{"1h: the hour closes first", onChain, "1h", day, false, "12:58:00", "13:00:00"},
		{"4h: the cap", onChain, "4h", 30 * day, false, "12:34:56", "12:49:56"},
		{"4h over a 1h window steps hourly", onChain, "4h", time.Hour, false, "12:58:00", "13:00:00"},
		{"1d: the cap", onChain, "1d", 365 * day, false, "12:00:00", "12:15:00"},
		{"1d: midnight first", onChain, "1d", 365 * day, false, "23:55:00", "00:00:00"},
		{"1w on timeframe=all: midnight first", onChain, "1w", 0, false, "23:50:00", "00:00:00"},
		{"twap 1h: the hour closes first", onChain, "1h", day, true, "12:58:00", "13:00:00"},
		{"fiat: the cap, no view refresh", fiat, "1d", 7 * day, false, "12:00:00", "12:15:00"},
		{"fiat: midnight first", fiat, "1d", 7 * day, false, "23:50:00", "00:00:00"},
	}
	for _, tc := range cases {
		want := at(tc.want)
		if tc.want == "00:00:00" {
			want = want.Add(day)
		}
		if got := chartBodyExpiry(at(tc.at), tc.pair, tc.gran, tc.window, tc.twap); !got.Equal(want) {
			t.Errorf("%s: expiry %s, want %s", tc.name, got.Format(time.RFC3339), want.Format(time.RFC3339))
		}
	}
}

// TestChartCacheKey_EveryInputSeparates: each parsed input the series is built from is its own entry.
func TestChartCacheKey_EveryInputSeparates(t *testing.T) {
	xlm := chartCacheTestPair(t, "native", "fiat:USD")
	keys := map[string]string{
		"base":        chartCacheKey(xlm, "24h", "1h", "vwap"),
		"alias":       chartCacheKey(chartCacheTestPair(t, "crypto:XLM", "fiat:USD"), "24h", "1h", "vwap"),
		"quote":       chartCacheKey(chartCacheTestPair(t, "native", "fiat:EUR"), "24h", "1h", "vwap"),
		"orientation": chartCacheKey(chartCacheTestPair(t, "fiat:USD", "native"), "24h", "1h", "vwap"),
		"timeframe":   chartCacheKey(xlm, "1w", "1h", "vwap"),
		"granularity": chartCacheKey(xlm, "24h", "15m", "vwap"),
		"price_type":  chartCacheKey(xlm, "24h", "1h", "twap"),
	}
	seen := map[string]string{}
	for name, k := range keys {
		if other, dup := seen[k]; dup {
			t.Errorf("%s and %s share the key %q", name, other, k)
		}
		seen[k] = name
	}
}

const chartCacheTestBody = `{"data":{"granularity":"1h","points":[{"t":"2026-11-30T11:00:00Z","p":"0.25"}]},"as_of":"2026-11-30T12:58:00Z","flags":{"stale":false}}` + "\n"

// chartCacheFixture drives serveChartCached on a fake clock over a build that counts its runs.
type chartCacheFixture struct {
	s      *Server
	c      *chartResponseCache
	runs   atomic.Int32
	mu     sync.Mutex
	clock  time.Time
	answer func(w http.ResponseWriter)
}

func newChartCacheFixture(t *testing.T) *chartCacheFixture {
	t.Helper()
	at, _ := time.Parse(time.RFC3339, "2026-11-30T12:58:00Z")
	f := &chartCacheFixture{s: &Server{}, c: newChartResponseCache(), clock: at}
	f.c.now = func() time.Time { f.mu.Lock(); defer f.mu.Unlock(); return f.clock }
	return f
}

func (f *chartCacheFixture) serve(r *http.Request) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	pair := canonical.Pair{Base: canonical.NativeAsset(), Quote: defaultPriceQuote}
	expiry := func(at time.Time, gran string) time.Time { return chartBodyExpiry(at, pair, gran, 24*time.Hour, false) }
	f.s.serveChartCached(rec, r, f.c, chartCacheKey(pair, "24h", "1h", "vwap"), expiry, func(w http.ResponseWriter) {
		f.runs.Add(1)
		if f.answer != nil {
			f.answer(w)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(chartCacheTestBody))
	})
	return rec
}

func (f *chartCacheFixture) get() *httptest.ResponseRecorder {
	return f.serve(httptest.NewRequest(http.MethodGet, "/v1/chart?asset=native&timeframe=24h&granularity=1h", nil))
}

func (f *chartCacheFixture) set(at string) {
	ts, _ := time.Parse(time.RFC3339, "2026-11-30T"+at+"Z")
	f.mu.Lock()
	defer f.mu.Unlock()
	f.clock = ts
}

// TestChartCache_LivesUntilTheBucketCloses: an hourly series built at 12:58 is replayed byte for byte (as_of included) through
// 12:59:59 and rebuilt at 13:00, when the next hourly bucket closes.
func TestChartCache_LivesUntilTheBucketCloses(t *testing.T) {
	f := newChartCacheFixture(t)
	f.get()
	f.set("12:59:59")
	got := f.get()
	if got.Body.String() != chartCacheTestBody || got.Header().Get("X-Stellarindex-Cache") != "HIT" || f.runs.Load() != 1 {
		t.Fatalf("before the close: runs %d cache=%q body %q, want the first build replayed", f.runs.Load(), got.Header().Get("X-Stellarindex-Cache"), got.Body.String())
	}
	f.set("13:00:00")
	if got := f.get(); got.Header().Get("X-Stellarindex-Cache") == "HIT" || f.runs.Load() != 2 {
		t.Errorf("at the close: runs %d, want a rebuild", f.runs.Load())
	}
}

// TestChartCache_OnlyCleanSeriesStored: an error, a degraded (no-store), stale, withheld or empty series is never replayed.
func TestChartCache_OnlyCleanSeriesStored(t *testing.T) {
	jsonBody := func(body string, cacheControl string) func(w http.ResponseWriter) {
		return func(w http.ResponseWriter) {
			w.Header().Set("Content-Type", "application/json")
			if cacheControl != "" {
				w.Header().Set("Cache-Control", cacheControl)
			}
			_, _ = w.Write([]byte(body))
		}
	}
	cases := map[string]func(w http.ResponseWriter){
		"503 timeout": func(w http.ResponseWriter) {
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(http.StatusServiceUnavailable)
		},
		"422 withheld": func(w http.ResponseWriter) { w.WriteHeader(http.StatusUnprocessableEntity) },
		"degraded":     jsonBody(chartCacheTestBody, "no-store"),
		"stale":        jsonBody(`{"data":{"granularity":"1h","points":[{"t":"x"}]},"flags":{"stale":true}}`, ""),
		"withheld":     jsonBody(`{"data":{"granularity":"1h","points":[{"t":"x"}]},"flags":{"fills_withheld_reason":"source_excluded"}}`, ""),
		"empty":        jsonBody(`{"data":{"granularity":"1h","points":[]},"flags":{}}`, ""),
	}
	for name, answer := range cases {
		f := newChartCacheFixture(t)
		f.answer = answer
		f.get()
		if got := f.get(); got.Header().Get("X-Stellarindex-Cache") == "HIT" || f.runs.Load() != 2 {
			t.Errorf("%s: replayed (runs %d), want every read built", name, f.runs.Load())
		}
	}
}

// TestChartCache_ConcurrentMissesBuildOnce: identical reads arriving during a build wait for it and replay its body.
func TestChartCache_ConcurrentMissesBuildOnce(t *testing.T) {
	f := newChartCacheFixture(t)
	entered, release := make(chan struct{}), make(chan struct{})
	f.answer = func(w http.ResponseWriter) {
		close(entered)
		<-release
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(chartCacheTestBody))
	}
	const n = 8
	results := make([]*httptest.ResponseRecorder, n)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); results[0] = f.get() }()
	<-entered
	for i := 1; i < n; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); results[i] = f.get() }()
	}
	time.Sleep(50 * time.Millisecond)
	close(release)
	wg.Wait()
	if got := f.runs.Load(); got != 1 {
		t.Errorf("built %d times for %d concurrent identical reads, want 1", got, n)
	}
	for i, r := range results {
		if r.Code != http.StatusOK || r.Body.String() != chartCacheTestBody {
			t.Errorf("read %d: %d %q, want the leader's body", i, r.Code, r.Body.String())
		}
	}
}

// TestChartCache_AbandonedBuildNotStored: a build whose caller went away may have cut its reads short.
func TestChartCache_AbandonedBuildNotStored(t *testing.T) {
	f := newChartCacheFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	f.answer = func(w http.ResponseWriter) {
		cancel()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(chartCacheTestBody))
	}
	f.serve(httptest.NewRequestWithContext(ctx, http.MethodGet, "/v1/chart?asset=native", nil))
	f.answer = nil
	if got := f.get(); got.Header().Get("X-Stellarindex-Cache") == "HIT" || f.runs.Load() != 2 {
		t.Errorf("replayed an abandoned build (runs %d)", f.runs.Load())
	}
}

// TestChartCache_BypassedUnderExclusions: with a source exclusion to judge nothing is stored or replayed.
func TestChartCache_BypassedUnderExclusions(t *testing.T) {
	f := newChartCacheFixture(t)
	f.s.Exclusions = rtExclusions(time.Now(), "native")
	f.get()
	if got := f.get(); got.Header().Get("X-Stellarindex-Cache") == "HIT" || f.runs.Load() != 2 {
		t.Errorf("replayed under a non-empty exclusion set (runs %d)", f.runs.Load())
	}
}

// TestChartCache_PrewarmRebuilds: the loopback prewarm always builds and re-stores, so its cadence bounds an entry's age.
func TestChartCache_PrewarmRebuilds(t *testing.T) {
	f := newChartCacheFixture(t)
	f.get()
	req := httptest.NewRequest(http.MethodGet, "/v1/chart?asset=native", nil)
	req.Header.Set("User-Agent", "stellarindex-prewarm/1")
	req.RemoteAddr = "127.0.0.1:1234"
	if !obs.IsSyntheticRequest(req) {
		t.Fatal("fixture request is not the loopback prewarm")
	}
	f.serve(req)
	if got := f.runs.Load(); got != 2 {
		t.Errorf("prewarm built %d times in all, want a rebuild over the live entry", got)
	}
	if got := f.get(); got.Header().Get("X-Stellarindex-Cache") != "HIT" || f.runs.Load() != 2 {
		t.Errorf("the prewarm's build was not stored (runs %d)", f.runs.Load())
	}
}
