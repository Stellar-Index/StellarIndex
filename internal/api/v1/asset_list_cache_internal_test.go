package v1

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/storage/timescale"
)

const alcIssuer = "GATISXX6BZ6NC7IKQBY37CJD4SOZL3CYZJWXEDG6JVIY4WBS6KXJHN6Q"

// countingListingReader is a listing reader with the precise-supply seam,
// counting every store read the listing makes.
type countingListingReader struct {
	AssetsReader
	lists, supply atomic.Int32
}

func (c *countingListingReader) ListAssetsExt(context.Context, timescale.ListAssetsOptions) ([]timescale.AssetRow, error) {
	c.lists.Add(1)
	price, volume := "1.0000000000", "500000.00"
	sources := 3
	return []timescale.AssetRow{{
		AssetID: "USDC-" + alcIssuer, Code: "USDC", IssuerGStrkey: alcIssuer,
		PriceUSD: &price, Volume24hUSD: &volume, SourceCount: &sources, ObservationCount: 9,
	}}, nil
}

func (c *countingListingReader) LatestSupplyObservations(context.Context, time.Duration) (map[string]timescale.SupplyObservation, error) {
	c.supply.Add(1)
	return map[string]timescale.SupplyObservation{
		"USDC-" + alcIssuer: {CirculatingSupply: "10000000000", Basis: "issuer_exclusion"},
	}, nil
}

func (c *countingListingReader) GetAssetsPriceHistory7dBatch(context.Context, []string) (map[string][]timescale.AssetPricePoint, error) {
	return map[string][]timescale.AssetPricePoint{}, nil
}

type countingDirectory struct {
	batches atomic.Int32
	fail    bool
}

func (d *countingDirectory) DirectoryEntryByAddress(context.Context, string) (timescale.DirectoryEntry, bool, error) {
	return timescale.DirectoryEntry{}, false, nil
}

func (d *countingDirectory) DirectoryEntriesByAddresses(context.Context, []string) (map[string]timescale.DirectoryEntry, error) {
	d.batches.Add(1)
	if d.fail {
		return nil, errDirectoryDown
	}
	return map[string]timescale.DirectoryEntry{}, nil
}

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (f *fakeClock) now() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.t
}

func (f *fakeClock) advance(d time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.t = f.t.Add(d)
}

func newCountingListingServer(t *testing.T, dir *countingDirectory) (*Server, *countingListingReader, *fakeClock) {
	t.Helper()
	reader := &countingListingReader{}
	srv := New(Options{Directory: dir})
	srv.AssetsReader = reader
	// Starts at the wall clock: a build stamps its rows' as_of with time.Now, and the verdict ages rows from it.
	clock := &fakeClock{t: time.Now()}
	srv.assetListCache.now = clock.now
	return srv, reader, clock
}

type alcResponse struct {
	cache string
	stale bool
	body  string
}

func getAssetList(t *testing.T, srv *Server, target string) alcResponse {
	t.Helper()
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, target, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s = %d: %s", target, rec.Code, rec.Body.String())
	}
	var env struct {
		Data  []AssetDetail `json:"data"`
		Flags Flags         `json:"flags"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(env.Data) != 1 || env.Data[0].MarketCapUSD == nil {
		t.Fatalf("instrument: want the one row with its supply-derived market cap, got %+v", env.Data)
	}
	return alcResponse{cache: rec.Header().Get("X-Stellarindex-Cache"), stale: env.Flags.Stale, body: rec.Body.String()}
}

// A warm listing page is replayed whole: no supply read, no directory
// read, no row read. Those per-request overlays are what held the
// endpoint's p95 above the SLA while every other probed route sat at 20ms.
func TestAssetList_WarmPageMakesNoStoreReads(t *testing.T) {
	dir := &countingDirectory{}
	srv, reader, _ := newCountingListingServer(t, dir)

	first := getAssetList(t, srv, "/v1/assets?limit=100")
	if reader.lists.Load() != 1 || reader.supply.Load() != 1 || dir.batches.Load() != 1 {
		t.Fatalf("instrument: cold build read lists=%d supply=%d directory=%d, want 1 each",
			reader.lists.Load(), reader.supply.Load(), dir.batches.Load())
	}

	second := getAssetList(t, srv, "/v1/assets?limit=100")
	if n := reader.lists.Load() + reader.supply.Load() + dir.batches.Load(); n != 3 {
		t.Errorf("warm request made %d store reads, want 0 (lists=%d supply=%d directory=%d)",
			n-3, reader.lists.Load()-1, reader.supply.Load()-1, dir.batches.Load()-1)
	}
	if second.cache != "HIT" || second.body != first.body {
		t.Errorf("warm request cache=%q, body identical=%v; want a byte-identical HIT", second.cache, second.body == first.body)
	}

	// A different query is a different page.
	getAssetList(t, srv, "/v1/assets?limit=100&include=sparkline7d")
	if reader.lists.Load() != 2 {
		t.Errorf("a different query reused another page's slot (lists=%d, want 2)", reader.lists.Load())
	}
}

// waitAssetListSettled waits until no listing page has a refresh in flight.
func waitAssetListSettled(t *testing.T, srv *Server) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		c := srv.assetListCache
		c.mu.Lock()
		busy := false
		for _, e := range c.entries {
			busy = busy || e.flight
		}
		c.mu.Unlock()
		if !busy {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("background refresh never settled")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// Past the TTL the page is served at once, clean while its refresh is on time, and exactly one background rebuild replaces
// it; past the max age it is rebuilt inline.
func TestAssetList_ReplayPastTTLIsRefreshedOnce(t *testing.T) {
	srv, reader, clock := newCountingListingServer(t, &countingDirectory{})

	if got := getAssetList(t, srv, "/v1/assets?limit=100"); got.stale {
		t.Fatal("cold build flagged stale")
	}
	clock.advance(assetListCacheTTL + time.Second)

	got := getAssetList(t, srv, "/v1/assets?limit=100")
	if got.stale || got.cache != "HIT" {
		t.Errorf("replay just past the TTL: cache=%q stale=%v, want a clean HIT", got.cache, got.stale)
	}
	getAssetList(t, srv, "/v1/assets?limit=100")
	waitAssetListSettled(t, srv)
	key := assetListCacheKey(httptest.NewRequest(http.MethodGet, "/v1/assets?limit=100", nil))
	srv.assetListCache.mu.Lock()
	refreshedAt := srv.assetListCache.entries[key].cachedAt
	srv.assetListCache.mu.Unlock()
	if !refreshedAt.Equal(clock.now()) {
		t.Errorf("refresh did not replace the page: cachedAt %v, want %v", refreshedAt, clock.now())
	}
	getAssetList(t, srv, "/v1/assets?limit=100")
	if n := reader.lists.Load(); n != 2 {
		t.Errorf("rows read %d times, want 2 (cold build + one refresh for every stale replay)", n)
	}

	clock.advance(assetListCacheMaxAge + time.Second)
	if got := getAssetList(t, srv, "/v1/assets?limit=100"); got.stale || got.cache == "HIT" {
		t.Errorf("past max age: cache=%q stale=%v, want an inline rebuild", got.cache, got.stale)
	}
	if n := reader.lists.Load(); n != 3 {
		t.Errorf("rows read %d times past max age, want 3", n)
	}
}

// A page built from rows the catalogue already held is flagged once those rows pass the catalogue's bound, even while the
// page itself is inside its own TTL: the two caches' bounds do not add up.
func TestAssetListCache_RowsAgeFromTheirObservation(t *testing.T) {
	c := newAssetListResponseCache(assetListCacheTTL, assetListCacheMaxAge)
	clock := &fakeClock{t: time.Now()}
	c.now = clock.now
	rowsAge := assetListCacheMaxAge + 25*time.Second
	env := Envelope{Data: []AssetDetail{{AssetID: "USDC-" + alcIssuer}}, AsOf: WireTime(clock.now().Add(-rowsAge))}
	if err := c.put("k", env, nil, nil); err != nil {
		t.Fatal(err)
	}
	if hit, _, ok := c.lookup("k"); !ok || hit.stale {
		t.Fatalf("rows inside the catalogue bound: ok=%v stale=%v, want a clean hit", ok, hit.stale)
	}
	clock.advance(assetListCacheMaxAge + assetsRefreshBudget - rowsAge + time.Second)
	hit, _, ok := c.lookup("k")
	if !ok || !hit.stale || !hit.env.Flags.Stale || !strings.Contains(string(hit.body), `"stale":true`) {
		t.Errorf("rows past the catalogue bound on a %v-old page: ok=%v stale=%v, want flagged",
			assetListCacheMaxAge+assetsRefreshBudget-rowsAge+time.Second, ok, hit.stale)
	}
}

// A page shaped by a failed read is answered but never replayed: it would
// keep withholding prices after the directory came back.
func TestAssetList_DegradedPageIsNotCached(t *testing.T) {
	dir := &countingDirectory{fail: true}
	srv, _, _ := newCountingListingServer(t, dir)

	for range 2 {
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/assets?limit=100", nil))
		if rec.Code != http.StatusOK || rec.Header().Get("X-Stellarindex-Cache") == "HIT" {
			t.Fatalf("degraded page: status=%d cache=%q, want an uncached 200", rec.Code, rec.Header().Get("X-Stellarindex-Cache"))
		}
	}
	if n := dir.batches.Load(); n != 2 {
		t.Errorf("directory read %d times, want 2 — the degraded page was replayed", n)
	}
}

func TestAssetListCacheKey_CanonicalQueryOrder(t *testing.T) {
	a := httptest.NewRequest(http.MethodGet, "/v1/assets?limit=100&q=usd", nil)
	b := httptest.NewRequest(http.MethodGet, "/v1/assets?q=usd&limit=100", nil)
	c := httptest.NewRequest(http.MethodGet, "/v1/assets?q=usd&limit=100&include=sparkline7d", nil)
	if assetListCacheKey(a) != assetListCacheKey(b) {
		t.Error("parameter order split one page into two slots")
	}
	if assetListCacheKey(b) == assetListCacheKey(c) {
		t.Error("include= did not separate the slot")
	}
}

// A parameter the listing never reads must not mint a slot (each new slot evicts a prewarmed page), and every input that
// can change the page must still separate one.
func TestAssetListCacheKey_OnlyPageShapingInputsSplitTheSlot(t *testing.T) {
	key := func(query string) string {
		return assetListCacheKey(httptest.NewRequest(http.MethodGet, "/v1/assets?"+query, nil))
	}
	base := key("limit=100&q=usd")
	for _, same := range []string{
		"limit=100&q=usd&_=1", "limit=100&q=usd&_=2&utm_source=x", "q=usd&limit=100", "q=usd",
		"limit=100&q=+usd+", "limit=100&q=usd&order_by=observation_count_desc", "limit=100&q=usd&type=any",
	} {
		if got := key(same); got != base {
			t.Errorf("%q keyed %q, want the same slot as limit=100&q=usd (%q)", same, got, base)
		}
	}
	seen := map[string]string{base: "limit=100&q=usd"}
	for _, diff := range []string{
		"limit=50&q=usd", "limit=100&q=usdc", "limit=100&q=usd&cursor=abc", "limit=100&q=usd&type=classic",
		"limit=100&q=usd&code=USDC", "limit=100&q=usd&issuer=" + cetesIssuer, "limit=100&q=usd&order_by=volume_24h_usd_desc",
		"limit=100&q=usd&include=sparkline7d", "limit=100&q=usd&include=sparkline24h",
		"limit=100&q=usd&include_thin=true", "limit=100&q=usd&asset_class=all",
	} {
		k := key(diff)
		if prev, dup := seen[k]; dup {
			t.Errorf("%q shares a slot with %q", diff, prev)
		}
		seen[k] = diff
	}
	if key("include=sparkline7d,sparkline24h") != key("include=sparkline24h,sparkline7d") {
		t.Error("include order split one page into two slots")
	}
}

func TestAssetListCache_BoundedEntries(t *testing.T) {
	c := newAssetListResponseCache(assetListCacheTTL, assetListCacheMaxAge)
	for i := range assetListCacheMaxEntries + 10 {
		if err := c.put(string(rune('a'+i%26))+time.Duration(i).String(), Envelope{Data: []AssetDetail{}}, nil, nil); err != nil {
			t.Fatal(err)
		}
	}
	if n := len(c.entries); n > assetListCacheMaxEntries {
		t.Errorf("cache holds %d entries, cap is %d", n, assetListCacheMaxEntries)
	}
}

// TestAssetDetailResponseCache_BoundedUnderIDChurn proves enumerating many distinct asset_ids cannot grow the cache without
// limit. A long TTL forces the size cap, not expiry, to do the bounding (the crawler scenario).
func TestAssetDetailResponseCache_BoundedUnderIDChurn(t *testing.T) {
	c := newAssetDetailResponseCache(time.Hour)
	for i := 0; i < assetDetailCacheMaxEntries+500; i++ {
		c.put(fmt.Sprintf("classic:FAKE%d-GABCDEF", i), newAssetDetailEntry(AssetDetail{}, []byte("{}"), Flags{}))
	}

	c.mu.RLock()
	n := len(c.entries)
	c.mu.RUnlock()
	if n > assetDetailCacheMaxEntries {
		t.Fatalf("cache grew to %d entries under id churn; must be bounded at %d (W6-perf-1)", n, assetDetailCacheMaxEntries)
	}

	// Eviction drops the OLDEST, not the newest — a just-written entry must
	// still be retrievable within TTL.
	last := fmt.Sprintf("classic:FAKE%d-GABCDEF", assetDetailCacheMaxEntries+499)
	if _, ok := c.get(last); !ok {
		t.Fatalf("most-recent entry %q was evicted; eviction should drop the oldest, not the newest", last)
	}
}

// TestAssetDetailResponseCache_EvictionPrefersExpired confirms the cheap path:
// when the cache is at capacity but holds expired entries, eviction reclaims
// them (rather than dropping a fresh one) so the fresh working set survives.
func TestAssetDetailResponseCache_EvictionPrefersExpired(t *testing.T) {
	c := newAssetDetailResponseCache(50 * time.Millisecond)
	// Fill to capacity, then let everything expire.
	for i := 0; i < assetDetailCacheMaxEntries; i++ {
		c.put(fmt.Sprintf("stale%d", i), newAssetDetailEntry(AssetDetail{}, []byte("{}"), Flags{}))
	}
	time.Sleep(80 * time.Millisecond) // all entries now past TTL

	// One more put at capacity triggers evictLocked; the expired-purge should
	// clear the whole stale set, leaving just the new entry.
	c.put("fresh", newAssetDetailEntry(AssetDetail{}, []byte("{}"), Flags{}))

	c.mu.RLock()
	n := len(c.entries)
	c.mu.RUnlock()
	if n != 1 {
		t.Fatalf("expired-purge left %d entries, want 1 (the fresh one)", n)
	}
	if _, ok := c.get("fresh"); !ok {
		t.Fatalf("the fresh entry was not retained after evicting expired entries")
	}
}

// A client polling the default page minutes apart lands past the max age every time and pays the inline build; the prewarm,
// run each TTL, keeps the page refreshed so that client is served a HIT.
func TestPrewarmAssetList_KeepsDefaultPageWarm(t *testing.T) {
	srv, reader, clock := newCountingListingServer(t, &countingDirectory{})

	srv.PrewarmAssetList(context.Background())
	if got := getAssetList(t, srv, "/v1/assets"); got.cache != "HIT" {
		t.Fatalf("after a cold prewarm: cache=%q, want HIT (prewarm key must match the handler's)", got.cache)
	}

	clock.advance(assetListCacheTTL + time.Second)
	srv.PrewarmAssetList(context.Background())
	waitAssetListSettled(t, srv)

	if n := reader.lists.Load(); n != 2 {
		t.Errorf("rows read %d times, want 2 (cold prewarm + one refresh)", n)
	}
	clock.advance(assetListCacheMaxAge - assetListCacheTTL)
	if got := getAssetList(t, srv, "/v1/assets"); got.cache != "HIT" {
		t.Errorf("past the first build's max age: cache=%q, want a HIT on the refreshed page", got.cache)
	}
}
