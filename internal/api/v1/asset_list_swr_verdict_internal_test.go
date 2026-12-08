package v1

import (
	"strings"
	"testing"
	"time"
)

// A listing page past its TTL is flagged stale only as a last-good copy: after a failed refresh, or past TTL plus one
// refresh budget; a refresh that lands clears the failure.
func TestAssetList_StaleFollowsTheSWRVerdict(t *testing.T) {
	const target = "/v1/assets?limit=100"
	srv, _, clock := newCountingListingServer(t, &countingDirectory{})
	getAssetList(t, srv, target)
	markFailed := func() {
		srv.assetListCache.mu.Lock()
		defer srv.assetListCache.mu.Unlock()
		for _, e := range srv.assetListCache.entries {
			e.refreshFailed = true
		}
	}

	clock.advance(assetListCacheTTL + time.Second)
	markFailed()
	if got := getAssetList(t, srv, target); !got.stale || got.cache != "HIT" {
		t.Errorf("previous refresh failed, retry running: cache=%q stale=%v, want a stale-flagged HIT", got.cache, got.stale)
	}
	waitAssetListSettled(t, srv)

	clock.advance(assetListCacheTTL + time.Second)
	if got := getAssetList(t, srv, target); got.stale {
		t.Error("after a successful refresh: a page just past its TTL is flagged stale")
	}
	waitAssetListSettled(t, srv)

	clock.advance(assetListCacheTTL + min(assetListCacheTTL, cacheFillBudget) + time.Second)
	if got := getAssetList(t, srv, target); !got.stale || got.cache != "HIT" {
		t.Errorf("past the hard bound: cache=%q stale=%v, want a stale-flagged HIT", got.cache, got.stale)
	}
	waitAssetListSettled(t, srv)
}

// A catalogue refresh that fails after a listing page was built flags the page's next replay, though the page and its rows
// are both inside their bounds: the failure is re-read at lookup, not frozen at put.
func TestAssetList_CatalogueFailureAfterBuildFlagsTheReplay(t *testing.T) {
	const target = "/v1/assets?limit=100"
	srv, reader, _ := newCountingListingServer(t, &countingDirectory{})
	catalogue := NewCachedAssetsReader(reader, AssetCatalogueTTL)
	srv.AssetsReader = catalogue
	getAssetList(t, srv, target)
	if got := getAssetList(t, srv, target); got.stale || got.cache != "HIT" {
		t.Fatalf("healthy catalogue: cache=%q stale=%v, want a clean HIT", got.cache, got.stale)
	}
	catalogue.mu.Lock()
	for _, e := range catalogue.entries {
		e.refreshFailed = true
	}
	catalogue.mu.Unlock()
	if got := getAssetList(t, srv, target); !got.stale || got.cache != "HIT" || !strings.Contains(got.body, `"stale":true`) {
		t.Errorf("catalogue refresh failed after the build: cache=%q stale=%v, want a stale-flagged HIT", got.cache, got.stale)
	}
}

// A refresh that built nothing cacheable (failed read, panic) is remembered as failed.
func TestAssetListCache_UncachedRefreshIsAFailure(t *testing.T) {
	c := newAssetListResponseCache(assetListCacheTTL, assetListCacheMaxAge)
	if err := c.put("k", Envelope{}, nil, nil); err != nil {
		t.Fatal(err)
	}
	c.settleFlight("k")
	if !c.entries["k"].refreshFailed {
		t.Error("settleFlight left no failure behind")
	}
	if err := c.put("k", Envelope{}, nil, nil); err != nil {
		t.Fatal(err)
	}
	if c.entries["k"].refreshFailed {
		t.Error("a successful put kept the failure")
	}
}

// A page over rows on their own two-minute cycle is never replayed stale while the catalogue holds newer rows than it was
// built over, whatever the phase between the two cycles, the rows' refresh time or the gap between requests. When the gap,
// the refresh and the early retry together fit the rows' refresh budget it is never replayed stale at all; past that the
// rows are as old as the flag says and nothing newer exists (an idle key refreshes on demand).
func TestAssetListCache_NoStaleReplayBetweenCacheCycles(t *testing.T) {
	const run = 10 * time.Minute
	gaps := []time.Duration{time.Second, 10 * time.Second, 16 * time.Second, 20 * time.Second, 30 * time.Second, 45 * time.Second, time.Minute, 2 * time.Minute}
	refreshes := []time.Duration{0, 3 * time.Second, 8 * time.Second, 22 * time.Second, 29 * time.Second}
	for _, every := range gaps {
		for _, refreshTakes := range refreshes {
			for phase := time.Duration(0); phase < AssetCatalogueTTL; phase += time.Second {
				c := newAssetListResponseCache(assetListCacheTTL, assetListCacheMaxAge)
				start := time.Unix(1_700_000_000, 0).UTC()
				now := start
				c.now = func() time.Time { return now }
				rowsAt := start.Add(-phase)
				var rowsLandAt time.Time // zero: no rows refresh in flight
				// catalogueAt is the catalogue's own view: a refresh lands when it lands, whether or not a page reads it.
				catalogueAt := func() time.Time {
					if !rowsLandAt.IsZero() && !now.Before(rowsLandAt) {
						rowsAt, rowsLandAt = rowsLandAt, time.Time{}
					}
					return rowsAt
				}
				build := func() {
					// The catalogue serves its old rows once past their TTL and refreshes them behind that read.
					at := catalogueAt()
					if err := c.put("k", Envelope{AsOf: WireTime(at)}, nil, catalogueAt); err != nil {
						t.Fatal(err)
					}
					if rowsLandAt.IsZero() && now.Sub(at) >= AssetCatalogueTTL {
						rowsLandAt = now.Add(refreshTakes)
					}
				}
				build()
				rebuilds := 0
				for now = start.Add(every); now.Before(start.Add(run)); now = now.Add(every) {
					hit, refresh, ok := c.lookup("k")
					at := "+" + now.Sub(start).String()
					if ok && hit.stale && catalogueAt().After(hit.env.AsOf.Time()) {
						t.Fatalf("every=%s refresh=%s phase=%s at %s: stale replay while the catalogue holds newer rows", every, refreshTakes, phase, at)
					}
					if ok && hit.stale && every+refreshTakes+assetListOldRowsRetry <= assetsRefreshBudget {
						t.Fatalf("every=%s refresh=%s phase=%s at %s: stale replay with nothing slow", every, refreshTakes, phase, at)
					}
					if refresh || !ok {
						rebuilds++
						build()
					}
				}
				// One rebuild per page TTL, plus per rows cycle the early ones until the fresh rows land.
				perCycle := 3 + int(refreshTakes/assetListOldRowsRetry)
				if limit := int(run/assetListCacheTTL) + (int(run/AssetCatalogueTTL)+1)*perCycle; rebuilds > limit {
					t.Fatalf("every=%s refresh=%s phase=%s: %d rebuilds, want at most %d", every, refreshTakes, phase, rebuilds, limit)
				}
			}
		}
	}
}

// A stale page the catalogue has superseded is rebuilt on the request only when a build can help: a peek, and a page whose own
// refresh failed, still get the stale-flagged replay.
func TestAssetListCache_SupersededStalePageMissesOnlyForALookupThatCanBuild(t *testing.T) {
	start := time.Unix(1_700_000_000, 0).UTC()
	now := start
	newer := func() time.Time { return start.Add(time.Second) }
	c := newAssetListResponseCache(assetListCacheTTL, assetListCacheMaxAge)
	c.now = func() time.Time { return now }
	if err := c.put("k", Envelope{AsOf: WireTime(start)}, nil, newer); err != nil {
		t.Fatal(err)
	}
	// Past the page's own stale bound, inside maxAge.
	now = start.Add(assetListCacheTTL + cacheFillBudget + assetListCacheTTL)
	if hit, ok := c.peek("k"); !ok || !hit.stale {
		t.Errorf("peek: ok=%v stale=%v, want the stale-flagged replay", ok, hit.stale)
	}
	if _, _, ok := c.lookup("k"); ok {
		t.Error("lookup replayed a superseded stale page, want a miss")
	}
	c.settleFlight("k")
	if hit, _, ok := c.lookup("k"); !ok || !hit.stale {
		t.Errorf("lookup after a failed refresh: ok=%v stale=%v, want the stale-flagged replay", ok, hit.stale)
	}
}
