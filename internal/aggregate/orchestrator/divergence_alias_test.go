package orchestrator

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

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

// TestRefreshDivergenceAll_AliasSpellingsCompareOnce: the default pair set configures XLM as crypto:XLM and native, whose
// VWAP reads land on one key. One market must be compared once per pass: one observation per reference under the canonical
// spelling, one webhook per episode, and both spellings' cache entries carrying the verdict.
func TestRefreshDivergenceAll_AliasSpellingsCompareOnce(t *testing.T) {
	t.Parallel()
	rdb, _ := newTestRedis(t)
	window := 5 * time.Minute
	native := pairXLMUSD(t)
	xlm, err := canonical.NewCryptoAsset("XLM")
	if err != nil {
		t.Fatalf("NewCryptoAsset: %v", err)
	}
	crypto, err := canonical.NewPair(xlm, native.Quote)
	if err != nil {
		t.Fatalf("NewPair: %v", err)
	}
	if err := rdb.Set(context.Background(), cachekeys.VWAP(xlm, native.Quote, window).String(),
		"0.1", time.Hour).Err(); err != nil {
		t.Fatalf("seed vwap: %v", err)
	}
	sink := &recordingSink{}
	var hooks atomic.Int32
	svc, err := divergence.NewService(divergence.ServiceOptions{
		References: []divergence.Reference{
			fixedReference{"coingecko", marketPrice},
			fixedReference{"chainlink", marketPrice},
			fixedReference{"coinmarketcap", marketPrice},
		},
		Cache:                rdb,
		Threshold:            5,
		MinSourcesForWarning: 2,
		WarningPersistence:   5 * time.Minute,
		ObservationSink:      sink,
		Logger:               silentLogger(),
		OnWarningFired: func(context.Context, canonical.Pair, divergence.CachedResult) error {
			hooks.Add(1)
			return nil
		},
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	o := New(nil, rdb, Config{
		Pairs:               []canonical.Pair{crypto, native},
		Windows:             []time.Duration{window},
		DivergenceRefresher: svc,
		Logger:              silentLogger(),
	})
	t0 := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	o.refreshDivergenceAll(context.Background(), t0)
	o.refreshDivergenceAll(context.Background(), t0.Add(10*time.Minute))

	if len(sink.rows) != 6 {
		t.Errorf("observations = %d, want 6 (3 references x 2 passes, one market)", len(sink.rows))
	}
	for _, r := range sink.rows {
		if !r.Pair.Equal(native) {
			t.Errorf("observation recorded under %s, want the canonical %s", r.Pair, native)
		}
	}
	if n := hooks.Load(); n != 1 {
		t.Errorf("divergence.firing hook fired %d time(s) for one market, want 1", n)
	}
	for _, p := range []canonical.Pair{native, crypto} {
		got := readDivergenceEntry(t, rdb, p)
		if !got.WarningFired || got.PairID != p.String() {
			t.Errorf("div entry %s = {fired %v, pair %q}, want fired under its own pair id", p, got.WarningFired, got.PairID)
		}
	}
}

// TestRefreshDivergenceAll_AliasFreezePinsTheCanonicalRecord: the freeze sits on crypto:XLM, which owns the VWAP key, while
// the comparison is recorded under native; the pinned LKG must still not be judged.
func TestRefreshDivergenceAll_AliasFreezePinsTheCanonicalRecord(t *testing.T) {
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
		Pairs:               []canonical.Pair{crypto},
		Windows:             []time.Duration{window},
		DivergenceRefresher: capR,
		Logger:              silentLogger(),
	})
	o.markFrozenThisTick(crypto, window)
	o.refreshDivergenceAll(context.Background(), time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC))

	if len(capR.calls) != 1 || !capR.calls[0].Pinned || !capR.calls[0].Pair.Equal(native) {
		t.Fatalf("calls = %+v, want one pinned refresh under %s", capR.calls, native)
	}
	if len(capR.mirrors) != 1 || capR.mirrors[0] != [2]string{native.String(), crypto.String()} {
		t.Errorf("mirrors = %v, want [%s -> %s]", capR.mirrors, native, crypto)
	}
}
