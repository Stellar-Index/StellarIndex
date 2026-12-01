package v1

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/api/swrverdict"
	"github.com/Stellar-Index/StellarIndex/internal/canonical"
	"github.com/Stellar-Index/StellarIndex/internal/obs"
	"github.com/Stellar-Index/StellarIndex/internal/sources/external"
	"github.com/Stellar-Index/StellarIndex/internal/storage/timescale"
)

// CachedMarketsReader wraps [MarketsReader] with a per-key TTL cache and single-flight; served row slices are one-level COPIES, so callers may REPLACE a field but never write THROUGH a pointer or slice field.
type CachedMarketsReader struct {
	// logger sinks a panic recovered in a detached refresh goroutine. It is the process default
	// because the reader wrappers are built before the API Server exists; the load-bearing signal
	// is stellarindex_worker_panics_total, which worker.Report moves regardless of the sink.
	logger *slog.Logger

	upstream MarketsReader
	ttl      time.Duration
	now      func() time.Time

	mu      sync.Mutex
	entries map[string]*marketsCacheEntry

	// fills holds one token per cold fill or non-head refresh in flight; see marketsFillSlots.
	fills chan struct{}
	// refreshes holds one token per head-page refresh, or head-page cold fill finding fills full, in flight.
	refreshes chan struct{}

	// sparks caches the per-listing sparkline batch, which adds ~200 ms to a /v1/markets page on r1.
	sparks *swrCache[map[string][]timescale.PairVolumePoint]
}

// marketsCacheMaxEntries bounds the map: keys carry client-controlled parts (cursor, q, asset ids), so uncapped one caller could exhaust
// memory.
const marketsCacheMaxEntries = 4096

// evictOldestMarketsEntry drops the oldest-filled entry at capacity; caller holds the mutex. In-flight entries are never evicted (waiters
// orphaned).
func evictOldestMarketsEntry(m map[string]*marketsCacheEntry) {
	if len(m) < marketsCacheMaxEntries {
		return
	}
	var (
		oldestKey string
		oldestAt  time.Time
	)
	for k, e := range m {
		if e.at.IsZero() || e.head {
			continue // head keys are a bounded set; evicting one would send it back to a cold fill
		}
		if oldestKey == "" || e.at.Before(oldestAt) {
			oldestKey, oldestAt = k, e.at
		}
	}
	if oldestKey != "" {
		delete(m, oldestKey)
	}
}

type marketsCacheEntry struct {
	at     time.Time
	flight chan struct{}
	head   bool // a [marketsHeadKey] page

	pairs  []Market
	pools  []Pool
	cursor string

	// err is set by the leader before close(flight) on a failing upstream call. Waiters hold the
	// SAME entry they joined, so even after the leader removes it from the map (errors are not
	// cached) they read entry.err instead of nil-dereferencing a missing entry.
	err error
	// refreshFailed: the last refresh of a filled entry failed or panicked, so it is a last-good copy until one succeeds.
	refreshFailed bool
	// flightAt is when the SWR refresh in flight started; it, not the rows' age, says whether that refresh has overrun.
	flightAt time.Time
}

// marketsServedStaleLocked is the flags.stale verdict for a filled entry served past ttl: [swrverdict.Stale], or no refresh in
// flight (every slot was busy). A failed, overrun or refused refresh makes it a last-good copy, reported on ctx through
// [reportDegradedRead]; a refresh this ask started or one in flight within budget leaves it stale only. Caller holds c.mu.
func (c *CachedMarketsReader) marketsServedStaleLocked(ctx context.Context, e *marketsCacheEntry) bool {
	cause := lastGoodCause(e.refreshFailed, e.flight != nil, c.now().Sub(e.flightAt), marketsRefreshBudget)
	if cause == "" && e.flight == nil {
		cause = obs.DegradedRefreshRefused // no slot was free, so nothing is refreshing this copy
	}
	reportDegradedRead(ctx, cause)
	return e.refreshFailed || e.flight == nil || swrverdict.Stale(c.now().Sub(e.at), c.ttl, marketsRefreshBudget, false)
}

// NewCachedMarketsReader wraps upstream with a TTL cache (ttl=0 disables); the 30s production default is tighter than sources_stats's 60s because /v1/markets is the front page.
func NewCachedMarketsReader(upstream MarketsReader, ttl time.Duration) *CachedMarketsReader {
	return &CachedMarketsReader{
		logger:    slog.Default(),
		upstream:  upstream,
		ttl:       ttl,
		now:       time.Now,
		entries:   map[string]*marketsCacheEntry{},
		fills:     make(chan struct{}, marketsFillSlots),
		refreshes: make(chan struct{}, marketsHeadRefreshSlots),
		sparks:    newSWRCache[map[string][]timescale.PairVolumePoint](nil, "markets", "api-markets-sparkline-fill", ttl, marketsSparklineMaxEntries),
	}
}

// marketsFillSlots caps detached page scans in flight. A scan outlives its request for up to marketsRefreshBudget and its key carries
// a client-chosen cursor, so uncapped, abandoned requests could hold every serving-pool connection.
const marketsFillSlots = 6

// marketsHeadRefreshSlots reserves refreshes for the bounded set of head pages ([marketsHeadKey]) so client-chosen keys holding every
// fill slot cannot freeze them stale; at most marketsFillSlots + marketsHeadRefreshSlots (8) page scans run at once.
const marketsHeadRefreshSlots = 2

// errMarketsFillBusy is a cold miss that found every fill slot taken: nothing was read, so the caller answers a retryable 503.
var errMarketsFillBusy = errors.New("markets cache: all fill slots busy")

// marketsKeyClass is the slot class of a cached page key.
type marketsKeyClass uint8

const (
	marketsKeyClient  marketsKeyClass = iota // client-chosen: shared pool only
	marketsKeyHead                           // a [marketsHeadKey] page: reserved refreshes, never evicted
	marketsKeyDexHead                        // the DEX-wide head page: also the only key a cold fill may take a reserved slot for
)

func (k marketsKeyClass) head() bool { return k != marketsKeyClient }

// marketsKeyClassOf classes a page key. Per-source heads stay off the reserved pool on a cold fill: ?source= is the caller's choice,
// so after a restart a client could otherwise spend both reserved slots on cold fills.
func marketsKeyClassOf(head bool, sources ...string) marketsKeyClass {
	switch {
	case !head:
		return marketsKeyClient
	case len(sources) == 0 || slices.Equal(slices.Sorted(slices.Values(sources)), DexSourceNames()):
		return marketsKeyDexHead
	default:
		return marketsKeyHead
	}
}

// takeColdSlot takes a cold-fill slot without waiting and returns its pool, nil when none is free. The DEX-wide head page falls back to
// the reserved pool, so client keys holding every shared slot cannot 503 it after a restart.
func (c *CachedMarketsReader) takeColdSlot(k marketsKeyClass) chan struct{} {
	if trySlot(c.fills) {
		return c.fills
	}
	if k == marketsKeyDexHead && trySlot(c.refreshes) {
		return c.refreshes
	}
	return nil
}

// refreshSlots is the pool a stale entry's refresh draws from: the reserved one for a head page, the shared one otherwise.
func (c *CachedMarketsReader) refreshSlots(head bool) chan struct{} {
	if head {
		return c.refreshes
	}
	return c.fills
}

// marketsHeadKey reports a first page at the head limit with no client-chosen free text, the key set the prewarm warms. sources must
// name registered venues, one or all DEXes, so the set stays small whatever callers send.
func marketsHeadKey(cursor string, fetch int, sources ...string) bool {
	if cursor != "" || fetch != marketsHeadLimit {
		return false
	}
	for _, s := range sources {
		if _, ok := external.Registry[s]; !ok {
			return false
		}
	}
	return len(sources) <= 1 || slices.Equal(slices.Sorted(slices.Values(sources)), DexSourceNames())
}

func trySlot(slots chan struct{}) bool {
	select {
	case slots <- struct{}{}:
		return true
	default:
		return false
	}
}

// holdingSlot wraps a page fill so its slot is returned to slots when the scan ends, panic included.
func holdingSlot[T any](slots chan struct{}, upstream func(context.Context) (marketsPage[T], error)) func(context.Context) (marketsPage[T], error) {
	return func(ctx context.Context) (marketsPage[T], error) {
		defer func() { <-slots }()
		return upstream(ctx)
	}
}

// marketsSparklineMaxEntries bounds the sparkline cache; keys are the pair sets of served listing pages.
const marketsSparklineMaxEntries = 128

// PairMarket passes through uncached.
func (c *CachedMarketsReader) PairMarket(ctx context.Context, base, quote canonical.Asset) (Market, bool, error) {
	return c.upstream.PairMarket(ctx, base, quote)
}

// GetPairsVolumeHistory24hBatch is GetPairsVolumeHistory24hBatchAt without the staleness bit.
func (c *CachedMarketsReader) GetPairsVolumeHistory24hBatch(ctx context.Context, pairs [][2]string) (map[string][]timescale.PairVolumePoint, error) {
	hist, _, err := c.GetPairsVolumeHistory24hBatchAt(ctx, pairs)
	return hist, err
}

// GetPairsVolumeHistory24hBatchAt caches one batch per pair set and reports whether the served batch is past its TTL. The
// returned map is shared: callers read it, never write it.
func (c *CachedMarketsReader) GetPairsVolumeHistory24hBatchAt(ctx context.Context, pairs [][2]string) (map[string][]timescale.PairVolumePoint, bool, error) {
	if c.ttl <= 0 {
		hist, err := c.upstream.GetPairsVolumeHistory24hBatch(ctx, pairs)
		return hist, false, err
	}
	keys := make([]string, len(pairs))
	for i, p := range pairs {
		keys[i] = p[0] + "|" + p[1]
	}
	sort.Strings(keys)
	key := strings.Join(keys, ",")
	hist, _, stale, err := c.sparks.get(ctx, "pairs_volume_24h", key, func(ctx context.Context) (map[string][]timescale.PairVolumePoint, error) {
		return c.upstream.GetPairsVolumeHistory24hBatch(ctx, pairs)
	})
	if err == nil {
		reportDegradedRead(ctx, c.sparks.lastGood(key, cacheFillBudget))
	}
	return hist, stale, err
}

// FirstTradeBatch passes through uncached: inception is immutable and the call is opt-in via ?include=inception.
func (c *CachedMarketsReader) FirstTradeBatch(ctx context.Context, pairs [][2]string) (map[string]time.Time, error) {
	return c.upstream.FirstTradeBatch(ctx, pairs)
}

// DistinctPairsExt is cached in the plain [MarketsReader] shape, dropping the staleness meta DistinctPairsExtAt surfaces.
func (c *CachedMarketsReader) DistinctPairsExt(ctx context.Context, cursor string, limit int, order timescale.MarketsOrder) ([]Market, string, error) {
	rows, next, _, _, err := c.DistinctPairsExtAt(ctx, cursor, limit, order)
	return rows, next, err
}

// DistinctPairsExtAt is DistinctPairsExt plus the rows' observed-at time and staleness so /v1/markets stamps an honest as_of; observedAt is zero when the cache is disabled.
func (c *CachedMarketsReader) DistinctPairsExtAt(ctx context.Context, cursor string, limit int, order timescale.MarketsOrder) ([]Market, string, time.Time, bool, error) {
	if c.ttl <= 0 {
		rows, next, err := c.upstream.DistinctPairsExt(ctx, cursor, limit, order)
		return rows, next, time.Time{}, false, err
	}
	fetch := headLimit(cursor, limit)
	key := newCacheKey("DistinctPairsExt").str(cursor).int(fetch).order(int(order)).build()
	rows, next, at, stale, err := c.fetchPairs(ctx, "distinct_pairs", key, marketsKeyClassOf(marketsHeadKey(cursor, fetch)), func(ctx context.Context) ([]Market, string, error) {
		return c.upstream.DistinctPairsExt(ctx, cursor, fetch, order)
	})
	rows, next = sliceHead(rows, next, limit, func(m Market) string {
		return timescale.PageCursor(order, m.Base+"|"+m.Quote, m.Volume24hUSD)
	})
	return rows, next, at, stale, err
}

// SourceMarkets — cached. See DistinctPairsExt re: dropped staleness meta.
func (c *CachedMarketsReader) SourceMarkets(ctx context.Context, source, cursor string, limit int, order timescale.MarketsOrder) ([]Market, string, error) {
	rows, next, _, _, err := c.SourceMarketsAt(ctx, source, cursor, limit, order)
	return rows, next, err
}

// SourceMarketsAt is SourceMarkets plus observed-at and staleness meta; see DistinctPairsExtAt.
func (c *CachedMarketsReader) SourceMarketsAt(ctx context.Context, source, cursor string, limit int, order timescale.MarketsOrder) ([]Market, string, time.Time, bool, error) {
	if c.ttl <= 0 {
		rows, next, err := c.upstream.SourceMarkets(ctx, source, cursor, limit, order)
		return rows, next, time.Time{}, false, err
	}
	key := newCacheKey("SourceMarkets").str(source).str(cursor).int(limit).order(int(order)).build()
	class := marketsKeyClassOf(source != "" && marketsHeadKey(cursor, limit, source), source)
	return c.fetchPairs(ctx, "source_markets", key, class, func(ctx context.Context) ([]Market, string, error) {
		return c.upstream.SourceMarkets(ctx, source, cursor, limit, order)
	})
}

// AssetMarkets — cached. See DistinctPairsExt re: dropped staleness meta.
func (c *CachedMarketsReader) AssetMarkets(ctx context.Context, asset, cursor string, limit int, order timescale.MarketsOrder) ([]Market, string, error) {
	rows, next, _, _, err := c.AssetMarketsAt(ctx, asset, cursor, limit, order)
	return rows, next, err
}

// AssetMarketsAt is AssetMarkets plus observed-at and staleness meta; see DistinctPairsExtAt.
func (c *CachedMarketsReader) AssetMarketsAt(ctx context.Context, asset, cursor string, limit int, order timescale.MarketsOrder) ([]Market, string, time.Time, bool, error) {
	if c.ttl <= 0 {
		rows, next, err := c.upstream.AssetMarkets(ctx, asset, cursor, limit, order)
		return rows, next, time.Time{}, false, err
	}
	key := newCacheKey("AssetMarkets").str(asset).str(cursor).int(limit).order(int(order)).build()
	return c.fetchPairs(ctx, "asset_markets", key, marketsKeyClient, func(ctx context.Context) ([]Market, string, error) {
		return c.upstream.AssetMarkets(ctx, asset, cursor, limit, order)
	})
}

// AllPools is cached; the Sources filter is a SET that [cacheKey.strSet] sorts into the key so prewarm and handler share a slot.
func (c *CachedMarketsReader) AllPools(ctx context.Context, filter timescale.PoolsFilter, cursor string, limit int, order timescale.MarketsOrder) ([]Pool, string, error) {
	rows, next, _, _, err := c.AllPoolsStale(ctx, filter, cursor, limit, order)
	return rows, next, err
}

// AllPoolsStale is AllPools plus the rows' observed-at and whether they came from the stale-while-revalidate branch (see poolsStaleReader).
func (c *CachedMarketsReader) AllPoolsStale(ctx context.Context, filter timescale.PoolsFilter, cursor string, limit int, order timescale.MarketsOrder) ([]Pool, string, time.Time, bool, error) {
	if c.ttl <= 0 {
		rows, next, err := c.upstream.AllPools(ctx, filter, cursor, limit, order)
		return rows, next, time.Time{}, false, err
	}
	if poolsSnapshotServes(filter, cursor, limit, order) {
		return c.poolsFromSnapshot(ctx, filter, limit, order)
	}
	fetch := headLimit(cursor, limit)
	key := newCacheKey("AllPools").
		strSet(filter.Sources).
		str(filter.Base).str(filter.Quote).str(filter.Asset).
		str(cursor).int(fetch).order(int(order)).build()
	head := filter.Base == "" && filter.Quote == "" && filter.Asset == "" && marketsHeadKey(cursor, fetch, filter.Sources...)
	return c.fetchPools(ctx, "all_pools", key, marketsKeyClassOf(head, filter.Sources...), func(ctx context.Context) ([]Pool, string, error) {
		return c.upstream.AllPools(ctx, filter, cursor, fetch, order)
	}, func(rows []Pool, next string) ([]Pool, string) {
		return sliceHead(slices.Clone(rows), next, limit, func(p Pool) string { return poolCursor(order, p) })
	})
}

// poolsSnapshotServes reports a request cut from the DEX-wide pools snapshot: a first volume-ordered page of every DEX, unfiltered
// or by asset. Ties and pagination match the store's because the store's order is total and the snapshot keeps it.
func poolsSnapshotServes(filter timescale.PoolsFilter, cursor string, limit int, order timescale.MarketsOrder) bool {
	return cursor == "" && order == timescale.MarketsOrderVolume24hDesc && limit >= 1 && limit <= 500 &&
		filter.Base == "" && filter.Quote == "" && marketsKeyClassOf(true, filter.Sources...) == marketsKeyDexHead
}

// poolsFromSnapshot serves a [poolsSnapshotServes] request from one cached every-row listing, so each asset's page costs an in-memory
// filter rather than its own scan and every asset shares one fill and one refresh.
func (c *CachedMarketsReader) poolsFromSnapshot(ctx context.Context, filter timescale.PoolsFilter, limit int, order timescale.MarketsOrder) ([]Pool, string, time.Time, bool, error) {
	sources := filter.Sources
	key := newCacheKey("AllPools").strSet(sources).str("").str("").str("").str("").int(timescale.PoolsLimitAll).order(int(order)).build()
	match := poolsAssetMatch(filter.Asset)
	return c.fetchPools(ctx, "all_pools", key, marketsKeyDexHead, func(ctx context.Context) ([]Pool, string, error) {
		return c.upstream.AllPools(ctx, timescale.PoolsFilter{Sources: sources}, "", timescale.PoolsLimitAll, order)
	}, func(rows []Pool, _ string) ([]Pool, string) {
		out := make([]Pool, 0, min(limit, len(rows)))
		for _, p := range rows {
			if !match(p) {
				continue
			}
			if len(out) == limit {
				return out, poolCursor(order, out[limit-1])
			}
			out = append(out, p)
		}
		return out, ""
	})
}

// poolsAssetMatch is the store's asset predicate (either leg in the asset's alias forms) over served rows; "" matches every row.
func poolsAssetMatch(asset string) func(Pool) bool {
	if asset == "" {
		return func(Pool) bool { return true }
	}
	forms := []string{asset}
	if a, err := canonical.ParseAsset(asset); err == nil {
		forms = canonical.AssetAliasStrings(a)
	}
	set := make(map[string]bool, len(forms))
	for _, f := range forms {
		set[f] = true
	}
	return func(p Pool) bool { return set[p.Base] || set[p.Quote] }
}

func poolCursor(order timescale.MarketsOrder, p Pool) string {
	return timescale.PageCursor(order, p.Source+"|"+p.Base+"|"+p.Quote, p.Volume24hUSD)
}

// marketsHeadLimit is the single first-page slot per listing: every first page up to it is sliced from one scan, since the
// scan aggregates the whole 14-day window whatever the LIMIT.
const marketsHeadLimit = 200

// headLimit is the limit to fetch and key on: marketsHeadLimit for a first page within it, else the caller's own.
func headLimit(cursor string, limit int) int {
	if cursor == "" && limit >= 1 && limit <= marketsHeadLimit {
		return marketsHeadLimit
	}
	return limit
}

// sliceHead trims a head-slot page to limit, re-deriving the next cursor from the last row kept.
func sliceHead[T any](rows []T, next string, limit int, cursorOf func(T) string) ([]T, string) {
	if limit < 1 || len(rows) <= limit {
		return rows, next
	}
	return rows[:limit], cursorOf(rows[limit-1])
}

// marketsRefreshBudget bounds the off-request SWR refresh; it must exceed the worst-case contended AllPools/DistinctPairs scan. It
// also caps the stale bound: a page is flagged once older than ttl+min(ttl, budget), 60s at the 30s TTL, when its refresh is late.
const marketsRefreshBudget = 30 * time.Second

// fetchPairs is the TTL + single-flight + stale-while-revalidate loop for pair methods (`op` is the metric label); observedAt/stale keep
// stale serves honest.
// Rows are always cloned, even to the cold leader; the clone runs outside the mutex since stored backing arrays are never rewritten.
func (c *CachedMarketsReader) fetchPairs(
	ctx context.Context,
	op, key string,
	class marketsKeyClass,
	upstream func(context.Context) ([]Market, string, error),
) ([]Market, string, time.Time, bool, error) {
	c.mu.Lock()
	e, ok := c.entries[key]

	// (A) Fresh hit.
	if ok && e.flight == nil && c.now().Sub(e.at) < c.ttl {
		out, next, at := e.pairs, e.cursor, e.at
		c.mu.Unlock()
		obs.APICacheOpsTotal.WithLabelValues("markets", op, "hit").Inc()
		return slices.Clone(out), next, at, false, nil
	}

	// (A') Stale-while-revalidate. A prior SUCCESSFUL fetch exists (e.at non-zero; failed cold
	// fetches delete the entry) but is expired. Serve it immediately and kick exactly one
	// background refresh; nobody waits on upstream. Rows keep their ORIGINAL e.at so as_of
	// stays true; stale per marketsServedStaleLocked.
	if ok && !e.at.IsZero() {
		out, next, at := e.pairs, e.cursor, e.at
		if slots := c.refreshSlots(class.head()); e.flight == nil && trySlot(slots) {
			done := make(chan struct{})
			e.flight, e.flightAt = done, c.now()
			entry := e
			stale := c.marketsServedStaleLocked(ctx, e)
			c.mu.Unlock()
			obs.APICacheOpsTotal.WithLabelValues("markets", op, "stale").Inc()
			//nolint:gosec,contextcheck // G118 / contextcheck: intentional detached fill; see runDetachedFill.
			go runDetachedFill(c.logger, "api-markets-pairs-refresh", marketsRefreshBudget, done, holdingSlot(slots, marketsPageFill(upstream)), c.settlePairs(op, key, entry))
			return slices.Clone(out), next, at, stale, nil
		}
		stale := c.marketsServedStaleLocked(ctx, e)
		c.mu.Unlock()
		obs.APICacheOpsTotal.WithLabelValues("markets", op, "stale").Inc()
		return slices.Clone(out), next, at, stale, nil
	}

	// (B)/(C) Cold: no prior success to serve. Join or start the fill, then wait on it OR this
	// caller's ctx. The fill runs detached (runDetachedFill), so one caller's abort cannot fail
	// the others or leave the key unfilled. The entry pointer is captured so result/err is read
	// off the SAME struct we joined, surviving the fill's delete-on-error.
	entry, leader, slots := c.joinOrStartColdLocked(e, ok, key, class)
	if entry == nil {
		c.mu.Unlock()
		obs.APICacheOpsTotal.WithLabelValues("markets", op, "busy").Inc()
		return nil, "", time.Time{}, false, errMarketsFillBusy
	}
	if leader {
		//nolint:gosec,contextcheck // G118 / contextcheck: intentional detached fill; see runDetachedFill.
		go runDetachedFill(c.logger, "api-markets-pairs-refresh", marketsRefreshBudget, entry.flight, holdingSlot(slots, marketsPageFill(upstream)), c.settlePairs(op, key, entry))
	}
	ch := entry.flight
	c.mu.Unlock()
	if leader {
		obs.APICacheOpsTotal.WithLabelValues("markets", op, "miss").Inc()
	}
	select {
	case <-ch:
		c.mu.Lock()
		rows, cursor, at, err := entry.pairs, entry.cursor, entry.at, entry.err
		c.mu.Unlock()
		if err != nil {
			if !leader {
				obs.APICacheOpsTotal.WithLabelValues("markets", op, "miss").Inc()
			}
			return nil, "", time.Time{}, false, err
		}
		if !leader {
			obs.APICacheOpsTotal.WithLabelValues("markets", op, "hit").Inc()
		}
		return slices.Clone(rows), cursor, at, false, nil
	case <-ctx.Done():
		return nil, "", time.Time{}, false, ctx.Err()
	}
}

// joinOrStartColdLocked returns key's in-flight cold entry or installs a fresh one (leader=true) the caller must fill; nil when a
// fresh fill is needed and no slot is free. A leader gets the pool its slot came from. Caller holds c.mu.
func (c *CachedMarketsReader) joinOrStartColdLocked(e *marketsCacheEntry, ok bool, key string, class marketsKeyClass) (*marketsCacheEntry, bool, chan struct{}) {
	if ok && e.flight != nil {
		return e, false, nil
	}
	slots := c.takeColdSlot(class)
	if slots == nil {
		return nil, false, nil
	}
	entry := &marketsCacheEntry{flight: make(chan struct{}), head: class.head()}
	evictOldestMarketsEntry(c.entries)
	c.entries[key] = entry
	return entry, true, slots
}

// settleFailedFillLocked keeps serving a prior value on failure (retry next request); cold, it hands err to waiters and drops the entry.
// Caller holds c.mu.
func (c *CachedMarketsReader) settleFailedFillLocked(op, key string, entry *marketsCacheEntry, err error) {
	entry.flight = nil
	if !entry.at.IsZero() {
		entry.refreshFailed = true
		obs.APICacheOpsTotal.WithLabelValues("markets", op, "refresh_error").Inc()
		c.logger.Warn("cache refresh failed; serving stale value", "cache", "markets", "op", op, "key", key, "err", err)
		return
	}
	entry.err = err
	if c.entries[key] == entry {
		delete(c.entries, key)
	}
}

// marketsPage carries one upstream page through runDetachedFill.
type marketsPage[T any] struct {
	rows   []T
	cursor string
}

// marketsPageFill adapts a (rows, cursor, err) upstream to runDetachedFill.
func marketsPageFill[T any](upstream func(context.Context) ([]T, string, error)) func(context.Context) (marketsPage[T], error) {
	return func(ctx context.Context) (marketsPage[T], error) {
		rows, cursor, err := upstream(ctx)
		return marketsPage[T]{rows, cursor}, err
	}
}

// settlePairs applies a fetchPairs fill (cold or SWR) to entry.
func (c *CachedMarketsReader) settlePairs(op, key string, entry *marketsCacheEntry) func(marketsPage[Market], error) {
	return func(page marketsPage[Market], err error) {
		c.mu.Lock()
		defer c.mu.Unlock()
		if err != nil {
			c.settleFailedFillLocked(op, key, entry, err)
			return
		}
		entry.at = c.now()
		entry.pairs = page.rows
		entry.cursor = page.cursor
		entry.flight, entry.refreshFailed = nil, false
	}
}

// fetchPools mirrors fetchPairs (SWR included) for AllPools; the ~8s per-source scan can't be made cheap, so SWR moves it off the request
// path. view cuts the served page from the stored rows, which it must not write; it runs outside the mutex for the same reason a clone does.
func (c *CachedMarketsReader) fetchPools(
	ctx context.Context,
	op, key string,
	class marketsKeyClass,
	upstream func(context.Context) ([]Pool, string, error),
	view func(rows []Pool, next string) ([]Pool, string),
) ([]Pool, string, time.Time, bool, error) {
	c.mu.Lock()
	e, ok := c.entries[key]

	// (A) Fresh hit.
	if ok && e.flight == nil && c.now().Sub(e.at) < c.ttl {
		out, next, at := e.pools, e.cursor, e.at
		c.mu.Unlock()
		obs.APICacheOpsTotal.WithLabelValues("markets", op, "hit").Inc()
		out, next = view(out, next)
		return out, next, at, false, nil
	}

	// (A') Stale-while-revalidate.
	if ok && !e.at.IsZero() {
		out, next, at := e.pools, e.cursor, e.at
		if slots := c.refreshSlots(class.head()); e.flight == nil && trySlot(slots) {
			done := make(chan struct{})
			e.flight, e.flightAt = done, c.now()
			entry := e
			stale := c.marketsServedStaleLocked(ctx, e)
			c.mu.Unlock()
			obs.APICacheOpsTotal.WithLabelValues("markets", op, "stale").Inc()
			//nolint:gosec,contextcheck // G118 / contextcheck: intentional detached fill; see runDetachedFill.
			go runDetachedFill(c.logger, "api-markets-pools-refresh", marketsRefreshBudget, done, holdingSlot(slots, marketsPageFill(upstream)), c.settlePools(op, key, entry))
			out, next = view(out, next)
			return out, next, at, stale, nil
		}
		stale := c.marketsServedStaleLocked(ctx, e)
		c.mu.Unlock()
		obs.APICacheOpsTotal.WithLabelValues("markets", op, "stale").Inc()
		out, next = view(out, next)
		return out, next, at, stale, nil
	}

	// (B)/(C) Cold: join or start a detached fill — see fetchPairs.
	entry, leader, slots := c.joinOrStartColdLocked(e, ok, key, class)
	if entry == nil {
		c.mu.Unlock()
		obs.APICacheOpsTotal.WithLabelValues("markets", op, "busy").Inc()
		return nil, "", time.Time{}, false, errMarketsFillBusy
	}
	if leader {
		//nolint:gosec,contextcheck // G118 / contextcheck: intentional detached fill; see runDetachedFill.
		go runDetachedFill(c.logger, "api-markets-pools-refresh", marketsRefreshBudget, entry.flight, holdingSlot(slots, marketsPageFill(upstream)), c.settlePools(op, key, entry))
	}
	ch := entry.flight
	c.mu.Unlock()
	if leader {
		obs.APICacheOpsTotal.WithLabelValues("markets", op, "miss").Inc()
	}
	select {
	case <-ch:
		c.mu.Lock()
		rows, cursor, at, err := entry.pools, entry.cursor, entry.at, entry.err
		c.mu.Unlock()
		if err != nil {
			if !leader {
				obs.APICacheOpsTotal.WithLabelValues("markets", op, "miss").Inc()
			}
			return nil, "", time.Time{}, false, err
		}
		if !leader {
			obs.APICacheOpsTotal.WithLabelValues("markets", op, "hit").Inc()
		}
		rows, cursor = view(rows, cursor)
		return rows, cursor, at, false, nil
	case <-ctx.Done():
		return nil, "", time.Time{}, false, ctx.Err()
	}
}

// settlePools is settlePairs for the Pool return type.
func (c *CachedMarketsReader) settlePools(op, key string, entry *marketsCacheEntry) func(marketsPage[Pool], error) {
	return func(page marketsPage[Pool], err error) {
		c.mu.Lock()
		defer c.mu.Unlock()
		if err != nil {
			c.settleFailedFillLocked(op, key, entry, err)
			return
		}
		entry.at = c.now()
		entry.pools = page.rows
		entry.cursor = page.cursor
		entry.flight, entry.refreshFailed = nil, false
	}
}
