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
	if err := c.put("k", Envelope{}, nil); err != nil {
		t.Fatal(err)
	}
	c.settleFlight("k")
	if !c.entries["k"].refreshFailed {
		t.Error("settleFlight left no failure behind")
	}
	if err := c.put("k", Envelope{}, nil); err != nil {
		t.Fatal(err)
	}
	if c.entries["k"].refreshFailed {
		t.Error("a successful put kept the failure")
	}
}

// A page requested at least every 10s, over rows on their own two-minute cycle that refresh within 8s, never replays them
// past their stale bound, whatever the phase between the two cycles. A page requested less often can still replay them
// once per cycle: fresh rows reach it two lookups after they fall due.
func TestAssetListCache_NoStaleReplayBetweenCacheCycles(t *testing.T) {
	const run = 10 * time.Minute
	for _, every := range []time.Duration{time.Second, 10 * time.Second} {
		for _, refreshTakes := range []time.Duration{0, 3 * time.Second, 8 * time.Second} {
			for phase := time.Duration(0); phase < AssetCatalogueTTL; phase += time.Second {
				c := newAssetListResponseCache(assetListCacheTTL, assetListCacheMaxAge)
				start := time.Unix(1_700_000_000, 0).UTC()
				now := start
				c.now = func() time.Time { return now }
				rowsAt := start.Add(-phase)
				var rowsLandAt time.Time // zero: no rows refresh in flight
				build := func() {
					if !rowsLandAt.IsZero() && !now.Before(rowsLandAt) {
						rowsAt, rowsLandAt = rowsLandAt, time.Time{}
					}
					// The catalogue serves its old rows once past their TTL and refreshes them behind that read.
					if err := c.put("k", Envelope{AsOf: WireTime(rowsAt)}, nil); err != nil {
						t.Fatal(err)
					}
					if rowsLandAt.IsZero() && now.Sub(rowsAt) >= AssetCatalogueTTL {
						rowsLandAt = now.Add(refreshTakes)
					}
				}
				build()
				rebuilds := 0
				for now = start.Add(every); now.Before(start.Add(run)); now = now.Add(every) {
					hit, refresh, ok := c.lookup("k")
					if !ok || hit.stale {
						t.Fatalf("every=%s refresh=%s phase=%s at +%s: ok=%v stale=%v, want a clean replay",
							every, refreshTakes, phase, now.Sub(start), ok, hit.stale)
					}
					if refresh {
						rebuilds++
						build()
					}
				}
				// One rebuild per page TTL, plus per rows cycle the early ones until the fresh rows land.
				perCycle := 2 + int(refreshTakes/assetListOldRowsRetry)
				if limit := int(run/assetListCacheTTL) + (int(run/AssetCatalogueTTL)+1)*perCycle; rebuilds > limit {
					t.Fatalf("every=%s refresh=%s phase=%s: %d rebuilds, want at most %d", every, refreshTakes, phase, rebuilds, limit)
				}
			}
		}
	}
}
