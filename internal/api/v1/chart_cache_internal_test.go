package v1

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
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
	return f.serveKey(r, chartCacheKey(canonical.Pair{Base: canonical.NativeAsset(), Quote: defaultPriceQuote}, "24h", "1h", "vwap"))
}

func (f *chartCacheFixture) serveKey(r *http.Request, key string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	pair := canonical.Pair{Base: canonical.NativeAsset(), Quote: defaultPriceQuote}
	expiry := func(at time.Time, gran string) time.Time { return chartBodyExpiry(at, pair, gran, 24*time.Hour, false) }
	f.s.serveChartCached(rec, r, f.c, key, expiry, func(w http.ResponseWriter, _ *http.Request) {
		f.runs.Add(1)
		f.mu.Lock()
		answer := f.answer
		f.mu.Unlock()
		if answer != nil {
			answer(w)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(chartCacheTestBody))
	})
	return rec
}

func (f *chartCacheFixture) setAnswer(answer func(w http.ResponseWriter)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.answer = answer
}

// eventually polls cond for up to 5 s; background rebuilds settle on their own goroutine.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !cond(); {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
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
// 12:59:59; at 13:00, when the next hourly bucket closes, it is replayed marked STALE while one rebuild runs behind it.
func TestChartCache_LivesUntilTheBucketCloses(t *testing.T) {
	f := newChartCacheFixture(t)
	f.get()
	stale := f.entry(chartCacheTestKey)
	f.set("12:59:59")
	got := f.get()
	if got.Body.String() != chartCacheTestBody || got.Header().Get("X-Stellarindex-Cache") != "HIT" || f.runs.Load() != 1 {
		t.Fatalf("before the close: runs %d cache=%q body %q, want the first build replayed", f.runs.Load(), got.Header().Get("X-Stellarindex-Cache"), got.Body.String())
	}
	f.set("13:00:00")
	if got := f.get(); got.Header().Get("X-Stellarindex-Cache") != "STALE" {
		t.Errorf("at the close: cache=%q, want the prior body marked STALE", got.Header().Get("X-Stellarindex-Cache"))
	}
	eventually(t, "the rebuild behind the close", func() bool { return f.refreshDone(stale) })
	if got := f.runs.Load(); got != 2 {
		t.Errorf("%d builds, want the first and one rebuild", got)
	}
}

const chartCacheRebuiltBody = `{"data":{"granularity":"1h","points":[{"t":"2026-11-30T12:00:00Z","p":"0.26"}]},"flags":{}}`

// TestChartCache_GraceReplaysWhileOneRebuildRuns: past the close, every reader gets the prior body at once while a single
// rebuild runs; once it lands, readers get the new body as a HIT.
func TestChartCache_GraceReplaysWhileOneRebuildRuns(t *testing.T) {
	f := newChartCacheFixture(t)
	f.get()
	f.set("13:00:10")
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	f.setAnswer(func(w http.ResponseWriter) {
		once.Do(func() { close(entered) })
		<-release
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(chartCacheRebuiltBody))
	})
	var wg sync.WaitGroup
	for range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if got := f.get(); got.Body.String() != chartCacheTestBody || got.Header().Get("X-Stellarindex-Cache") != "STALE" {
				t.Errorf("in the grace: cache=%q body %q, want the prior body", got.Header().Get("X-Stellarindex-Cache"), got.Body.String())
			}
		}()
	}
	wg.Wait() // every reader answered while the rebuild is held
	<-entered
	if got := f.runs.Load(); got != 2 {
		t.Errorf("%d builds for 20 readers in the grace, want one rebuild", got)
	}
	close(release)
	eventually(t, "the rebuilt body", func() bool { return f.get().Body.String() == chartCacheRebuiltBody })
	if got := f.get(); got.Header().Get("X-Stellarindex-Cache") != "HIT" || f.runs.Load() != 2 {
		t.Errorf("after the rebuild: cache=%q runs %d, want a HIT of the one rebuild", got.Header().Get("X-Stellarindex-Cache"), f.runs.Load())
	}
}

// chartCacheEntryState reads key's entry under the cache lock.
func (f *chartCacheFixture) entryState(key string) (body string, refreshing bool) {
	f.c.mu.Lock()
	defer f.c.mu.Unlock()
	if e, ok := f.c.entries[key]; ok {
		return string(e.body), e.refreshing
	}
	return "", false
}

// entry returns key's entry, nil when there is none.
func (f *chartCacheFixture) entry(key string) *chartCacheEntry {
	f.c.mu.Lock()
	defer f.c.mu.Unlock()
	return f.c.entries[key]
}

// refreshDone reports that the rebuild behind stale has ended: its refreshing marker is released only after the rebuild
// settled its body into the cache, so a read after it sees what the rebuild stored.
func (f *chartCacheFixture) refreshDone(stale *chartCacheEntry) bool {
	f.c.mu.Lock()
	defer f.c.mu.Unlock()
	return !stale.refreshing
}

var chartCacheTestKey = chartCacheKey(canonical.Pair{Base: canonical.NativeAsset(), Quote: defaultPriceQuote}, "24h", "1h", "vwap")

// TestChartCache_FailedRebuildKeepsTheBodyUntilGraceEnds: a rebuild that fails leaves the prior body replayed, the next reader
// in the grace starts another, and past the grace a reader builds inline and gets the failure.
func TestChartCache_FailedRebuildKeepsTheBodyUntilGraceEnds(t *testing.T) {
	f := newChartCacheFixture(t)
	f.get()
	f.set("13:00:10")
	f.setAnswer(func(w http.ResponseWriter) { w.WriteHeader(http.StatusServiceUnavailable) })
	f.get()
	eventually(t, "the failed rebuild", func() bool { _, r := f.entryState(chartCacheTestKey); return f.runs.Load() == 2 && !r })
	if got := f.get(); got.Body.String() != chartCacheTestBody || got.Header().Get("X-Stellarindex-Cache") != "STALE" {
		t.Errorf("after a failed rebuild: cache=%q, want the prior body", got.Header().Get("X-Stellarindex-Cache"))
	}
	eventually(t, "the retried rebuild", func() bool { _, r := f.entryState(chartCacheTestKey); return f.runs.Load() == 3 && !r })
	f.set("13:01:00")
	if got := f.get(); got.Code != http.StatusServiceUnavailable || got.Header().Get("X-Stellarindex-Cache") != "" {
		t.Errorf("past the grace: %d cache=%q, want the inline build's 503", got.Code, got.Header().Get("X-Stellarindex-Cache"))
	}
}

// TestChartCache_PanickingRebuildReleasesItsSlot: a rebuild that panics frees its slot and its refreshing marker, so the
// process survives and the next reader in the grace rebuilds.
func TestChartCache_PanickingRebuildReleasesItsSlot(t *testing.T) {
	f := newChartCacheFixture(t)
	f.s.logger = slog.New(slog.DiscardHandler)
	f.get()
	f.set("13:00:10")
	f.setAnswer(func(http.ResponseWriter) { panic("boom") })
	f.get()
	eventually(t, "the panicked rebuild to unwind", func() bool {
		_, r := f.entryState(chartCacheTestKey)
		return f.runs.Load() == 2 && !r && len(f.c.slots) == 0
	})
	f.setAnswer(nil)
	if got := f.get(); got.Header().Get("X-Stellarindex-Cache") != "STALE" {
		t.Errorf("after the panic: cache=%q, want the prior body", got.Header().Get("X-Stellarindex-Cache"))
	}
	stale := f.entry(chartCacheTestKey)
	eventually(t, "a rebuild after the panic", func() bool { return f.refreshDone(stale) })
	if got := f.runs.Load(); got != 3 {
		t.Errorf("%d builds, want a rebuild after the panic", got)
	}
}

// TestChartCache_PrewarmInTheGraceRebuildsInline: a prewarm landing in the grace rebuilds itself and serves the new body,
// which readers then hit.
func TestChartCache_PrewarmInTheGraceRebuildsInline(t *testing.T) {
	f := newChartCacheFixture(t)
	f.get()
	f.set("13:00:10")
	f.setAnswer(func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(chartCacheRebuiltBody))
	})
	if got := f.serve(chartCachePrewarmRequest(t)); got.Body.String() != chartCacheRebuiltBody || f.runs.Load() != 2 {
		t.Fatalf("prewarm in the grace: runs %d body %q, want its own rebuild", f.runs.Load(), got.Body.String())
	}
	if got := f.get(); got.Body.String() != chartCacheRebuiltBody || got.Header().Get("X-Stellarindex-Cache") != "HIT" {
		t.Errorf("after the prewarm: cache=%q body %q, want a HIT of its rebuild", got.Header().Get("X-Stellarindex-Cache"), got.Body.String())
	}
}

// TestChartCache_ExclusionInTheGraceStopsTheReplay: once a source exclusion is set, the stale body is not replayed.
func TestChartCache_ExclusionInTheGraceStopsTheReplay(t *testing.T) {
	f := newChartCacheFixture(t)
	f.get()
	f.set("13:00:10")
	f.s.Exclusions = rtExclusions(time.Now(), "native")
	if got := f.get(); got.Header().Get("X-Stellarindex-Cache") != "" || f.runs.Load() != 2 {
		t.Errorf("under an exclusion in the grace: cache=%q runs %d, want a build", got.Header().Get("X-Stellarindex-Cache"), f.runs.Load())
	}
}

// TestChartCache_GoneClientBuildsNothing: a reader whose client left while it waited for a slot does not build.
func TestChartCache_GoneClientBuildsNothing(t *testing.T) {
	f := newChartCacheFixture(t)
	for range chartRebuildSlots {
		f.c.slots <- struct{}{}
	}
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(20*time.Millisecond, cancel)
	f.serve(httptest.NewRequestWithContext(ctx, http.MethodGet, "/v1/chart?asset=native", nil))
	if got := f.runs.Load(); got != 0 {
		t.Errorf("built %d times for a gone client, want none", got)
	}
}

// TestChartCache_GraceBounded: the grace ends [chartCacheGrace] after expiry, and never runs past [chartCacheCap] from the build.
func TestChartCache_GraceBounded(t *testing.T) {
	f := newChartCacheFixture(t)
	f.get() // built 12:58, expires 13:00
	f.set("13:01:00")
	if got := f.get(); got.Header().Get("X-Stellarindex-Cache") != "" || f.runs.Load() != 2 {
		t.Errorf("a grace past expiry: cache=%q runs %d, want an inline rebuild", got.Header().Get("X-Stellarindex-Cache"), f.runs.Load())
	}

	f = newChartCacheFixture(t)
	f.set("12:44:30")
	f.get() // the 15-minute refresh bound ends it at 12:59:30, where the cap also ends any grace
	f.set("12:59:40")
	if got := f.get(); got.Header().Get("X-Stellarindex-Cache") != "" || f.runs.Load() != 2 {
		t.Errorf("past the cap: cache=%q runs %d, want an inline rebuild", got.Header().Get("X-Stellarindex-Cache"), f.runs.Load())
	}
}

// TestChartCache_BoundaryCapsRebuilds: when every entry closes at once, readers on all keys answer from the prior bodies and
// at most [chartRebuildSlots] rebuilds run at a time; afterwards each key holds its own rebuilt body.
func TestChartCache_BoundaryCapsRebuilds(t *testing.T) {
	f := newChartCacheFixture(t)
	const keys, readers = 40, 3
	key := func(i int) string { return fmt.Sprintf("k%d", i) }
	var active, peak atomic.Int32
	f.setAnswer(func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(chartCacheTestBody))
	})
	stale := make([]*chartCacheEntry, keys)
	for i := range keys {
		f.serveKey(httptest.NewRequest(http.MethodGet, "/v1/chart", nil), key(i))
		stale[i] = f.entry(key(i))
	}
	f.set("13:00:05")
	f.setAnswer(func(w http.ResponseWriter) {
		n := active.Add(1)
		for p := peak.Load(); n > p && !peak.CompareAndSwap(p, n); p = peak.Load() {
		}
		time.Sleep(5 * time.Millisecond)
		active.Add(-1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":{"granularity":"1h","points":[{"t":"x"}]},"flags":{}}`))
	})
	var wg sync.WaitGroup
	for i := range keys {
		for range readers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				got := f.serveKey(httptest.NewRequest(http.MethodGet, "/v1/chart", nil), key(i))
				// A reader after its key's rebuild landed gets the new body; none builds inline.
				if c := got.Header().Get("X-Stellarindex-Cache"); c != "STALE" && c != "HIT" {
					t.Errorf("%s at the close: cache=%q, want a replay", key(i), c)
				}
			}()
		}
	}
	wg.Wait()
	// Every key's first reader started its rebuild; wait for each to have stored its body, not merely to have run.
	eventually(t, "every key's rebuild settled", func() bool {
		for _, e := range stale {
			if !f.refreshDone(e) {
				return false
			}
		}
		return true
	})
	if got := f.runs.Load(); got != 2*keys {
		t.Errorf("%d builds, want %d: one per key and one rebuild each", got, 2*keys)
	}
	if p := peak.Load(); p > chartRebuildSlots {
		t.Errorf("%d rebuilds in flight at once, want at most %d", p, chartRebuildSlots)
	}
	for i := range keys {
		if got := f.serveKey(httptest.NewRequest(http.MethodGet, "/v1/chart", nil), key(i)); got.Header().Get("X-Stellarindex-Cache") != "HIT" ||
			!strings.Contains(got.Body.String(), `"points":[{"t":"x"}]`) {
			t.Errorf("%s after the rebuild: cache=%q body %q, want its rebuilt body", key(i), got.Header().Get("X-Stellarindex-Cache"), got.Body.String())
		}
	}
}

// TestChartCache_ColdMissWaitsBoundedForASlot: a reader with no body to replay builds inline through the slots, and when every
// slot is busy it waits at most [chartResponseCache.slotWait] before building anyway.
func TestChartCache_ColdMissWaitsBoundedForASlot(t *testing.T) {
	f := newChartCacheFixture(t)
	f.c.slotWait = 50 * time.Millisecond
	for range chartRebuildSlots {
		f.c.slots <- struct{}{}
	}
	start := time.Now()
	got := f.get()
	if took := time.Since(start); got.Code != http.StatusOK || f.runs.Load() != 1 || took < f.c.slotWait || took > 2*time.Second {
		t.Errorf("cold miss with every slot busy: %d after %v (runs %d), want a build after about %v", got.Code, took, f.runs.Load(), f.c.slotWait)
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

func chartCachePrewarmRequest(t *testing.T) *http.Request {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/v1/chart?asset=native", nil)
	req.Header.Set("User-Agent", "stellarindex-prewarm/1")
	req.RemoteAddr = "127.0.0.1:1234"
	if !obs.IsSyntheticRequest(req) {
		t.Fatal("fixture request is not the loopback prewarm")
	}
	return req
}

// TestChartCache_PrewarmRebuilds: the loopback prewarm always builds and re-stores, so its cadence bounds an entry's age.
func TestChartCache_PrewarmRebuilds(t *testing.T) {
	f := newChartCacheFixture(t)
	f.get()
	const rebuilt = `{"data":{"granularity":"1h","points":[{"t":"2026-11-30T11:00:00Z","p":"0.26"}]},"flags":{}}`
	f.answer = func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(rebuilt))
	}
	f.serve(chartCachePrewarmRequest(t))
	if got := f.runs.Load(); got != 2 {
		t.Errorf("prewarm built %d times in all, want a rebuild over the live entry", got)
	}
	if got := f.get(); got.Body.String() != rebuilt || f.runs.Load() != 2 {
		t.Errorf("the prewarm's build was not swapped in (runs %d, body %q)", f.runs.Load(), got.Body.String())
	}
}

// TestChartCache_PrewarmRebuildKeepsTheLiveBody: while a prewarm rebuilds, readers replay the valid body; a failed rebuild
// leaves it in place.
func TestChartCache_PrewarmRebuildKeepsTheLiveBody(t *testing.T) {
	f := newChartCacheFixture(t)
	f.get()
	entered, release := make(chan struct{}), make(chan struct{})
	f.answer = func(w http.ResponseWriter) {
		close(entered)
		<-release
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(http.StatusServiceUnavailable)
	}
	done := make(chan struct{})
	go func() { defer close(done); f.serve(chartCachePrewarmRequest(t)) }()
	<-entered
	f.answer = nil
	if got := f.get(); got.Body.String() != chartCacheTestBody || got.Header().Get("X-Stellarindex-Cache") != "HIT" {
		t.Errorf("during the rebuild: cache=%q body %q, want the live body replayed", got.Header().Get("X-Stellarindex-Cache"), got.Body.String())
	}
	close(release)
	<-done
	if got := f.get(); got.Body.String() != chartCacheTestBody || got.Header().Get("X-Stellarindex-Cache") != "HIT" || f.runs.Load() != 2 {
		t.Errorf("after a failed rebuild: runs %d cache=%q, want the live body still replayed", f.runs.Load(), got.Header().Get("X-Stellarindex-Cache"))
	}
}

// chartCacheRealBody is a series as served, about 82 bytes a point: 8,760 points (1y at 1h) is near 700 KiB.
func chartCacheRealBody(t *testing.T, points int) []byte {
	t.Helper()
	var b strings.Builder
	b.WriteString(`{"data":{"granularity":"1h","points":[`)
	start := time.Date(2025, 11, 30, 0, 0, 0, 0, time.UTC)
	for i := range points {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `{"t":"%s","p":"0.123456789012345678","v_usd":"123456.7890123"}`, start.Add(time.Duration(i)*time.Hour).Format(time.RFC3339))
	}
	b.WriteString(`]},"flags":{}}`)
	return []byte(b.String())
}

// TestChartCache_TotalBytesCapped: real-sized bodies past the byte cap evict the soonest to expire first, and the held total
// never passes the cap.
func TestChartCache_TotalBytesCapped(t *testing.T) {
	body := chartCacheRealBody(t, 8760)
	if len(body) < 512<<10 || len(body) > chartCacheMaxBody {
		t.Fatalf("fixture body is %d bytes, want a near-1 MiB series under the per-entry bound", len(body))
	}
	c := newChartResponseCache()
	at := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	c.now = func() time.Time { return at }
	n := chartCacheMaxBytes/len(body) + 40
	for i := range n {
		key := fmt.Sprintf("k%d", i)
		cl := c.claim(key, false)
		if !cl.leader {
			t.Fatalf("%s: not a leader", key)
		}
		// Expiries run backwards, so the newest entries are the soonest to expire.
		c.settle(key, cl.e, body, at, at.Add(time.Duration(n-i)*time.Second))
		if c.bytes > chartCacheMaxBytes {
			t.Fatalf("after %d stores the cache holds %d bytes, over the %d cap", i+1, c.bytes, chartCacheMaxBytes)
		}
	}
	if _, ok := c.entries["k0"]; !ok {
		t.Error("the latest-expiring entry was evicted")
	}
	if _, ok := c.entries[fmt.Sprintf("k%d", n-2)]; ok {
		t.Error("an early-expiring entry survived while later-expiring ones were evicted")
	}
	held := 0
	for _, e := range c.entries {
		held += len(e.body)
	}
	if held != c.bytes {
		t.Errorf("byte count %d, entries hold %d", c.bytes, held)
	}
}

// TestChartCache_OversizedBodyServedNotStored: a body over the per-entry bound reaches the client whole but is not kept.
func TestChartCache_OversizedBodyServedNotStored(t *testing.T) {
	f := newChartCacheFixture(t)
	big := chartCacheRealBody(t, 30000)
	if len(big) <= chartCacheMaxBody {
		t.Fatalf("fixture body is %d bytes, want one over the %d bound", len(big), chartCacheMaxBody)
	}
	f.answer = func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(big)
	}
	if got := f.get(); got.Body.Len() != len(big) {
		t.Fatalf("served %d bytes, want the whole %d", got.Body.Len(), len(big))
	}
	if got := f.get(); got.Header().Get("X-Stellarindex-Cache") == "HIT" || f.runs.Load() != 2 || f.c.bytes != 0 {
		t.Errorf("an oversized body was kept (runs %d, %d bytes held)", f.runs.Load(), f.c.bytes)
	}
}

// TestChartCacheGranularity_KeysTheServedGrain: requests the handler serves on one grain share one entry.
func TestChartCacheGranularity_KeysTheServedGrain(t *testing.T) {
	xlm := chartCacheTestPair(t, "native", "fiat:USD")
	fiat := chartCacheTestPair(t, "fiat:EUR", "fiat:USD")
	year, day := 365*24*time.Hour, 24*time.Hour
	same := []struct {
		name       string
		pair       canonical.Pair
		priceType  string
		a, b, want string
		window     time.Duration
	}{
		{"1y vwap 1m coarsens to 15m", xlm, "vwap", "1m", "15m", "15m", year},
		{"twap snaps sub-daily to 1h", xlm, "twap", "15m", "4h", "1h", day},
		{"twap snaps an unknown grain to 1h", xlm, "twap", "bogus", "1h", "1h", day},
		{"fiat serves 1d for any grain", fiat, "vwap", "1h", "1d", "1d", 7 * day},
	}
	for _, tc := range same {
		ga := chartWindowGranularity(tc.pair, tc.priceType, tc.a, tc.window)
		gb := chartWindowGranularity(tc.pair, tc.priceType, tc.b, tc.window)
		if ga != tc.want || gb != tc.want {
			t.Errorf("%s: %s→%s, %s→%s, want both %s", tc.name, tc.a, ga, tc.b, gb, tc.want)
		}
	}
	if g := chartWindowGranularity(xlm, "vwap", "1m", time.Hour); g != "1m" {
		t.Errorf("1h at 1m fits and is served at 1m, got %s", g)
	}
	if g := chartWindowGranularity(xlm, "vwap", "1m", 0); g != "1m" {
		t.Errorf("timeframe=all keeps the requested grain, got %s", g)
	}
}
