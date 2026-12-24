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
// applies the store's filters: a sources set, an asset matching either leg, and base/quote as a pair in either order or one leg alone. Snapshot reads (PoolsLimitAll)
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
	is := func(want, leg string) bool {
		a, err := canonical.ParseAsset(want)
		return err == nil && slices.Contains(canonical.AssetAliasStrings(a), leg)
	}
	out := []Pool{}
	for _, p := range r.rows {
		if len(filter.Sources) > 0 && !slices.Contains(filter.Sources, p.Source) {
			continue
		}
		if filter.Asset != "" && !is(filter.Asset, p.Base) && !is(filter.Asset, p.Quote) {
			continue
		}
		if b, q := filter.Base, filter.Quote; b != "" && q != "" {
			if !(is(b, p.Base) && is(q, p.Quote)) && !(is(b, p.Quote) && is(q, p.Base)) {
				continue
			}
		} else if b != "" && !is(b, p.Base) || q != "" && !is(q, p.Quote) {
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

// snapshotFilters is every asset, base-only, quote-only and base+quote combination of snapshotAssets.
func snapshotFilters() []timescale.PoolsFilter {
	var out []timescale.PoolsFilter
	for _, a := range snapshotAssets {
		if a != "" {
			out = append(out, timescale.PoolsFilter{Sources: DexSourceNames(), Asset: a})
		}
		for _, b := range snapshotAssets {
			out = append(out, timescale.PoolsFilter{Sources: DexSourceNames(), Base: a, Quote: b})
		}
	}
	return out
}

// A filtered page cut from the DEX-wide snapshot is exactly the store's filtered page: same rows, order (ties included), fields,
// next cursor and flags, for every alias of XLM and for an asset with no pools.
func TestPoolsSnapshot_MatchesFilteredListing(t *testing.T) {
	ctx := context.Background()
	order := timescale.MarketsOrderVolume24hDesc
	direct := newOrderedPoolsReader()
	up := newOrderedPoolsReader()
	c := NewCachedMarketsReader(up, time.Minute)
	nonEmpty := 0
	for _, filter := range snapshotFilters() {
		for _, limit := range []int{1, 2, 3, 4, 5, 13, 100, 500} {
			got, gotNext, _, stale, err := c.AllPoolsStale(ctx, filter, "", limit, order)
			if err != nil {
				t.Fatal(err)
			}
			want, wantNext, _ := direct.AllPools(ctx, filter, "", limit, order)
			if !reflect.DeepEqual(got, want) || gotNext != wantNext || stale {
				t.Errorf("filter=%+v limit=%d: got %+v next %q stale %v, want %+v next %q", filter, limit, got, gotNext, stale, want, wantNext)
			}
			nonEmpty += len(got)
		}
	}
	if nonEmpty == 0 {
		t.Fatal("every page was empty; the comparison is vacuous")
	}
	if snap, page := up.calls(); snap != 1 || page != 0 {
		t.Errorf("upstream ran %d snapshot and %d per-key scans, want 1 snapshot scan for every filter and limit", snap, page)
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
	for _, filter := range snapshotFallbackFilters() {
		_, _, err := c.AllPools(ctx, filter, "", 100, timescale.MarketsOrderVolume24hDesc)
		if !errors.Is(err, errMarketsFillBusy) {
			t.Errorf("%+v: err = %v, want errMarketsFillBusy (503 Listing busy, Retry-After 5)", filter, err)
		}
	}
	if snap, page := up.calls(); snap != 1 || page != 0 {
		t.Errorf("ran %d snapshot and %d per-asset scans, want 1 and 0", snap, page)
	}
}

// With no snapshot stored and its fill failing, a page takes its own scan and answers exactly as before.
func TestPoolsSnapshot_FailedColdFillFallsBackToPerKeyScan(t *testing.T) {
	order := timescale.MarketsOrderVolume24hDesc
	for i, filter := range snapshotFallbackFilters() {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			up := newOrderedPoolsReader()
			up.snapErr = errors.New("scan failed")
			c := NewCachedMarketsReader(up, time.Minute)
			ctx, rep := withReadReport(context.Background())
			got, next, _, stale, err := c.AllPoolsStale(ctx, filter, "", 2, order)
			if err != nil {
				t.Fatalf("page failed with the snapshot unavailable: %v", err)
			}
			want, wantNext, _ := newOrderedPoolsReader().AllPools(context.Background(), filter, "", 2, order)
			if !reflect.DeepEqual(got, want) || next != wantNext || stale || rep.degradedReason() != "" {
				t.Errorf("got %+v next %q stale %v degraded %q, want %+v next %q clean", got, next, stale, rep.degradedReason(), want, wantNext)
			}
			if snap, page := up.calls(); page != 1 || snap != 1 {
				t.Errorf("ran %d snapshot and %d per-key scans, want 1 and 1", snap, page)
			}
		})
	}
}

// snapshotFallbackFilters is one filter of each kind the snapshot serves.
func snapshotFallbackFilters() []timescale.PoolsFilter {
	src := DexSourceNames()
	return []timescale.PoolsFilter{
		{Sources: src, Asset: "native"},
		{Sources: src, Base: snapAQUA},
		{Sources: src, Quote: snapUSDC},
		{Sources: src, Base: snapUSDC, Quote: "native"},
	}
}

// A stored snapshot answers every filtered page whatever its age and whatever the database does, with its own as_of, the unfiltered
// page's stale and degraded verdicts, and no scan per page; the first request starts its refresh.
func TestPoolsSnapshot_StoredCopyAnswersThroughRefreshTrouble(t *testing.T) {
	order := timescale.MarketsOrderVolume24hDesc
	for name, tc := range map[string]struct {
		age    time.Duration
		failed bool
		down   error
	}{
		"idle past the stale bound":  {age: time.Hour},
		"refresh failed, still down": {age: 2 * time.Minute, failed: true, down: errors.New("db down")},
	} {
		for i, filter := range snapshotFallbackFilters() {
			t.Run(fmt.Sprintf("%s/%d", name, i), func(t *testing.T) {
				unfiltered := timescale.PoolsFilter{Sources: DexSourceNames()}
				serve := func(f timescale.PoolsFilter) (rows []Pool, next string, at, storedAt time.Time, stale bool, degraded string, snaps int64) {
					up := newOrderedPoolsReader()
					c := NewCachedMarketsReader(up, time.Minute)
					if _, _, err := c.AllPools(context.Background(), unfiltered, "", 1, order); err != nil {
						t.Fatal(err)
					}
					up.gate, up.snapErr = make(chan struct{}), tc.down
					c.mu.Lock()
					e := c.entries[poolsSnapshotKey(DexSourceNames(), order)]
					e.at, e.refreshFailed = e.at.Add(-tc.age), tc.failed
					storedAt = e.at
					c.mu.Unlock()
					ctx, rep := withReadReport(context.Background())
					rows, next, at, stale, err := c.AllPoolsStale(ctx, f, "", 2, order)
					if err != nil {
						t.Fatalf("%+v: %v, want the stored copy", f, err)
					}
					close(up.gate)
					for deadline := time.Now().Add(5 * time.Second); snaps < 2 && time.Now().Before(deadline); time.Sleep(time.Millisecond) {
						snaps, _ = up.calls()
					}
					if _, page := up.calls(); page != 0 {
						t.Errorf("%+v ran %d per-key scans, want 0", f, page)
					}
					return rows, next, at, storedAt, stale, rep.degradedReason(), snaps
				}
				_, _, _, _, wantStale, wantDegraded, _ := serve(unfiltered)
				rows, next, at, storedAt, stale, degraded, snaps := serve(filter)
				want, wantNext, _ := newOrderedPoolsReader().AllPools(context.Background(), filter, "", 2, order)
				if !reflect.DeepEqual(rows, want) || next != wantNext || !at.Equal(storedAt) {
					t.Errorf("got %+v next %q as of %v, want %+v next %q as of %v", rows, next, at, want, wantNext, storedAt)
				}
				if !stale || stale != wantStale || degraded != wantDegraded {
					t.Errorf("stale %v degraded %q, want the unfiltered page's %v and %q", stale, degraded, wantStale, wantDegraded)
				}
				if snaps != 2 {
					t.Errorf("snapshot scans = %d, want the fill and one refresh", snaps)
				}
			})
		}
	}
}

// The unfiltered head page the prewarm asks for fills the same entry the handler's filtered pages read: after it, an explorer
// asset or pair page through the real handler reaches no database.
func TestPoolsSnapshot_PrewarmKeyServesHandlerFilteredPages(t *testing.T) {
	up := newOrderedPoolsReader()
	c := NewCachedMarketsReader(up, time.Minute)
	if _, _, err := c.AllPools(context.Background(), timescale.PoolsFilter{Sources: DexSourceNames()}, "", 200, timescale.MarketsOrderVolume24hDesc); err != nil {
		t.Fatal(err)
	}
	h := New(Options{Markets: c}).Handler()
	for query, filter := range map[string]timescale.PoolsFilter{
		"asset=native&limit=100&order_by=volume_24h_usd_desc": {Asset: "native"},
		"asset=" + snapAQUA + "&limit=100":                    {Asset: snapAQUA},
		"asset=" + snapZero + "&limit=100":                    {Asset: snapZero},
		"base=" + snapUSDC + "&quote=native&limit=50":         {Base: snapUSDC, Quote: "native"},
		"base=" + snapAQUA + "&limit=50":                      {Base: snapAQUA},
		"quote=" + snapUSDC + "&limit=50":                     {Quote: snapUSDC},
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/pools?"+query, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: status %d: %s", query, rec.Code, rec.Body.String())
		}
		var env struct {
			Data []Pool `json:"data"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
			t.Fatal(err)
		}
		want, _, _ := newOrderedPoolsReader().AllPools(context.Background(), filter, "", 100, timescale.MarketsOrderVolume24hDesc)
		if len(env.Data) != len(want) {
			t.Errorf("%s: served %d rows, want %d", query, len(env.Data), len(want))
		}
	}
	if snap, page := up.calls(); snap != 1 || page != 0 {
		t.Errorf("ran %d snapshot and %d per-key scans, want only the prewarm's snapshot", snap, page)
	}
}
