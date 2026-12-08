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

// A page rebuilt every TTL over rows that refresh every catalogue TTL never replays them past their stale bound: the build
// that meets rows past their TTL is rebuilt within assetListOldRowsRetry, not a page TTL later.
func TestAssetListCache_OldRowsPageIsRebuiltSoon(t *testing.T) {
	c := newAssetListResponseCache(assetListCacheTTL, assetListCacheMaxAge)
	start := time.Unix(1_700_000_000, 0).UTC()
	now := start
	c.now = func() time.Time { return now }
	// The rows are 13s old at the first build, so page rebuilds do not land on the rows' own TTL boundary.
	rowsAt, rowsDue := start.Add(-13*time.Second), false
	build := func() {
		// The catalogue serves its old rows once past their TTL and refreshes them behind that read.
		if err := c.put("k", Envelope{AsOf: WireTime(rowsAt)}, nil); err != nil {
			t.Fatal(err)
		}
		if rowsDue {
			rowsAt, rowsDue = now, false
		}
	}
	build()
	rebuilds := 0
	for now = start.Add(time.Second); now.Before(start.Add(10 * time.Minute)); now = now.Add(time.Second) {
		rowsDue = rowsDue || now.Sub(rowsAt) >= AssetCatalogueTTL
		hit, refresh, ok := c.lookup("k")
		if !ok || hit.stale {
			t.Fatalf("at +%s: ok=%v stale=%v, want a clean replay", now.Sub(start), ok, hit.stale)
		}
		if refresh {
			rebuilds++
			build()
		}
	}
	// One rebuild per page TTL plus one extra per rows refresh; an unbounded retry would be one a second.
	if limit := int(10*time.Minute/assetListCacheTTL) + int(10*time.Minute/AssetCatalogueTTL) + 2; rebuilds > limit {
		t.Errorf("%d rebuilds in 10 minutes, want at most %d", rebuilds, limit)
	}
}
