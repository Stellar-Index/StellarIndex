package orchestrator

import (
	"context"
	"errors"
	"math/big"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/Stellar-Index/StellarIndex/internal/aggregate/anomaly"
	"github.com/Stellar-Index/StellarIndex/internal/aggregate/confidence"
	"github.com/Stellar-Index/StellarIndex/internal/aggregate/freeze"
	"github.com/Stellar-Index/StellarIndex/internal/cachekeys"
	"github.com/Stellar-Index/StellarIndex/internal/canonical"
	"github.com/Stellar-Index/StellarIndex/internal/obs"
	"github.com/Stellar-Index/StellarIndex/internal/storage/timescale"
)

// fakeFXStore is a minimal in-memory FXStore for unit tests. Records
// the queries it was asked to satisfy and returns canned responses.
type fakeFXStore struct {
	// quote, when non-nil, is returned for every FXQuoteAtOrBefore call.
	quote      *big.Rat
	observedAt time.Time
	source     string
	// err, when non-nil, is returned instead.
	err error
	// calls records each call so tests can assert on `cutoff` plumbing.
	calls []fxCall
}

type fxCall struct {
	pair      canonical.Pair
	cutoff    time.Time
	fxSources []string
}

func (f *fakeFXStore) FXQuoteAtOrBefore(_ context.Context, pair canonical.Pair, cutoff time.Time, fxSources []string) (*big.Rat, time.Time, string, error) {
	f.calls = append(f.calls, fxCall{pair: pair, cutoff: cutoff, fxSources: fxSources})
	if f.err != nil {
		return nil, time.Time{}, "", f.err
	}
	if f.quote == nil {
		return nil, time.Time{}, "", timescale.ErrNoFXQuote
	}
	return new(big.Rat).Set(f.quote), f.observedAt, f.source, nil
}

// helper: build canonical.Pair without test boilerplate.
func mkPair(t *testing.T, baseT, baseCode, quoteT, quoteCode string) canonical.Pair {
	t.Helper()
	mk := func(typ, code string) canonical.Asset {
		t.Helper()
		switch typ {
		case "fiat":
			a, err := canonical.ParseAsset("fiat:" + code)
			if err != nil {
				t.Fatalf("ParseAsset fiat:%s: %v", code, err)
			}
			return a
		case "crypto":
			a, err := canonical.NewCryptoAsset(code)
			if err != nil {
				t.Fatalf("NewCryptoAsset %s: %v", code, err)
			}
			return a
		}
		t.Fatalf("unknown asset type %s", typ)
		return canonical.Asset{}
	}
	p, err := canonical.NewPair(mk(baseT, baseCode), mk(quoteT, quoteCode))
	if err != nil {
		t.Fatalf("NewPair: %v", err)
	}
	return p
}

// TestValidateTriangulationChain_HappyPath — well-formed chain
// passes validation.
func TestValidateTriangulationChain_HappyPath(t *testing.T) {
	xlmUSD := mkPair(t, "crypto", "XLM", "fiat", "USD")
	usdEUR := mkPair(t, "fiat", "USD", "fiat", "EUR")
	xlmEUR := mkPair(t, "crypto", "XLM", "fiat", "EUR")

	chain := TriangulationChain{
		Target: xlmEUR,
		Legs:   []canonical.Pair{xlmUSD, usdEUR},
	}
	if err := ValidateTriangulationChain(chain); err != nil {
		t.Errorf("happy path failed: %v", err)
	}
}

// TestValidateTriangulationChain_BadStructure — naming the
// specific violation lets operators correct config without
// guessing.
func TestValidateTriangulationChain_BadStructure(t *testing.T) {
	xlmUSD := mkPair(t, "crypto", "XLM", "fiat", "USD")
	usdEUR := mkPair(t, "fiat", "USD", "fiat", "EUR")
	xlmEUR := mkPair(t, "crypto", "XLM", "fiat", "EUR")
	xlmGBP := mkPair(t, "crypto", "XLM", "fiat", "GBP")
	eurGBP := mkPair(t, "fiat", "EUR", "fiat", "GBP")

	tests := []struct {
		name     string
		chain    TriangulationChain
		wantWord string
	}{
		{
			name:     "single-leg chain",
			chain:    TriangulationChain{Target: xlmEUR, Legs: []canonical.Pair{xlmUSD}},
			wantWord: "1 legs",
		},
		{
			name:     "first-leg base mismatch",
			chain:    TriangulationChain{Target: xlmEUR, Legs: []canonical.Pair{usdEUR, xlmUSD}},
			wantWord: "first leg base",
		},
		{
			name:     "last-leg quote mismatch",
			chain:    TriangulationChain{Target: xlmGBP, Legs: []canonical.Pair{xlmUSD, usdEUR}},
			wantWord: "last leg quote",
		},
		{
			name:     "fiat/fiat leg without USD",
			chain:    TriangulationChain{Target: xlmGBP, Legs: []canonical.Pair{xlmEUR, eurGBP}},
			wantWord: "without USD",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateTriangulationChain(tc.chain)
			if err == nil {
				t.Fatal("expected error; got nil")
			}
			if !strings.Contains(err.Error(), tc.wantWord) {
				t.Errorf("error message missing %q: %v", tc.wantWord, err)
			}
		})
	}
}

// TestIsFXLeg_StructuralPredicate pins the snap rule's per-leg classification: only fiat-vs-fiat legs (USD/EUR)
// qualify; crypto-vs-fiat (XLM/USD) and crypto-vs-crypto (XLM/USDT) stay on the cached-VWAP path.
func TestIsFXLeg_StructuralPredicate(t *testing.T) {
	usdEUR := mkPair(t, "fiat", "USD", "fiat", "EUR")
	xlmUSD := mkPair(t, "crypto", "XLM", "fiat", "USD")
	xlmUSDT := mkPair(t, "crypto", "XLM", "crypto", "USDT")

	if !isFXLeg(usdEUR) {
		t.Error("isFXLeg(USD/EUR) = false; want true (both sides fiat)")
	}
	if isFXLeg(xlmUSD) {
		t.Error("isFXLeg(XLM/USD) = true; want false (crypto base)")
	}
	if isFXLeg(xlmUSDT) {
		t.Error("isFXLeg(XLM/USDT) = true; want false (no fiat side)")
	}
}

// TestTriangulate_FrozenLegDoesNotPublishDerivedPrice: a freeze must not be launderable via triangulation. The frozen leg's LKG stays in Redis, and the chain must not multiply it as a fresh price into a target with no marker of its own.
// The chain must refuse (frozen_leg), keep the target's prior value alive and mark the target frozen. Red without the guard: the target is written 0.900000000000 and Mark is called once, not twice.
func TestTriangulate_FrozenLegDoesNotPublishDerivedPrice(t *testing.T) {
	ctx := context.Background()
	leg1 := xlmUsdtPair(t) // crypto:XLM/crypto:USDT — the pair that freezes
	leg2 := mkPair(t, "crypto", "USDT", "fiat", "EUR")
	target := mkPair(t, "crypto", "XLM", "fiat", "EUR")
	window := 5 * time.Minute

	cache, mr := newTestRedis(t)
	marker := &recordingFreezeMarker{}
	o := New(nil, cache, Config{
		Pairs:        []canonical.Pair{leg1},
		Windows:      []time.Duration{window},
		Anomaly:      newAnomalyChecker(t, leg1),
		FreezeWriter: marker,
		Triangulations: []TriangulationChain{{
			Target: target,
			Legs:   []canonical.Pair{leg1, leg2},
		}},
	})

	// Leg 1 holds its last-known-good $1.00 (what the freeze preserves);
	// leg 2 is a healthy 0.90. Unguarded, the chain publishes 1.00 × 0.90.
	leg1Key := cachekeys.VWAP(leg1.Base, leg1.Quote, window).String()
	leg2Key := cachekeys.VWAP(leg2.Base, leg2.Quote, window).String()
	targetKey := cachekeys.VWAP(target.Base, target.Quote, window).String()
	cache.Set(ctx, leg1Key, "1.000000000000", time.Minute)
	cache.Set(ctx, leg2Key, "0.900000000000", time.Minute)

	// prev = $1.00; this tick's single-source bucket prices XLM at
	// ~$2.10 — a 110% deviation, well past the 2% freeze threshold.
	o.prevVWAPs[leg1.String()+":"+window.String()] = big.NewRat(1, 1)
	o.store = &mockStore{trades: []canonical.Trade{
		buildTrade(t, big.NewInt(100_000_000), big.NewInt(210_000_000), time.Now()),
	}}

	before := testutil.ToFloat64(obs.AggregatorTriangulationsTotal.WithLabelValues(outcomeFrozenLeg))
	if err := o.Tick(ctx); err != nil {
		t.Fatalf("Tick: %v", err)
	}

	// 1. The derived price must NOT have been published.
	if mr.Exists(targetKey) {
		got, _ := mr.Get(targetKey)
		t.Errorf("target key %q written with %q — the frozen leg's LKG was laundered into a derived price",
			targetKey, got)
	}

	// 2. The target inherits the freeze, so the API flags it.
	var targetMark *recordedMark
	for i := range marker.marks {
		if marker.marks[i].asset.Equal(target.Base) && marker.marks[i].quote.Equal(target.Quote) {
			targetMark = &marker.marks[i]
		}
	}
	if targetMark == nil {
		t.Fatalf("no freeze marker written for the triangulated target %s (marks: %+v)",
			target.String(), marker.marks)
	}
	if !targetMark.decision.IsFrozen() {
		t.Errorf("target decision not frozen: %+v", targetMark.decision)
	}
	if !strings.Contains(targetMark.decision.Reason, "triangulation:leg_frozen") {
		t.Errorf("target freeze reason = %q, want it to name the frozen leg", targetMark.decision.Reason)
	}
	if !strings.Contains(targetMark.decision.Reason, leg1.String()) {
		t.Errorf("target freeze reason = %q, want it to identify leg %s",
			targetMark.decision.Reason, leg1.String())
	}

	// 3. The outcome is attributed, not silently folded into missing_leg.
	after := testutil.ToFloat64(obs.AggregatorTriangulationsTotal.WithLabelValues(outcomeFrozenLeg))
	if after-before != 1 {
		t.Errorf("triangulation outcome %q delta = %v, want 1", outcomeFrozenLeg, after-before)
	}

	// 4. The leg's own LKG is untouched — the freeze semantics the fix
	// piggybacks on must still hold.
	if got, _ := mr.Get(leg1Key); got != "1.000000000000" {
		t.Errorf("leg LKG = %q, want it preserved at 1.000000000000", got)
	}
}

// TestTriangulate_HealthyLegStillPublishes is the other half of the frozen-leg guard: the freeze check is scoped to
// the pairs actually frozen this tick, not a blanket refusal that black-holes every chained pair.
func TestTriangulate_HealthyLegStillPublishes(t *testing.T) {
	ctx := context.Background()
	leg1 := mkPair(t, "crypto", "XLM", "crypto", "USDT")
	leg2 := mkPair(t, "crypto", "USDT", "fiat", "EUR")
	target := mkPair(t, "crypto", "XLM", "fiat", "EUR")
	window := 5 * time.Minute

	cache, mr := newTestRedis(t)
	o := New(nil, cache, Config{
		Windows: []time.Duration{window},
		Triangulations: []TriangulationChain{{
			Target: target,
			Legs:   []canonical.Pair{leg1, leg2},
		}},
	})
	cache.Set(ctx, cachekeys.VWAP(leg1.Base, leg1.Quote, window).String(), "1.000000000000", time.Minute)
	cache.Set(ctx, cachekeys.VWAP(leg2.Base, leg2.Quote, window).String(), "0.900000000000", time.Minute)

	if err := o.Tick(ctx); err != nil {
		t.Fatalf("Tick: %v", err)
	}
	got, err := mr.Get(cachekeys.VWAP(target.Base, target.Quote, window).String())
	if err != nil {
		t.Fatalf("target key missing — nothing was frozen, the chain must publish: %v", err)
	}
	if got != "0.900000000000" {
		t.Errorf("target = %q, want 0.900000000000 (1.00 × 0.90)", got)
	}
}

// perPairFreezeMarker is a [FreezeMarker] fake keyed by (asset, quote), unlike [recordingFreezeMarker]'s single global slot; needed when one pair freezes while another exercises the rehydrate-from-marker path in the same tick.
type perPairFreezeMarker struct {
	marks []recordedMark
	state map[string]freeze.State
}

func perPairFreezeKey(asset, quote canonical.Asset) string {
	return asset.String() + "/" + quote.String()
}

func (m *perPairFreezeMarker) Mark(ctx context.Context, asset, quote canonical.Asset, frozenValue string, decision anomaly.Decision) error {
	return m.MarkHold(ctx, asset, quote, frozenValue, decision, freeze.State{}, 0)
}

func (m *perPairFreezeMarker) MarkHold(_ context.Context, asset, quote canonical.Asset, frozenValue string, decision anomaly.Decision, state freeze.State, ttl time.Duration) error {
	m.marks = append(m.marks, recordedMark{
		asset: asset, quote: quote, frozenValue: frozenValue, decision: decision, state: state, ttl: ttl,
	})
	if m.state == nil {
		m.state = make(map[string]freeze.State)
	}
	m.state[perPairFreezeKey(asset, quote)] = state
	return nil
}

func (m *perPairFreezeMarker) LoadState(_ context.Context, asset, quote canonical.Asset) (freeze.State, bool, error) {
	st, ok := m.state[perPairFreezeKey(asset, quote)]
	return st, ok, nil
}

func (m *perPairFreezeMarker) Clear(_ context.Context, asset, quote canonical.Asset) error {
	delete(m.state, perPairFreezeKey(asset, quote))
	return nil
}

// TestTriangulate_FrozenLegTargetPublishedDirectlyIsNotLaundered: a leg freezes and the route around it is unreachable, but the target published its own fresh direct print this tick. Inheriting the freeze would expire a fresh key to FreezeTTL and mark it frozen, so it serves unmarked (frozen_leg_direct_served, no marker, no second AnomalyFreezeEngagedTotal).
func TestTriangulate_FrozenLegTargetPublishedDirectlyIsNotLaundered(t *testing.T) {
	ctx := context.Background()
	leg1 := xlmUsdtPair(t)                             // crypto:XLM/crypto:USDT — freezes this tick
	leg2 := mkPair(t, "crypto", "USDT", "fiat", "EUR") // healthy, cached
	target := mkPair(t, "crypto", "XLM", "fiat", "EUR")
	window := 5 * time.Minute

	cache, mr := newTestRedis(t)
	marker := &perPairFreezeMarker{}
	o := New(nil, cache, Config{
		// target is ALSO a directly-priced pair: the per-pair refresh
		// (which runs before triangulateAll) publishes it fresh this tick.
		Pairs:        []canonical.Pair{leg1, target},
		Windows:      []time.Duration{window},
		Anomaly:      newAnomalyChecker(t, leg1),
		FreezeWriter: marker,
		Triangulations: []TriangulationChain{{
			Target: target,
			Legs:   []canonical.Pair{leg1, leg2},
		}},
	})

	leg2Key := cachekeys.VWAP(leg2.Base, leg2.Quote, window).String()
	targetKey := cachekeys.VWAP(target.Base, target.Quote, window).String()
	cache.Set(ctx, leg2Key, "0.900000000000", time.Minute)

	// leg1: prev = $1.00, this tick single-source prints ~$2.10, past the 2% freeze threshold, so leg1 freezes and
	// contributes no edge. leg2 is healthy, but with leg1 gone there is no XLM to EUR path (CombineRoutes returns
	// ErrNoRoute).
	o.prevVWAPs[leg1.String()+":"+window.String()] = big.NewRat(1, 1)
	o.store = &mockStore{perPair: map[string][]canonical.Trade{
		leg1.String(): {
			buildTrade(t, big.NewInt(100_000_000), big.NewInt(210_000_000), time.Now()),
		},
		// target's own direct market: a plain, undeviated first print —
		// nothing here should ever be treated as anomalous.
		target.String(): {
			buildTrade(t, big.NewInt(100_000_000), big.NewInt(90_000_000), time.Now()),
		},
	}}

	beforeDirectServed := testutil.ToFloat64(obs.AggregatorTriangulationsTotal.WithLabelValues(outcomeFrozenLegDirectServed))
	beforeFrozenLeg := testutil.ToFloat64(obs.AggregatorTriangulationsTotal.WithLabelValues(outcomeFrozenLeg))
	beforeEngaged := testutil.ToFloat64(obs.AnomalyFreezeEngagedTotal.WithLabelValues(string(anomaly.ClassStablecoin)))

	if err := o.Tick(ctx); err != nil {
		t.Fatalf("Tick: %v", err)
	}

	// 1. The outcome is the new, distinct one: not folded into frozen_leg (an inherited freeze) or missing_leg (which
	// would fire the chains-dry alert for a target that is not dry).
	afterDirectServed := testutil.ToFloat64(obs.AggregatorTriangulationsTotal.WithLabelValues(outcomeFrozenLegDirectServed))
	if afterDirectServed-beforeDirectServed != 1 {
		t.Errorf("%s counter delta = %v, want 1", outcomeFrozenLegDirectServed, afterDirectServed-beforeDirectServed)
	}
	afterFrozenLeg := testutil.ToFloat64(obs.AggregatorTriangulationsTotal.WithLabelValues(outcomeFrozenLeg))
	if afterFrozenLeg-beforeFrozenLeg != 0 {
		t.Errorf("%s counter delta = %v, want 0 (no inheritance)", outcomeFrozenLeg, afterFrozenLeg-beforeFrozenLeg)
	}

	// 2. The target's fresh direct print is actually there, unmarked —
	// nothing laundered it away.
	if !mr.Exists(targetKey) {
		t.Fatalf("target key %q missing — the direct print should have served", targetKey)
	}

	// 3. No freeze marker was written for the target: inheritLegFreeze
	// must not have run. Only leg1's OWN freeze (a different pair) may
	// appear.
	for _, m := range marker.marks {
		if m.asset.Equal(target.Base) && m.quote.Equal(target.Quote) {
			t.Errorf("freeze marker written for target %s (reason %q) — the fresh direct print was wrongly marked frozen",
				target.String(), m.decision.Reason)
		}
	}

	// 4. AnomalyFreezeEngagedTotal increments exactly once, for leg1's own freeze. inheritLegFreeze must not fire a
	// second increment (same class, as target shares leg1's Base asset) for a target that was never frozen.
	afterEngaged := testutil.ToFloat64(obs.AnomalyFreezeEngagedTotal.WithLabelValues(string(anomaly.ClassStablecoin)))
	if afterEngaged-beforeEngaged != 1 {
		t.Errorf("AnomalyFreezeEngagedTotal(%s) delta = %v, want 1 (leg1's own freeze only)",
			anomaly.ClassStablecoin, afterEngaged-beforeEngaged)
	}
}

// An UNSCORABLE edge must never outrank a fully-scored one: the unscored fallback is a bare source-count factor (0.731 at 4 sources, 0.953 at 6) which uncapped cleared the 0.5 reroute and corroboration gates a scored edge only ties.
func TestEdgeConfidence_UnscoredFallbackCannotOutrankAScoredEdge(t *testing.T) {
	t.Parallel()

	sixSourceTrades := make([]canonical.Trade, 0, 6)
	for i, src := range []string{"a", "b", "c", "d", "e", "f"} {
		sixSourceTrades = append(sixSourceTrades, canonical.Trade{
			Source: src,
			Ledger: uint32(i + 1),
		})
	}

	unscored := edgeConfidence(confidenceComputation{}, false, sixSourceTrades)
	if unscored > confidence.BootstrapConfidenceCap {
		t.Fatalf("unscored 6-source edge confidence = %v, want <= %v — an edge the scorer "+
			"COULD NOT score must not outrank one it did",
			unscored, confidence.BootstrapConfidenceCap)
	}

	// Ranking below the cap is preserved: fewer sources still reads lower.
	oneSource := edgeConfidence(confidenceComputation{}, false, sixSourceTrades[:1])
	if !(oneSource < unscored) {
		t.Errorf("single-source unscored (%v) must rank below six-source unscored (%v)", oneSource, unscored)
	}

	// A scored edge passes through untouched.
	scored := edgeConfidence(confidenceComputation{
		Score: confidence.Score{Confidence: 0.42},
	}, true, sixSourceTrades)
	if scored != 0.42 {
		t.Errorf("scored edge confidence = %v, want the score verbatim (0.42)", scored)
	}
}

// TestTriangulate_InheritedFreeze_StreamCarriesAMarker: a triangulated
// target that inherits its leg's freeze serves flags.frozen on /v1/price,
// so its stream must carry the same marker once per bucket, never a price.
func TestTriangulate_InheritedFreeze_StreamCarriesAMarker(t *testing.T) {
	leg1 := xlmUsdtPair(t)
	leg2 := mkPair(t, "crypto", "USDT", "fiat", "EUR")
	target := mkPair(t, "crypto", "XLM", "fiat", "EUR")
	window := 5 * time.Minute
	cache, _ := newTestRedis(t)
	stream := &recordingStreamPublisher{}
	o := New(nil, cache, Config{
		Pairs:           []canonical.Pair{leg1},
		Windows:         []time.Duration{window},
		Anomaly:         newAnomalyChecker(t, leg1),
		FreezeWriter:    &recordingFreezeMarker{},
		StreamPublisher: stream,
		Triangulations:  []TriangulationChain{{Target: target, Legs: []canonical.Pair{leg1, leg2}}},
	})
	ctx := context.Background()
	t0 := time.Now().UTC().Truncate(closedBucket).Add(10 * time.Second)
	firstBucket := t0.Truncate(closedBucket)
	cache.Set(ctx, cachekeys.VWAP(leg1.Base, leg1.Quote, window).String(), "1.000000000000", time.Hour)
	cache.Set(ctx, cachekeys.VWAP(leg2.Base, leg2.Quote, window).String(), "0.900000000000", time.Hour)
	o.prevVWAPs[leg1.String()+":"+window.String()] = big.NewRat(1, 1)
	o.store = &mockStore{trades: []canonical.Trade{
		buildTrade(t, big.NewInt(100_000_000), big.NewInt(210_000_000), t0.Add(-30*time.Second)),
	}}

	for _, at := range []time.Time{t0, t0.Add(20 * time.Second), t0.Add(closedBucket)} {
		o.clock = func() time.Time { return at }
		if err := o.Tick(ctx); err != nil {
			t.Fatalf("Tick: %v", err)
		}
	}

	for _, c := range stream.calls {
		if c.pair.String() == target.String() {
			t.Errorf("the inherited-frozen target was published as a price: %+v", c)
		}
	}
	var got []recordedFrozen
	for _, f := range stream.frozen {
		if f.pair.String() == target.String() {
			got = append(got, f)
		}
	}
	if len(got) != 2 {
		t.Fatalf("target frozen markers = %d, want one per refused bucket (2): %+v", len(got), stream.frozen)
	}
	for i, want := range []time.Time{firstBucket, firstBucket.Add(closedBucket)} {
		if got[i].window != window || !got[i].observedAt.Equal(want) {
			t.Errorf("marker %d = %+v, want %s at %s", i, got[i], window, want)
		}
		if !got[i].frozenSince.IsZero() {
			t.Errorf("marker %d frozenSince = %s, want absent (the leg's freeze bucket is not the target's)",
				i, got[i].frozenSince)
		}
	}
}

// A target that inherits its leg's freeze writes a marker naming the inheriting window, so a reader serves that
// window's held value and not another window's current one.
func TestTriangulate_InheritedFreeze_MarkerNamesTheWindow(t *testing.T) {
	leg1 := xlmUsdtPair(t)
	leg2 := mkPair(t, "crypto", "USDT", "fiat", "EUR")
	target := mkPair(t, "crypto", "XLM", "fiat", "EUR")
	window := 5 * time.Minute
	cache, _ := newTestRedis(t)
	writer, err := freeze.NewWriter(cache, 0)
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}
	o := New(nil, cache, Config{
		Pairs:          []canonical.Pair{leg1},
		Windows:        []time.Duration{window},
		Anomaly:        newAnomalyChecker(t, leg1),
		FreezeWriter:   writer,
		Triangulations: []TriangulationChain{{Target: target, Legs: []canonical.Pair{leg1, leg2}}},
	})
	ctx := context.Background()
	t0 := time.Now().UTC().Truncate(closedBucket).Add(10 * time.Second)
	cache.Set(ctx, cachekeys.VWAP(leg1.Base, leg1.Quote, window).String(), "1.000000000000", time.Hour)
	cache.Set(ctx, cachekeys.VWAP(leg2.Base, leg2.Quote, window).String(), "0.900000000000", time.Hour)
	o.prevVWAPs[leg1.String()+":"+window.String()] = big.NewRat(1, 1)
	o.store = &mockStore{trades: []canonical.Trade{
		buildTrade(t, big.NewInt(100_000_000), big.NewInt(210_000_000), t0.Add(-30*time.Second)),
	}}
	o.clock = func() time.Time { return t0 }
	if err := o.Tick(ctx); err != nil {
		t.Fatalf("Tick: %v", err)
	}

	looker, _ := freeze.NewLooker(cache)
	frozen, windows, err := looker.FrozenWindows(ctx, target.Base, target.Quote)
	if err != nil || !frozen || !slices.Equal(windows, []time.Duration{window}) {
		t.Errorf("target FrozenWindows = (%v, %v, %v), want (true, [%s], nil)", frozen, windows, err, window)
	}
}

// The first tick that does not inherit a window's freeze retires it from the marker; the inheriting tick itself and a
// tick whose legs could not be read leave it.
func TestTriangulate_InheritedFreeze_RetiredWhenNoLongerInherited(t *testing.T) {
	target := mkPair(t, "crypto", "XLM", "fiat", "EUR")
	short, long := 5*time.Minute, time.Hour
	cache, _ := newTestRedis(t)
	writer, err := freeze.NewWriter(cache, 0)
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}
	o := New(nil, cache, Config{Windows: []time.Duration{short, long}, FreezeWriter: writer})
	ctx := context.Background()
	looker, _ := freeze.NewLooker(cache)
	windows := func() []time.Duration {
		t.Helper()
		_, got, err := looker.FrozenWindows(ctx, target.Base, target.Quote)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	tick := time.Now().UTC()
	for _, w := range []time.Duration{short, long} {
		if err := writer.MarkInherited(ctx, target.Base, target.Quote, w, "0.9", anomaly.Decision{Action: anomaly.ActionFreeze}); err != nil {
			t.Fatalf("MarkInherited: %v", err)
		}
		o.inheritedFreezes[target.String()+":"+w.String()] = tick
	}

	o.retireInheritedFreeze(ctx, target, short, tick, false)
	if got := windows(); !slices.Equal(got, []time.Duration{short, long}) {
		t.Fatalf("the inheriting tick retired its own mark: %v", got)
	}
	next := tick.Add(5 * time.Second)
	o.retireInheritedFreeze(ctx, target, short, next, true)
	if got := windows(); !slices.Equal(got, []time.Duration{short, long}) {
		t.Fatalf("a tick that could not read the legs retired the mark: %v", got)
	}
	o.retireInheritedFreeze(ctx, target, short, next, false)
	if got := windows(); !slices.Equal(got, []time.Duration{long}) {
		t.Errorf("windows after the 5m window stopped inheriting = %v, want [%s]", got, long)
	}
	if _, kept := o.inheritedFreezes[target.String()+":"+short.String()]; kept {
		t.Error("the retired window is still tracked")
	}
}

// A marker left by the previous process may name an inherited window this process never marked: its first decided tick
// that does not inherit the window retires it.
func TestTriangulate_InheritedFreeze_RetiredAfterARestart(t *testing.T) {
	leg1 := xlmUsdtPair(t)
	leg2 := mkPair(t, "crypto", "USDT", "fiat", "EUR")
	target := mkPair(t, "crypto", "XLM", "fiat", "EUR")
	short, long := 5*time.Minute, time.Hour
	cache, _ := newTestRedis(t)
	writer, err := freeze.NewWriter(cache, 0)
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}
	ctx := context.Background()
	for _, w := range []time.Duration{short, long} {
		if err := writer.MarkInherited(ctx, target.Base, target.Quote, w, "0.9", anomaly.Decision{Action: anomaly.ActionFreeze}); err != nil {
			t.Fatalf("MarkInherited: %v", err)
		}
	}
	o := New(nil, cache, Config{
		Windows:        []time.Duration{short, long},
		FreezeWriter:   writer,
		Triangulations: []TriangulationChain{{Target: target, Legs: []canonical.Pair{leg1, leg2}}},
	})

	o.retireInheritedFreeze(ctx, target, short, time.Now().UTC(), false)

	looker, _ := freeze.NewLooker(cache)
	_, got, err := looker.FrozenWindows(ctx, target.Base, target.Quote)
	if err != nil || !slices.Equal(got, []time.Duration{long}) {
		t.Errorf("windows after the restarted process's first tick = (%v, %v), want [%s]", got, err, long)
	}
}

// TestTriangulate_FrozenLegStaysRefusedOnATickItsWindowIsEmpty: the laundering guard read a per-tick set written only by engageFreeze, but refreshPairWindow returns before the freeze step on an empty, under-floor or VWAP-less window, so a still-frozen pair (hold and LKG still in Redis) was read as a fresh leg.
// Tick 1 is the same-tick scenario; tick 2 is the hole.
func TestTriangulate_FrozenLegStaysRefusedOnATickItsWindowIsEmpty(t *testing.T) {
	ctx := context.Background()
	leg1 := xlmUsdtPair(t) // the pair that freezes
	leg2 := mkPair(t, "crypto", "USDT", "fiat", "EUR")
	target := mkPair(t, "crypto", "XLM", "fiat", "EUR")
	window := 5 * time.Minute

	cache, mr := newTestRedis(t)
	o := New(nil, cache, Config{
		Pairs:        []canonical.Pair{leg1},
		Windows:      []time.Duration{window},
		Anomaly:      newAnomalyChecker(t, leg1),
		FreezeWriter: &recordingFreezeMarker{},
		Triangulations: []TriangulationChain{{
			Target: target,
			Legs:   []canonical.Pair{leg1, leg2},
		}},
	})

	leg1Key := cachekeys.VWAP(leg1.Base, leg1.Quote, window).String()
	leg2Key := cachekeys.VWAP(leg2.Base, leg2.Quote, window).String()
	targetKey := cachekeys.VWAP(target.Base, target.Quote, window).String()
	cache.Set(ctx, leg1Key, "1.000000000000", time.Minute)
	cache.Set(ctx, leg2Key, "0.900000000000", time.Hour)

	// Tick 1: prev = $1.00, this bucket prices XLM at ~$2.10 on one
	// source. The pair freezes and the chain is refused.
	stateKey := leg1.String() + ":" + window.String()
	o.prevVWAPs[stateKey] = big.NewRat(1, 1)
	o.store = &mockStore{trades: []canonical.Trade{
		buildTrade(t, big.NewInt(100_000_000), big.NewInt(210_000_000), time.Now()),
	}}
	if err := o.Tick(ctx); err != nil {
		t.Fatalf("Tick 1: %v", err)
	}
	if !o.freezeStates[stateKey].Active() {
		t.Fatal("setup: the manipulated bucket did not freeze the leg")
	}
	if mr.Exists(targetKey) {
		t.Fatal("setup: tick 1 already published the derived price")
	}

	// Tick 2: the leg's window is EMPTY, so refreshPairWindow returns
	// before the freeze step. The freeze is 30 seconds old and its hold
	// has most of ten minutes left.
	o.store = &mockStore{}
	before := testutil.ToFloat64(obs.AggregatorTriangulationsTotal.WithLabelValues(outcomeFrozenLeg))
	nextBucket(o)
	if err := o.Tick(ctx); err != nil {
		t.Fatalf("Tick 2: %v", err)
	}

	if !o.freezeStates[stateKey].Active() {
		t.Fatal("the leg's freeze ended on a tick that never evaluated it")
	}
	if got, err := mr.Get(leg1Key); err != nil || got != "1.000000000000" {
		t.Fatalf("leg LKG = (%q, %v); the scenario needs it still in cache", got, err)
	}
	if mr.Exists(targetKey) {
		got, _ := mr.Get(targetKey)
		t.Errorf("target key %q written with %q on a tick the frozen leg's window was empty — "+
			"the leg's last-known-good was laundered into a derived price with no frozen flag",
			targetKey, got)
	}
	after := testutil.ToFloat64(obs.AggregatorTriangulationsTotal.WithLabelValues(outcomeFrozenLeg))
	if after-before != 1 {
		t.Errorf("triangulation outcome %q delta on tick 2 = %v, want 1", outcomeFrozenLeg, after-before)
	}
}

// TestTriangulate_RefusedLegIsNotReadBackFromCache: when refreshPairWindow refuses a configured pair's window (empty, under floor, unfetchable) its previous Redis value must not enter the cross-rate graph as if priced this tick, publishing a fresh-looking composite on a leg nobody priced.
func TestTriangulate_RefusedLegIsNotReadBackFromCache(t *testing.T) {
	window := 5 * time.Minute
	for _, tc := range []struct {
		name     string
		trades   []canonical.Trade
		minUSD   float64
		storeErr error
	}{
		{name: "empty_window"},
		{name: "fetch_error", storeErr: errors.New("injected fetch failure")},
		{
			name: "below_min_usd_volume",
			trades: []canonical.Trade{
				buildTrade(t, big.NewInt(100_000_000), big.NewInt(100_000_000), time.Now()),
			},
			minUSD: 1e12,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			leg1 := xlmUsdtPair(t)
			leg2 := mkPair(t, "crypto", "USDT", "fiat", "EUR")
			target := mkPair(t, "crypto", "XLM", "fiat", "EUR")
			chain := TriangulationChain{Target: target, Legs: []canonical.Pair{leg1, leg2}}

			cache, mr := newTestRedis(t)
			o := New(&mockStore{trades: tc.trades, returnErr: tc.storeErr}, cache, Config{
				Pairs:          []canonical.Pair{leg1},
				Windows:        []time.Duration{window},
				MinUSDVolume:   tc.minUSD,
				Triangulations: []TriangulationChain{chain},
			})
			cache.Set(ctx, cachekeys.VWAP(leg1.Base, leg1.Quote, window).String(), "1.000000000000", time.Hour)
			cache.Set(ctx, cachekeys.VWAP(leg2.Base, leg2.Quote, window).String(), "0.900000000000", time.Hour)

			if err := o.Tick(ctx); err != nil {
				t.Fatalf("Tick: %v", err)
			}
			if _, _, outcome := o.legPriceFromCache(ctx, chain, leg1, window); outcome == "" {
				t.Error("legPriceFromCache served the leg's cached value on a tick its refresh refused it")
			}
			targetKey := cachekeys.VWAP(target.Base, target.Quote, window).String()
			if mr.Exists(targetKey) {
				got, _ := mr.Get(targetKey)
				t.Errorf("target %s published %q from a leg this tick refused to price", targetKey, got)
			}
		})
	}
}
