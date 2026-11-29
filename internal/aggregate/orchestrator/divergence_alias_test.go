package orchestrator

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/Stellar-Index/StellarIndex/internal/cachekeys"
	"github.com/Stellar-Index/StellarIndex/internal/canonical"
	"github.com/Stellar-Index/StellarIndex/internal/divergence"
)

type recordingSink struct {
	mu   sync.Mutex
	rows []divergence.ObservationRecord
}

func (s *recordingSink) RecordObservation(_ context.Context, r divergence.ObservationRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rows = append(s.rows, r)
	return nil
}

func (s *recordingSink) countFor(p canonical.Pair) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, r := range s.rows {
		if r.Pair.Equal(p) {
			n++
		}
	}
	return n
}

// aliasRig is a real divergence service whose three references all quote marketPrice, with XLM configured as both
// crypto:XLM/fiat:USD and native/fiat:USD in the given order. hooks records each divergence.firing webhook's pair.
type aliasRig struct {
	o              *Orchestrator
	rdb            *redis.Client
	svc            *divergence.Service
	sink           *recordingSink
	crypto, native canonical.Pair
	mu             sync.Mutex
	hooks          []string
}

func newAliasRig(t *testing.T, nativeFirst bool) *aliasRig {
	t.Helper()
	rdb, _ := newTestRedis(t)
	native := pairXLMUSD(t)
	xlm, err := canonical.NewCryptoAsset("XLM")
	if err != nil {
		t.Fatalf("NewCryptoAsset: %v", err)
	}
	crypto, err := canonical.NewPair(xlm, native.Quote)
	if err != nil {
		t.Fatalf("NewPair: %v", err)
	}
	r := &aliasRig{rdb: rdb, sink: &recordingSink{}, crypto: crypto, native: native}
	r.svc, err = divergence.NewService(divergence.ServiceOptions{
		References: []divergence.Reference{
			fixedReference{"coingecko", marketPrice},
			fixedReference{"chainlink", marketPrice},
			fixedReference{"coinmarketcap", marketPrice},
		},
		Cache:                rdb,
		Threshold:            5,
		MinSourcesForWarning: 2,
		WarningPersistence:   5 * time.Minute,
		ObservationSink:      r.sink,
		Logger:               silentLogger(),
		OnWarningFired: func(_ context.Context, p canonical.Pair, _ divergence.CachedResult) error {
			r.mu.Lock()
			defer r.mu.Unlock()
			r.hooks = append(r.hooks, p.String())
			return nil
		},
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	pairs := []canonical.Pair{crypto, native}
	if nativeFirst {
		pairs = []canonical.Pair{native, crypto}
	}
	r.o = New(nil, rdb, Config{
		Pairs:               pairs,
		Windows:             []time.Duration{5 * time.Minute},
		DivergenceRefresher: r.svc,
		Logger:              silentLogger(),
	})
	return r
}

func (r *aliasRig) seedVWAP(t *testing.T, p canonical.Pair, price string) {
	t.Helper()
	if err := r.rdb.Set(context.Background(), cachekeys.VWAP(p.Base, p.Quote, 5*time.Minute).String(),
		price, time.Hour).Err(); err != nil {
		t.Fatalf("seed vwap: %v", err)
	}
}

// twoPasses runs two refreshes ten minutes apart, past the 5-minute persistence, so a sustained divergence publishes.
func (r *aliasRig) twoPasses() {
	t0 := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	r.o.refreshDivergenceAll(context.Background(), t0)
	r.o.refreshDivergenceAll(context.Background(), t0.Add(10*time.Minute))
}

// TestRefreshDivergenceAll_SharedVWAPKeyComparesOnce: native has no VWAP key of its own and reads crypto:XLM's, so the two
// spellings are one market: one comparison per pass under the key's spelling (crypto:XLM, so the webhook pair is unchanged
// for its subscribers), one webhook, and both spellings' cache entries carrying the verdict, in either pair order.
func TestRefreshDivergenceAll_SharedVWAPKeyComparesOnce(t *testing.T) {
	t.Parallel()
	for _, nativeFirst := range []bool{false, true} {
		r := newAliasRig(t, nativeFirst)
		r.seedVWAP(t, r.crypto, "0.1")
		r.twoPasses()

		if n, c := len(r.sink.rows), r.sink.countFor(r.crypto); n != 6 || c != 6 {
			t.Errorf("nativeFirst=%v: observations = %d (%d under crypto:XLM), want 6 under crypto:XLM", nativeFirst, n, c)
		}
		if len(r.hooks) != 1 || r.hooks[0] != r.crypto.String() {
			t.Errorf("nativeFirst=%v: webhooks = %v, want one for %s", nativeFirst, r.hooks, r.crypto)
		}
		for _, p := range []canonical.Pair{r.native, r.crypto} {
			got := readDivergenceEntry(t, r.rdb, p)
			if !got.WarningFired || got.PairID != p.String() {
				t.Errorf("nativeFirst=%v: div entry %s = {fired %v, pair %q}, want fired under its own id",
					nativeFirst, p, got.WarningFired, got.PairID)
			}
		}
	}
}

// TestRefreshDivergenceAll_DistinctVWAPKeysStayTwoMarkets: with the stablecoin proxy on, native has its own VWAP; the two
// spellings are two markets with two comparisons and two records, and native's divergence fires and persists on its own.
func TestRefreshDivergenceAll_DistinctVWAPKeysStayTwoMarkets(t *testing.T) {
	t.Parallel()
	for _, nativeFirst := range []bool{false, true} {
		r := newAliasRig(t, nativeFirst)
		r.seedVWAP(t, r.crypto, "0.108") // agrees with the references
		r.seedVWAP(t, r.native, "0.1")   // 8% off them
		r.twoPasses()

		if c, n := r.sink.countFor(r.crypto), r.sink.countFor(r.native); c != 6 || n != 6 {
			t.Errorf("nativeFirst=%v: observations crypto:XLM=%d native=%d, want 6 each", nativeFirst, c, n)
		}
		if len(r.hooks) != 1 || r.hooks[0] != r.native.String() {
			t.Errorf("nativeFirst=%v: webhooks = %v, want one for %s", nativeFirst, r.hooks, r.native)
		}
		if !readDivergenceEntry(t, r.rdb, r.native).WarningFired {
			t.Errorf("nativeFirst=%v: native's divergence did not fire", nativeFirst)
		}
		if got := readDivergenceEntry(t, r.rdb, r.crypto); got.WarningFired || got.OurPriceExact != "0.108" {
			t.Errorf("nativeFirst=%v: crypto:XLM entry = {fired %v, our %s}, want its own clear 0.108",
				nativeFirst, got.WarningFired, got.OurPriceExact)
		}
	}
}

// TestRefreshDivergenceAll_AliasFreezePinsTheSharedComparison: the freeze sits on crypto:XLM, which owns the VWAP key
// native reads; the pinned LKG must not be judged.
func TestRefreshDivergenceAll_AliasFreezePinsTheSharedComparison(t *testing.T) {
	t.Parallel()
	rdb, _ := newTestRedis(t)
	window := 5 * time.Minute
	xlm, _ := canonical.NewCryptoAsset("XLM")
	native := pairXLMUSD(t)
	crypto, _ := canonical.NewPair(xlm, native.Quote)
	if err := rdb.Set(context.Background(), cachekeys.VWAP(xlm, native.Quote, window).String(),
		"0.1", time.Hour).Err(); err != nil {
		t.Fatalf("seed vwap: %v", err)
	}
	capR := &captureRefresher{}
	o := New(nil, rdb, Config{
		Pairs:               []canonical.Pair{native},
		Windows:             []time.Duration{window},
		DivergenceRefresher: capR,
		Logger:              silentLogger(),
	})
	o.markFrozenThisTick(crypto, window)
	o.refreshDivergenceAll(context.Background(), time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC))

	// crypto:XLM is not configured, so native keeps its own record, as it always had.
	if len(capR.calls) != 1 || !capR.calls[0].Pinned || !capR.calls[0].Pair.Equal(native) {
		t.Fatalf("calls = %+v, want one pinned refresh under %s", capR.calls, native)
	}
	if len(capR.mirrors) != 0 {
		t.Errorf("mirrors = %v, want none", capR.mirrors)
	}
}

// TestMirrorPair_ExpiresWithItsSource: a mirrored entry must not outlive the comparison it copies (an outage result
// included), so it takes the source's remaining TTL, and a source that is gone mirrors nothing.
func TestMirrorPair_ExpiresWithItsSource(t *testing.T) {
	t.Parallel()
	r := newAliasRig(t, false)
	r.seedVWAP(t, r.crypto, "0.1")
	r.o.refreshDivergenceAll(context.Background(), time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC))
	ctx := context.Background()
	src := cachekeys.Divergence(r.crypto).String()
	dst := cachekeys.Divergence(r.native).String()
	if err := r.rdb.Expire(ctx, src, 7*time.Second).Err(); err != nil {
		t.Fatalf("expire: %v", err)
	}
	if err := r.svc.MirrorPair(ctx, r.crypto, r.native); err != nil {
		t.Fatalf("MirrorPair: %v", err)
	}
	if ttl := r.rdb.PTTL(ctx, dst).Val(); ttl <= 0 || ttl > 7*time.Second {
		t.Errorf("mirrored TTL = %v, want at most the source's 7s", ttl)
	}
	if err := r.rdb.Del(ctx, src, dst).Err(); err != nil {
		t.Fatalf("del: %v", err)
	}
	if err := r.svc.MirrorPair(ctx, r.crypto, r.native); err != nil {
		t.Fatalf("MirrorPair after expiry: %v", err)
	}
	if n := r.rdb.Exists(ctx, dst).Val(); n != 0 {
		t.Errorf("mirror wrote %s from a missing source", dst)
	}
}
