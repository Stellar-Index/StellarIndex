package v1

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/canonical"
	"github.com/Stellar-Index/StellarIndex/internal/storage/timescale"
)

const (
	snapUSDC = "USDC-GA5ZSEJYB37JRC5AVCIA5MOP4RHTM335X2KGX3IHOJAPP5RE34K4KZVN"
	snapAQUA = "AQUA-GBNZILSTVQZ4R7IKQDGHYGY2QXL5QOFJYQMXPKWRRM5PAV7Y4M67AQUA"
	snapZero = "ZERO-GA5ZSEJYB37JRC5AVCIA5MOP4RHTM335X2KGX3IHOJAPP5RE34K4KZVN"
)

// orderedPoolsReader serves a fixed listing in the store's volume order (volume desc, null as 0, then source|base|quote asc) and
// applies the store's filters: a sources set, and an asset matching either leg in its alias forms. Snapshot reads (PoolsLimitAll)
// count in snapCalls, take snapDelay or block on gate when set, and fail with snapErr; every other read counts in pageCalls.
type orderedPoolsReader struct {
	fakeMarketsReader
	rows      []Pool
	snapCalls atomic.Int64
	pageCalls atomic.Int64
	gate      chan struct{}
	snapDelay time.Duration
	snapErr   error
}

func (r *orderedPoolsReader) calls() (snap, page int64) {
	return r.snapCalls.Load(), r.pageCalls.Load()
}

func newOrderedPoolsReader() *orderedPoolsReader {
	vol := func(s string) *string { return &s }
	rows := []Pool{
		{Source: "sdex", Base: "native", Quote: snapUSDC, Volume24hUSD: vol("100"), TradeCount24h: 9},
		{Source: "soroswap", Base: "native", Quote: snapUSDC, Volume24hUSD: vol("100"), VolumeLowerBound: true},
		{Source: "aquarius", Base: "native", Quote: snapUSDC, Volume24hUSD: vol("100"), LastPrice: vol("0.1")},
		{Source: "sdex", Base: snapAQUA, Quote: "native", Volume24hUSD: vol("50")},
		{Source: "soroswap", Base: snapAQUA, Quote: snapUSDC, Volume24hUSD: vol("50")},
		{Source: "comet", Base: "crypto:XLM", Quote: snapUSDC, Volume24hUSD: vol("7")},
		// Both legs are XLM forms: the merge must list it once.
		{Source: "aquarius", Base: "crypto:XLM", Quote: "native", Volume24hUSD: vol("7")},
		{Source: "phoenix", Base: snapAQUA, Quote: "native"},
		{Source: "sdex", Base: snapAQUA, Quote: snapUSDC},
	}
	for i := range 6 {
		rows = append(rows, Pool{Source: "sdex", Base: fmt.Sprintf("T%02d-GA5ZSEJYB37JRC5AVCIA5MOP4RHTM335X2KGX3IHOJAPP5RE34K4KZVN", i), Quote: "native", Volume24hUSD: vol("3")})
	}
	num := func(p Pool) int {
		if p.Volume24hUSD == nil {
			return 0
		}
		n, _ := strconv.Atoi(*p.Volume24hUSD)
		return n
	}
	sort.SliceStable(rows, func(i, j int) bool {
		if a, b := num(rows[i]), num(rows[j]); a != b {
			return a > b
		}
		return rows[i].Source+"|"+rows[i].Base+"|"+rows[i].Quote < rows[j].Source+"|"+rows[j].Base+"|"+rows[j].Quote
	})
	return &orderedPoolsReader{rows: rows}
}

func (r *orderedPoolsReader) AllPools(ctx context.Context, filter timescale.PoolsFilter, _ string, limit int, order timescale.MarketsOrder) ([]Pool, string, error) {
	if limit != timescale.PoolsLimitAll {
		r.pageCalls.Add(1)
	} else {
		r.snapCalls.Add(1)
		var delay <-chan time.Time
		if r.snapDelay > 0 {
			delay = time.After(r.snapDelay)
		}
		if r.gate != nil || delay != nil {
			select {
			case <-r.gate:
			case <-delay:
			case <-ctx.Done():
				return nil, "", ctx.Err()
			}
		}
		if r.snapErr != nil {
			return nil, "", r.snapErr
		}
	}
	var forms []string
	if filter.Asset != "" {
		a, err := canonical.ParseAsset(filter.Asset)
		if err != nil {
			return nil, "", err
		}
		forms = canonical.AssetAliasStrings(a)
	}
	out := []Pool{}
	for _, p := range r.rows {
		if len(filter.Sources) > 0 && !slices.Contains(filter.Sources, p.Source) {
			continue
		}
		if forms != nil && !slices.Contains(forms, p.Base) && !slices.Contains(forms, p.Quote) {
			continue
		}
		if limit != timescale.PoolsLimitAll && len(out) == limit {
			last := out[limit-1]
			return out, timescale.PageCursor(order, last.Source+"|"+last.Base+"|"+last.Quote, last.Volume24hUSD), nil
		}
		out = append(out, p)
	}
	return out, "", nil
}

var snapshotAssets = []string{"native", canonical.NativeSACContractID(), "crypto:XLM", snapUSDC, snapAQUA, snapZero, ""}

// A per-asset page cut from the DEX-wide snapshot is exactly the store's filtered page: same rows, order (ties included), fields,
// next cursor and flags, for every alias of XLM and for an asset with no pools.
func TestPoolsSnapshot_MatchesFilteredListing(t *testing.T) {
	ctx := context.Background()
	order := timescale.MarketsOrderVolume24hDesc
	direct := newOrderedPoolsReader()
	up := newOrderedPoolsReader()
	c := NewCachedMarketsReader(up, time.Minute)
	sources := DexSourceNames()
	nonEmpty := 0
	for _, asset := range snapshotAssets {
		for _, limit := range []int{1, 2, 3, 4, 5, 13, 100, 500} {
			filter := timescale.PoolsFilter{Sources: sources, Asset: asset}
			got, gotNext, _, stale, err := c.AllPoolsStale(ctx, filter, "", limit, order)
			if err != nil {
				t.Fatal(err)
			}
			want, wantNext, _ := direct.AllPools(ctx, filter, "", limit, order)
			if !reflect.DeepEqual(got, want) || gotNext != wantNext || stale {
				t.Errorf("asset=%q limit=%d: got %+v next %q stale %v, want %+v next %q", asset, limit, got, gotNext, stale, want, wantNext)
			}
			nonEmpty += len(got)
		}
	}
	if nonEmpty == 0 {
		t.Fatal("every page was empty; the comparison is vacuous")
	}
	if snap, page := up.calls(); snap != 1 || page != 0 {
		t.Errorf("upstream ran %d snapshot and %d per-key scans, want 1 snapshot scan for every asset and limit", snap, page)
	}
	if got, _, _ := direct.AllPools(ctx, timescale.PoolsFilter{Asset: snapZero}, "", 100, order); len(got) != 0 {
		t.Fatalf("fixture: %s should have no pools, got %d", snapZero, len(got))
	}
}

// Cold, concurrent asset pages for different assets join one snapshot fill: the listing query runs once, not once per asset.
func TestPoolsSnapshot_ConcurrentColdAssetsShareOneScan(t *testing.T) {
	ctx := context.Background()
	order := timescale.MarketsOrderVolume24hDesc
	up := newOrderedPoolsReader()
	up.snapDelay = 300 * time.Millisecond
	c := NewCachedMarketsReader(up, time.Minute)
	direct := newOrderedPoolsReader()

	const n = 200
	var done sync.WaitGroup
	done.Add(n)
	errs := make(chan error, n)
	for i := range n {
		go func() {
			defer done.Done()
			asset := fmt.Sprintf("Q%03d-GA5ZSEJYB37JRC5AVCIA5MOP4RHTM335X2KGX3IHOJAPP5RE34K4KZVN", i)
			if i < len(snapshotAssets)-1 {
				asset = snapshotAssets[i]
			}
			filter := timescale.PoolsFilter{Sources: DexSourceNames(), Asset: asset}
			got, next, err := c.AllPools(ctx, filter, "", 2, order)
			if err != nil {
				errs <- fmt.Errorf("asset=%q: %w", asset, err)
				return
			}
			want, wantNext, _ := direct.AllPools(ctx, filter, "", 2, order)
			if !reflect.DeepEqual(got, want) || next != wantNext {
				errs <- fmt.Errorf("asset=%q: got %+v next %q, want %+v next %q", asset, got, next, want, wantNext)
			}
		}()
	}
	done.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	if snap, page := up.calls(); snap != 1 || page != 0 {
		t.Errorf("%d cold asset pages ran %d snapshot and %d per-asset scans, want 1 and 0", n, snap, page)
	}
}

// A page whose deadline passes while the cold snapshot fill is still running answers the route's busy-listing error and starts
// no per-asset scan: a scan per waiting page is the stampede the snapshot exists to prevent.
func TestPoolsSnapshot_DeadlineOnRunningFillAnswersBusy(t *testing.T) {
	up := newOrderedPoolsReader()
	up.gate = make(chan struct{})
	defer close(up.gate)
	c := NewCachedMarketsReader(up, time.Minute)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	filter := timescale.PoolsFilter{Sources: DexSourceNames(), Asset: "native"}
	_, _, err := c.AllPools(ctx, filter, "", 100, timescale.MarketsOrderVolume24hDesc)
	if !errors.Is(err, errMarketsFillBusy) {
		t.Errorf("err = %v, want errMarketsFillBusy (503 Listing busy, Retry-After 5)", err)
	}
	if snap, page := up.calls(); snap != 1 || page != 0 {
		t.Errorf("ran %d snapshot and %d per-asset scans, want 1 and 0", snap, page)
	}
}

// When the snapshot cannot answer cleanly (its fill fails, or the stored copy is past its stale bound after a failed refresh), an
// asset page takes its own per-asset scan and answers exactly as before.
func TestPoolsSnapshot_UnavailableFallsBackToPerAssetScan(t *testing.T) {
	order := timescale.MarketsOrderVolume24hDesc
	cases := map[string]func(up *orderedPoolsReader, c *CachedMarketsReader){
		"fill fails": func(up *orderedPoolsReader, _ *CachedMarketsReader) { up.snapErr = errors.New("scan failed") },
		"past stale bound": func(_ *orderedPoolsReader, c *CachedMarketsReader) {
			if _, _, err := c.AllPools(context.Background(), timescale.PoolsFilter{Sources: DexSourceNames()}, "", 1, order); err != nil {
				t.Fatal(err)
			}
			c.mu.Lock()
			for _, e := range c.entries {
				e.at, e.refreshFailed = e.at.Add(-time.Hour), true
			}
			c.mu.Unlock()
		},
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			up := newOrderedPoolsReader()
			c := NewCachedMarketsReader(up, time.Minute)
			setup(up, c)
			snapBefore, _ := up.calls()
			ctx, rep := withReadReport(context.Background())
			filter := timescale.PoolsFilter{Sources: DexSourceNames(), Asset: "native"}
			got, next, _, stale, err := c.AllPoolsStale(ctx, filter, "", 2, order)
			if err != nil {
				t.Fatalf("asset page failed with the snapshot unavailable: %v", err)
			}
			want, wantNext, _ := newOrderedPoolsReader().AllPools(context.Background(), filter, "", 2, order)
			if !reflect.DeepEqual(got, want) || next != wantNext || stale || rep.degradedReason() != "" {
				t.Errorf("got %+v next %q stale %v degraded %q, want %+v next %q clean", got, next, stale, rep.degradedReason(), want, wantNext)
			}
			if snap, page := up.calls(); page != 1 || snap-snapBefore > 1 {
				t.Errorf("ran %d snapshot and %d per-asset scans, want at most 1 snapshot attempt and 1 per-asset scan", snap-snapBefore, page)
			}
		})
	}
}

// The unfiltered head page the prewarm asks for fills the same entry the handler's asset pages read: after it, an explorer
// asset page through the real handler reaches no database.
func TestPoolsSnapshot_PrewarmKeyServesHandlerAssetPages(t *testing.T) {
	up := newOrderedPoolsReader()
	c := NewCachedMarketsReader(up, time.Minute)
	if _, _, err := c.AllPools(context.Background(), timescale.PoolsFilter{Sources: DexSourceNames()}, "", 200, timescale.MarketsOrderVolume24hDesc); err != nil {
		t.Fatal(err)
	}
	h := New(Options{Markets: c}).Handler()
	for _, asset := range []string{"native", snapAQUA, snapZero} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/pools?asset="+asset+"&limit=100&order_by=volume_24h_usd_desc", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("asset=%s: status %d: %s", asset, rec.Code, rec.Body.String())
		}
		var env struct {
			Data []Pool `json:"data"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
			t.Fatal(err)
		}
		want, _, _ := newOrderedPoolsReader().AllPools(context.Background(), timescale.PoolsFilter{Asset: asset}, "", 100, timescale.MarketsOrderVolume24hDesc)
		if len(env.Data) != len(want) {
			t.Errorf("asset=%s: served %d rows, want %d", asset, len(env.Data), len(want))
		}
	}
	if snap, page := up.calls(); snap != 1 || page != 0 {
		t.Errorf("ran %d snapshot and %d per-asset scans, want only the prewarm's snapshot", snap, page)
	}
}
