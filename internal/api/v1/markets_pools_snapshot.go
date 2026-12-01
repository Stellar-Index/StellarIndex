package v1

import (
	"context"
	"slices"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/api/swrverdict"
	"github.com/Stellar-Index/StellarIndex/internal/canonical"
	"github.com/Stellar-Index/StellarIndex/internal/storage/timescale"
)

// poolsSnapshotOp labels the DEX-wide pools snapshot in the cache metrics, apart from the per-key "all_pools" scans.
const poolsSnapshotOp = "pools_snapshot"

// poolsSnapshotWait bounds how long an asset page waits on a cold snapshot fill before it takes its own per-asset scan; the
// fill keeps running detached under marketsRefreshBudget.
const poolsSnapshotWait = 250 * time.Millisecond

// poolsSnapshotServes reports a request cut from the DEX-wide pools snapshot: a first volume-ordered page of every DEX, unfiltered
// or by asset. Ties and pagination match the store's because the store's order is total and the snapshot keeps it.
func poolsSnapshotServes(filter timescale.PoolsFilter, cursor string, limit int, order timescale.MarketsOrder) bool {
	return cursor == "" && order == timescale.MarketsOrderVolume24hDesc && limit >= 1 && limit <= 500 &&
		filter.Base == "" && filter.Quote == "" && marketsKeyClassOf(true, filter.Sources...) == marketsKeyDexHead
}

func poolsSnapshotKey(sources []string, order timescale.MarketsOrder) string {
	return newCacheKey("AllPools").strSet(sources).str("").str("").str("").str("").int(timescale.PoolsLimitAll).order(int(order)).build()
}

// poolsFromSnapshot serves a [poolsSnapshotServes] request from one cached every-row listing, so every asset shares one fill and
// one refresh and a page costs an index lookup rather than its own scan.
func (c *CachedMarketsReader) poolsFromSnapshot(ctx context.Context, filter timescale.PoolsFilter, limit int, order timescale.MarketsOrder) ([]Pool, string, time.Time, bool, error) {
	sources := filter.Sources
	forms := poolsAssetForms(filter.Asset)
	return c.fetchPools(ctx, poolsSnapshotOp, poolsSnapshotKey(sources, order), marketsKeyDexHead, func(ctx context.Context) (marketsPage[Pool], error) {
		rows, _, err := c.upstream.AllPools(ctx, timescale.PoolsFilter{Sources: sources}, "", timescale.PoolsLimitAll, order)
		if err != nil {
			return marketsPage[Pool]{}, err
		}
		return marketsPage[Pool]{rows: rows, index: poolsLegIndex(rows)}, nil
	}, func(p marketsPage[Pool]) ([]Pool, string) {
		if forms == nil {
			return sliceHead(slices.Clone(p.rows[:min(len(p.rows), limit+1)]), "", limit, func(p Pool) string { return poolCursor(order, p) })
		}
		return cutAssetPage(p, forms, limit, order)
	})
}

// assetPoolsFromSnapshot answers an asset page from the snapshot when it is usable within its bounds; ok is false when the
// caller should take the per-asset path instead (snapshot cold past snapshotWait, its fill failed or busy, or it is past its
// stale bound), so the snapshot never answers worse than the per-asset key would.
func (c *CachedMarketsReader) assetPoolsFromSnapshot(ctx context.Context, filter timescale.PoolsFilter, limit int, order timescale.MarketsOrder) ([]Pool, string, time.Time, bool, bool) {
	if !c.poolsSnapshotUsable(poolsSnapshotKey(filter.Sources, order)) {
		return nil, "", time.Time{}, false, false
	}
	sctx, cancel := context.WithTimeout(ctx, c.snapshotWait)
	defer cancel()
	rows, next, at, stale, err := c.poolsFromSnapshot(sctx, filter, limit, order)
	if err != nil {
		return nil, "", time.Time{}, false, false
	}
	return rows, next, at, stale, true
}

// poolsSnapshotUsable reports whether the snapshot can answer cleanly: absent or filling (a cold fill may land within snapshotWait),
// fresh, or expired with a refresh that can run and within its stale bound. A failed or overrun refresh, or no free refresh slot,
// would serve a degraded last-good copy, so those go to the per-asset path.
func (c *CachedMarketsReader) poolsSnapshotUsable(key string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[key]
	if !ok || e.at.IsZero() {
		return true
	}
	age := c.now().Sub(e.at)
	if age < c.ttl {
		return true
	}
	if lastGoodCause(e.refreshFailed, e.flight != nil, c.now().Sub(e.flightAt), marketsRefreshBudget) != "" {
		return false
	}
	if e.flight == nil && len(c.refreshes) == cap(c.refreshes) {
		return false
	}
	return !swrverdict.Stale(age, c.ttl, marketsRefreshBudget, false)
}

// poolsAssetForms is the store's asset predicate input: the asset's alias forms (nil for no asset filter); an unparseable asset is
// matched as itself.
func poolsAssetForms(asset string) []string {
	if asset == "" {
		return nil
	}
	if a, err := canonical.ParseAsset(asset); err == nil {
		return canonical.AssetAliasStrings(a)
	}
	return []string{asset}
}

// poolsLegIndex maps each served leg spelling to the indexes, ascending (volume order), of the rows with that spelling on either
// leg: the same strings the store's either-leg predicate compares, built once per snapshot fill.
func poolsLegIndex(rows []Pool) map[string][]int32 {
	idx := make(map[string][]int32)
	for i, p := range rows {
		idx[p.Base] = append(idx[p.Base], int32(i)) //nolint:gosec // G115: a listing is far below 2^31 rows
		if p.Quote != p.Base {
			idx[p.Quote] = append(idx[p.Quote], int32(i)) //nolint:gosec // G115: as above
		}
	}
	return idx
}

// cutAssetPage merges the forms' index lists in row order, dropping a row both legs matched, and returns the first limit rows with
// the next cursor when more remain. The stored rows and index are read, never written.
func cutAssetPage(p marketsPage[Pool], forms []string, limit int, order timescale.MarketsOrder) ([]Pool, string) {
	idx := p.index
	if idx == nil {
		idx = poolsLegIndex(p.rows)
	}
	lists := make([][]int32, 0, len(forms))
	total := 0
	for _, f := range forms {
		if l := idx[f]; len(l) > 0 {
			lists = append(lists, l)
			total += len(l)
		}
	}
	out := make([]Pool, 0, min(limit, total))
	last := int32(-1)
	for {
		best := -1
		for i, l := range lists {
			if len(l) > 0 && (best < 0 || l[0] < lists[best][0]) {
				best = i
			}
		}
		if best < 0 {
			return out, ""
		}
		row := lists[best][0]
		lists[best] = lists[best][1:]
		if row == last {
			continue
		}
		last = row
		if len(out) == limit {
			return out, poolCursor(order, out[limit-1])
		}
		out = append(out, p.rows[row])
	}
}

func poolCursor(order timescale.MarketsOrder, p Pool) string {
	return timescale.PageCursor(order, p.Source+"|"+p.Base+"|"+p.Quote, p.Volume24hUSD)
}
