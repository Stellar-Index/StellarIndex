package v1

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/api/swrverdict"
	"github.com/Stellar-Index/StellarIndex/internal/canonical"
	"github.com/Stellar-Index/StellarIndex/internal/storage/timescale"
)

// poolsSnapshotOp labels the DEX-wide pools snapshot in the cache metrics, apart from the per-key "all_pools" scans.
const poolsSnapshotOp = "pools_snapshot"

// errPoolsSnapshotUnavailable tells a filtered page to take its own scan: the snapshot's fill failed or found no slot, or
// the stored copy could only be served degraded.
var errPoolsSnapshotUnavailable = errors.New("pools snapshot unavailable")

// poolsSnapshotServes reports a request cut from the DEX-wide pools snapshot: a first volume-ordered page of every DEX, unfiltered
// or by asset, base or quote. Ties and pagination match the store's because the store's order is total and the snapshot keeps it.
func poolsSnapshotServes(filter timescale.PoolsFilter, cursor string, limit int, order timescale.MarketsOrder) bool {
	return cursor == "" && order == timescale.MarketsOrderVolume24hDesc && limit >= 1 && limit <= 500 &&
		marketsKeyClassOf(true, filter.Sources...) == marketsKeyDexHead
}

func poolsSnapshotKey(sources []string, order timescale.MarketsOrder) string {
	return newCacheKey("AllPools").strSet(sources).str("").str("").str("").str("").int(timescale.PoolsLimitAll).order(int(order)).build()
}

// poolsFromSnapshot serves a [poolsSnapshotServes] request from one cached every-row listing, so every filter shares one fill and
// one refresh and a page costs an index lookup rather than its own scan.
func (c *CachedMarketsReader) poolsFromSnapshot(ctx context.Context, filter timescale.PoolsFilter, limit int, order timescale.MarketsOrder) ([]Pool, string, time.Time, bool, error) {
	key, fill, view := c.poolsSnapshotParts(filter, limit, order)
	return c.fetchPools(ctx, poolsSnapshotOp, key, marketsKeyDexHead, fill, view)
}

func (c *CachedMarketsReader) poolsSnapshotParts(filter timescale.PoolsFilter, limit int, order timescale.MarketsOrder) (
	string, func(context.Context) (marketsPage[Pool], error), func(marketsPage[Pool]) ([]Pool, string),
) {
	sources := filter.Sources
	match := newPoolsMatch(filter)
	return poolsSnapshotKey(sources, order), func(ctx context.Context) (marketsPage[Pool], error) {
			rows, _, err := c.upstream.AllPools(ctx, timescale.PoolsFilter{Sources: sources}, "", timescale.PoolsLimitAll, order)
			if err != nil {
				return marketsPage[Pool]{}, err
			}
			return marketsPage[Pool]{rows: rows, index: poolsLegIndex(rows)}, nil
		}, func(p marketsPage[Pool]) ([]Pool, string) {
			if match.lead == nil {
				return sliceHead(slices.Clone(p.rows[:min(len(p.rows), limit+1)]), "", limit, func(p Pool) string { return poolCursor(order, p) })
			}
			return cutFilteredPage(p, match, limit, order)
		}
}

// filteredPoolsFromSnapshot answers an asset, base or quote page from the snapshot, deciding under the same lock as the read. A cold
// snapshot's page waits on the one fill (started here if none is in flight) up to its own deadline; a deadline passing while the fill
// runs answers [errMarketsFillBusy], the route's retryable busy-listing 503, and starts no scan of its own. It returns
// [errPoolsSnapshotUnavailable] when the fill failed or found no slot, or a filled copy could only be served degraded, so the
// caller takes the per-key path and never answers worse than it would without the snapshot.
func (c *CachedMarketsReader) filteredPoolsFromSnapshot(ctx context.Context, filter timescale.PoolsFilter, limit int, order timescale.MarketsOrder) ([]Pool, string, time.Time, bool, error) {
	key, fill, view := c.poolsSnapshotParts(filter, limit, order)
	c.mu.Lock()
	e, ok := c.entries[key]
	if ok && !e.at.IsZero() && !c.poolsSnapshotCleanLocked(e) {
		c.mu.Unlock()
		return nil, "", time.Time{}, false, errPoolsSnapshotUnavailable
	}
	rows, next, at, stale, err := c.fetchPoolsLocked(ctx, poolsSnapshotOp, key, marketsKeyDexHead, fill, view, e, ok)
	switch {
	case err == nil:
		return rows, next, at, stale, nil
	case ctx.Err() == nil:
		return nil, "", time.Time{}, false, errPoolsSnapshotUnavailable
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return nil, "", time.Time{}, false, errMarketsFillBusy
	}
	return nil, "", time.Time{}, false, ctx.Err()
}

// poolsSnapshotCleanLocked reports whether a filled snapshot entry serves without a degraded flag: fresh, or expired with a refresh
// that can run and within its stale bound. A failed or overrun refresh, or no free refresh slot, would serve a degraded last-good
// copy. Caller holds c.mu.
func (c *CachedMarketsReader) poolsSnapshotCleanLocked(e *marketsCacheEntry) bool {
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

// poolsMatch is the store's asset, base and quote predicate over the snapshot's canonically oriented rows; a nil set is no filter.
type poolsMatch struct {
	base, quote []string
	// lead is the forms the leg index is read by; every matching row has one of them on a leg.
	lead []string
}

func newPoolsMatch(filter timescale.PoolsFilter) poolsMatch {
	m := poolsMatch{base: poolsAssetForms(filter.Base), quote: poolsAssetForms(filter.Quote), lead: poolsAssetForms(filter.Asset)}
	if m.lead == nil {
		m.lead = m.base
	}
	if m.lead == nil {
		m.lead = m.quote
	}
	return m
}

// keeps applies base and quote as the store does: together they name a pair in either order, alone each matches its own leg.
func (m poolsMatch) keeps(p Pool) bool {
	switch {
	case m.base != nil && m.quote != nil:
		return slices.Contains(m.base, p.Base) && slices.Contains(m.quote, p.Quote) ||
			slices.Contains(m.base, p.Quote) && slices.Contains(m.quote, p.Base)
	case m.base != nil:
		return slices.Contains(m.base, p.Base)
	case m.quote != nil:
		return slices.Contains(m.quote, p.Quote)
	}
	return true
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

// cutFilteredPage merges the lead forms' index lists in row order, dropping repeats and rows the match rejects, and returns
// the first limit rows with the next cursor when more remain. The stored rows and index are read, never written.
func cutFilteredPage(p marketsPage[Pool], match poolsMatch, limit int, order timescale.MarketsOrder) ([]Pool, string) {
	idx := p.index
	if idx == nil {
		idx = poolsLegIndex(p.rows)
	}
	lists := make([][]int32, 0, len(match.lead))
	total := 0
	for _, f := range match.lead {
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
		if !match.keeps(p.rows[row]) {
			continue
		}
		if len(out) == limit {
			return out, poolCursor(order, out[limit-1])
		}
		out = append(out, p.rows[row])
	}
}

func poolCursor(order timescale.MarketsOrder, p Pool) string {
	return timescale.PageCursor(order, p.Source+"|"+p.Base+"|"+p.Quote, p.Volume24hUSD)
}
