package v1

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/canonical"
	"github.com/Stellar-Index/StellarIndex/internal/obs"
	"github.com/Stellar-Index/StellarIndex/internal/storage/timescale"
)

// goneAssetUpstream answers GetAssetByAssetID with a traded row until gone is set (the store then answers sql.ErrNoRows, as
// getAssetBySlugSQL does for a contract whose 24h volume aged out), or with fail when that is set. A cancelled ctx fails the
// call, so a refresh that inherited a caller's ctx shows up as an error.
type goneAssetUpstream struct {
	*fakeAssetsUpstream
	calls atomic.Int64
	gone  atomic.Bool
	fail  atomic.Pointer[error]
}

func (u *goneAssetUpstream) GetAssetByAssetID(ctx context.Context, assetID string) (timescale.AssetRow, error) {
	u.calls.Add(1)
	if err := ctx.Err(); err != nil {
		return timescale.AssetRow{}, err
	}
	if p := u.fail.Load(); p != nil {
		return timescale.AssetRow{}, *p
	}
	if u.gone.Load() {
		return timescale.AssetRow{}, sql.ErrNoRows
	}
	vol := "250"
	return timescale.AssetRow{AssetID: assetID, Volume24hUSD: &vol}, nil
}

// lockedBuffer is a log sink the detached refresh goroutine may write while the test reads.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func nativeSACID(t *testing.T) string {
	t.Helper()
	for _, a := range canonical.AssetAliases(canonical.Asset{Type: canonical.AssetNative}) {
		if a.Type == canonical.AssetSoroban {
			return a.String()
		}
	}
	t.Fatal("native has no SAC alias")
	return ""
}

// newCoinsCache settles the cache's refresh flights when the test ends: a stale read starts a detached refresh, and one left
// running settles inside the next test, bumping the process-global counter that test measures.
func newCoinsCache(t *testing.T, up AssetsReader) *CachedAssetsReader {
	t.Helper()
	c := NewCachedAssetsReader(up, time.Minute)
	t.Cleanup(func() { settleSWRFlights(c) })
	return c
}

// refreshCoinByAsset expires every entry, reads assetID once (served stale) and waits for the refresh it starts to settle.
func refreshCoinByAsset(t *testing.T, ctx context.Context, c *CachedAssetsReader, assetID string) (timescale.AssetRow, error) {
	t.Helper()
	expireSWREntries(c)
	row, err := c.GetAssetByAssetID(ctx, assetID)
	settleSWRFlights(c)
	return row, err
}

// A SAC whose row the store no longer returns is not a failing refresh: the departed row stops being merged into its classic
// twin's 24h volume, the read answers not-found without a refresh_error, and the not-found is held for the TTL instead of
// re-querying on every request. When the row returns, a later refresh serves it again.
func TestCoinsSWR_RefreshNotFoundIsAResultNotARefreshError(t *testing.T) {
	sac := nativeSACID(t)
	up := &goneAssetUpstream{fakeAssetsUpstream: &fakeAssetsUpstream{}}
	c := newCoinsCache(t, up)
	s := &Server{AssetsReader: c}
	base := "1000"
	merged := func() AssetDetail {
		dst := AssetDetail{AssetID: "native", VolumeUSD24h: &base}
		s.mergeContractArmVolume(context.Background(), &dst, "native")
		return dst
	}
	if d := merged(); *d.VolumeUSD24h != "1250" {
		t.Fatalf("traded SAC arm: volume = %s, want 1250", *d.VolumeUSD24h)
	}

	up.gone.Store(true)
	before := readCacheCounter(t, "coins", "coin_by_asset", "refresh_error")
	if _, err := refreshCoinByAsset(t, context.Background(), c, sac); err != nil {
		t.Fatalf("stale read during the refresh: err=%v, want the stale row", err)
	}
	if d := merged(); *d.VolumeUSD24h != "1000" || d.VolumeLowerBound {
		t.Errorf("after the SAC row left the store: volume = %s lower_bound=%v, want 1000 exact (departed arm not merged)",
			*d.VolumeUSD24h, d.VolumeLowerBound)
	}
	if _, err := c.GetAssetByAssetID(context.Background(), sac); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("read after a not-found refresh: err=%v, want sql.ErrNoRows", err)
	}
	if delta := readCacheCounter(t, "coins", "coin_by_asset", "refresh_error") - before; delta != 0 {
		t.Errorf("refresh_error delta = %v for a not-found refresh, want 0", delta)
	}
	calls := up.calls.Load()
	merged()
	if got := up.calls.Load(); got != calls {
		t.Errorf("a cached not-found re-queried the store: calls %d -> %d", calls, got)
	}

	up.gone.Store(false)
	if _, err := refreshCoinByAsset(t, context.Background(), c, sac); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("stale not-found during the refresh: err=%v, want sql.ErrNoRows", err)
	}
	if d := merged(); *d.VolumeUSD24h != "1250" {
		t.Errorf("after the row returned: volume = %s, want 1250", *d.VolumeUSD24h)
	}
}

// A cached not-found whose refresh then fails on a dependency is a last-good copy: the read still answers not-found, but it is
// reported stale and degraded (so the twin's total is not served clean), and the failure is counted and logged.
func TestCoinsSWR_FailedRefreshOfCachedNotFoundIsDegraded(t *testing.T) {
	up := &goneAssetUpstream{fakeAssetsUpstream: &fakeAssetsUpstream{}}
	c := newCoinsCache(t, up)
	logs := &lockedBuffer{}
	c.single.logger = slog.New(slog.NewTextHandler(logs, nil))
	if _, err := c.GetAssetByAssetID(context.Background(), "CZ"); err != nil {
		t.Fatal(err)
	}
	up.gone.Store(true)
	if _, err := refreshCoinByAsset(t, context.Background(), c, "CZ"); err != nil {
		t.Fatalf("stale read during the not-found refresh: err=%v", err)
	}
	boom := errors.New("pool exhausted")
	up.fail.Store(&boom)
	before := readCacheCounter(t, "coins", "coin_by_asset", "refresh_error")
	if _, err := refreshCoinByAsset(t, context.Background(), c, "CZ"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("stale not-found during the failing refresh: err=%v, want sql.ErrNoRows", err)
	}
	if delta := readCacheCounter(t, "coins", "coin_by_asset", "refresh_error") - before; delta != 1 {
		t.Errorf("refresh_error delta = %v, want 1", delta)
	}
	if !strings.Contains(logs.String(), "pool exhausted") {
		t.Errorf("failed refresh not logged: %q", logs.String())
	}

	ctx, rep := withReadReport(context.Background())
	if _, err := c.GetAssetByAssetID(ctx, "CZ"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("read after the failed refresh: err=%v, want sql.ErrNoRows", err)
	}
	rep.mu.Lock()
	degraded := rep.degraded
	rep.mu.Unlock()
	if !rep.stale.Load() || degraded != obs.DegradedRefreshFailed {
		t.Errorf("last-good not-found: stale=%v degraded=%q, want stale and %q", rep.stale.Load(), degraded, obs.DegradedRefreshFailed)
	}
}

// A cold not-found is handed back and not cached, so a probe for an id that never existed takes no entry.
func TestCoinsSWR_ColdNotFoundIsNotCached(t *testing.T) {
	up := &goneAssetUpstream{fakeAssetsUpstream: &fakeAssetsUpstream{}}
	up.gone.Store(true)
	c := newCoinsCache(t, up)
	for i := 0; i < 2; i++ {
		if _, err := c.GetAssetByAssetID(context.Background(), "CNEVER"); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("read %d: err=%v, want sql.ErrNoRows", i, err)
		}
	}
	if got := up.calls.Load(); got != 2 {
		t.Errorf("upstream calls = %d, want 2 (cold not-found never cached)", got)
	}
	if c.single.filled("GetAssetByAssetID|CNEVER") {
		t.Error("a cold not-found filled an entry")
	}
}

// A failing dependency on refresh is counted and logged at WARN with cache, op and error, and the last-good row is served.
func TestCoinsSWR_RefreshDependencyErrorIsCountedAndLogged(t *testing.T) {
	up := &goneAssetUpstream{fakeAssetsUpstream: &fakeAssetsUpstream{}}
	c := newCoinsCache(t, up)
	logs := &lockedBuffer{}
	c.single.logger = slog.New(slog.NewTextHandler(logs, nil))
	if _, err := c.GetAssetByAssetID(context.Background(), "CX"); err != nil {
		t.Fatal(err)
	}
	boom := errors.New("pool exhausted")
	up.fail.Store(&boom)
	before := readCacheCounter(t, "coins", "coin_by_asset", "refresh_error")
	if row, err := refreshCoinByAsset(t, context.Background(), c, "CX"); err != nil || row.AssetID != "CX" {
		t.Fatalf("stale read: got %q err=%v, want the stale CX", row.AssetID, err)
	}
	if delta := readCacheCounter(t, "coins", "coin_by_asset", "refresh_error") - before; delta != 1 {
		t.Errorf("refresh_error delta = %v, want 1", delta)
	}
	line := logs.String()
	for _, want := range []string{"level=WARN", "cache=coins", "op=coin_by_asset", "pool exhausted"} {
		if !strings.Contains(line, want) {
			t.Errorf("refresh failure log %q lacks %q", line, want)
		}
	}
	if row, err := c.GetAssetByAssetID(context.Background(), "CX"); err != nil || row.AssetID != "CX" {
		t.Errorf("after the failed refresh: got %q err=%v, want the last-good CX", row.AssetID, err)
	}
}

// A caller that has already gone is served the stale row; the refresh it starts runs on its own budget, so the caller's
// cancellation is neither inherited nor counted.
func TestCoinsSWR_CancelledCallerRefreshIsNotCounted(t *testing.T) {
	up := &goneAssetUpstream{fakeAssetsUpstream: &fakeAssetsUpstream{}}
	c := newCoinsCache(t, up)
	if _, err := c.GetAssetByAssetID(context.Background(), "CY"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	before := readCacheCounter(t, "coins", "coin_by_asset", "refresh_error")
	if row, err := refreshCoinByAsset(t, ctx, c, "CY"); err != nil || row.AssetID != "CY" {
		t.Fatalf("cancelled caller: got %q err=%v, want the stale CY", row.AssetID, err)
	}
	if delta := readCacheCounter(t, "coins", "coin_by_asset", "refresh_error") - before; delta != 0 {
		t.Errorf("refresh_error delta = %v for a cancelled caller, want 0", delta)
	}
	if c.single.lastGood("GetAssetByAssetID|CY", cacheFillBudget) != "" {
		t.Error("the refresh a cancelled caller started did not land")
	}
}
