package orchestrator

import (
	"context"
	"math/big"
	"testing"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/cachekeys"
	"github.com/Stellar-Index/StellarIndex/internal/canonical"
)

// A composite priced through a truncated leg is served truncated with the latest covered_from across its legs, complete only when
// every leg is, unknown when a leg's coverage is; a truncated composite never stands as next tick's corroboration.
func TestTick_CompositeCarriesItsLegsCoverage(t *testing.T) {
	leg1 := xlmUsdtPair(t)
	leg2 := mkPair(t, "crypto", "USDT", "fiat", "EUR")
	target := mkPair(t, "crypto", "XLM", "fiat", "EUR")
	window := 5 * time.Minute
	base := time.Now().UTC().Truncate(time.Minute).Add(-3 * time.Minute)
	ts1, ts2, ts3 := base, base.Add(20*time.Second), base.Add(40*time.Second)
	trades := []canonical.Trade{
		buildTrade(t, big.NewInt(100_000_000), big.NewInt(10_000_000), ts1),
		buildTrade(t, big.NewInt(100_000_000), big.NewInt(10_000_000), ts2),
		buildTrade(t, big.NewInt(100_000_000), big.NewInt(10_000_000), ts3),
	}
	trunc := func(at time.Time) string {
		return cachekeys.FormatVWAPCoverage(cachekeys.WindowCoverage{Truncated: true, CoveredFrom: at})
	}
	for _, tc := range []struct {
		name      string
		maxTrades int
		leg2Cov   string // "" leaves leg2's coverage key absent
		want      string // "" wants the target's coverage key absent
	}{
		{"capped leg, complete leg", 2, "complete", trunc(ts2)},
		{"capped leg, later-capped leg", 2, trunc(ts3), trunc(ts3)},
		{"capped leg, unknown leg", 2, "", ""},
		{"whole legs", 0, "complete", "complete"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			o, mr := newOrch5m(t, &mockStore{trades: trades}, leg1, Config{
				MaxTradesPerWindow: tc.maxTrades,
				Triangulations:     []TriangulationChain{{Target: target, Legs: []canonical.Pair{leg1, leg2}}},
			})
			ttl := time.Minute
			if err := o.cache.Set(ctx, cachekeys.VWAP(leg2.Base, leg2.Quote, window).String(), "0.900000000000", ttl).Err(); err != nil {
				t.Fatal(err)
			}
			if tc.leg2Cov != "" {
				if err := o.cache.Set(ctx, cachekeys.VWAPCoverage(leg2.Base, leg2.Quote, window).String(), tc.leg2Cov, ttl).Err(); err != nil {
					t.Fatal(err)
				}
			}
			if err := o.Tick(ctx); err != nil {
				t.Fatalf("Tick: %v", err)
			}
			if got, err := mr.Get(cachekeys.VWAP(target.Base, target.Quote, window).String()); err != nil || got != "0.090000000000" {
				t.Fatalf("composite = %q (%v), want 0.090000000000", got, err)
			}
			covKey := cachekeys.VWAPCoverage(target.Base, target.Quote, window).String()
			got, err := mr.Get(covKey)
			switch {
			case tc.want == "" && err == nil:
				t.Errorf("composite coverage = %q, want absent (a leg's coverage is unknown)", got)
			case tc.want != "" && got != tc.want:
				t.Errorf("composite coverage = %q (%v), want %q", got, err, tc.want)
			}
			_, recorded := o.lastComposites[compositeKey(target, window)]
			if want := tc.want == "complete"; recorded != want {
				t.Errorf("composite recorded as corroboration = %v, want %v (only a known-complete composite corroborates)", recorded, want)
			}
		})
	}
}

// Freeze and comparator regression set on the production path. Truncation may only make a freeze more likely, never less, and never
// releases one. A complete 5% single-venue jump freezes as before; the same prints as a truncated slice with no whole minute still
// freeze (the slice is checked against the last published value). A small move in a truncated slice publishes marked, and the
// slice never becomes the scoring baseline although it is the last published value.
func TestDecideBucket_TruncatedSliceStillFreezesAndNeverSeedsTheScoringComparator(t *testing.T) {
	pair := xlmUsdtPair(t)
	stateKey := pair.String() + ":" + (5 * time.Minute).String()
	ts := time.Now().UTC().Truncate(time.Minute).Add(-2 * time.Minute).Add(30 * time.Second)
	prints := func(quote int64) []canonical.Trade {
		return []canonical.Trade{
			buildTrade(t, big.NewInt(100_000_000), big.NewInt(quote), ts),
			buildTrade(t, big.NewInt(100_000_000), big.NewInt(quote), ts),
		}
	}
	run := func(t *testing.T, quote int64, maxTrades int) (*Orchestrator, bool) {
		t.Helper()
		o, mr := newOrch5m(t, &mockStore{trades: prints(quote)}, pair, Config{
			MaxTradesPerWindow: maxTrades, Anomaly: newAnomalyChecker(t, pair),
		})
		o.prevVWAPs[stateKey] = big.NewRat(1, 1)
		if err := o.Tick(context.Background()); err != nil {
			t.Fatalf("Tick: %v", err)
		}
		return o, mr.Exists(vwapKey5m(pair))
	}

	for _, tc := range []struct {
		name      string
		maxTrades int
	}{{"complete window", 0}, {"truncated slice", 1}} {
		t.Run(tc.name+" freezes on the jump", func(t *testing.T) {
			o, published := run(t, 105_000_000, tc.maxTrades)
			if published {
				t.Fatal("a 5% jump on one source published; the Phase 1 freeze must hold it")
			}
			if o.prevVWAPs[stateKey].Cmp(big.NewRat(1, 1)) != 0 || o.scoringPrev(stateKey).Cmp(big.NewRat(1, 1)) != 0 {
				t.Errorf("comparator = %v / scoring %v, want the prior 1 kept on a refused bucket", o.prevVWAPs[stateKey], o.scoringPrev(stateKey))
			}
		})
	}
	t.Run("truncated small move publishes marked and does not seed the scoring comparator", func(t *testing.T) {
		o, published := run(t, 100_500_000, 1)
		if !published {
			t.Fatal("a 0.5% move froze")
		}
		if got := o.scoringPrev(stateKey); got == nil || got.Cmp(big.NewRat(1, 1)) != 0 {
			t.Errorf("scoring comparator = %v, want the full-window 1 (a slice must not seed it)", got)
		}
		if o.prevVWAPs[stateKey].Cmp(big.NewRat(201, 200)) != 0 || !o.prevVWAPCoverage[stateKey].Truncated {
			t.Errorf("last published = %v %+v, want the served slice 1.005 with its truncated mark", o.prevVWAPs[stateKey], o.prevVWAPCoverage[stateKey])
		}
		raw, err := o.cache.Get(context.Background(), cachekeys.VWAPCoverage(pair.Base, pair.Quote, 5*time.Minute).String()).Result()
		if err != nil || raw != cachekeys.FormatVWAPCoverage(cachekeys.WindowCoverage{Truncated: true, CoveredFrom: ts}) {
			t.Errorf("served coverage = %q (%v), want truncated from %s", raw, err, ts)
		}
	})
}

// After a truncated publish, a freeze records exactly the value it keeps serving (the slice), and the slice's coverage stays
// alive beside it; the freezing bucket is scored against the last full-window value.
func TestFreeze_AfterTruncatedPublishRecordsTheServedSlice(t *testing.T) {
	pair := xlmUsdtPair(t)
	window := 5 * time.Minute
	stateKey := pair.String() + ":" + window.String()
	ts := time.Now().UTC().Truncate(time.Minute).Add(-2 * time.Minute).Add(30 * time.Second)
	store := &mockStore{trades: []canonical.Trade{
		buildTrade(t, big.NewInt(100_000_000), big.NewInt(100_500_000), ts),
		buildTrade(t, big.NewInt(100_000_000), big.NewInt(100_500_000), ts),
	}}
	marker := &recordingFreezeMarker{}
	o, mr := newOrch5m(t, store, pair, Config{MaxTradesPerWindow: 1, Anomaly: newAnomalyChecker(t, pair), FreezeWriter: marker})
	o.prevVWAPs[stateKey] = big.NewRat(1, 1)
	ctx := context.Background()
	if err := o.Tick(ctx); err != nil {
		t.Fatalf("Tick 1: %v", err)
	}
	served, err := mr.Get(vwapKey5m(pair))
	if err != nil || served != "1.005000000000" {
		t.Fatalf("truncated publish served %q (%v), want 1.005000000000", served, err)
	}
	covKey := cachekeys.VWAPCoverage(pair.Base, pair.Quote, window).String()
	wantCov, _ := mr.Get(covKey)

	// A complete 5% jump from the last full-window value (1) on the next bucket.
	store.trades = []canonical.Trade{buildTrade(t, big.NewInt(100_000_000), big.NewInt(105_000_000), ts.Add(time.Second))}
	o.cfg.MaxTradesPerWindow = 0
	delete(o.decidedBuckets, stateKey)
	if err := o.Tick(ctx); err != nil {
		t.Fatalf("Tick 2: %v", err)
	}
	if len(marker.marks) == 0 {
		t.Fatal("the 5% jump against the full-window value did not freeze")
	}
	if got := marker.marks[len(marker.marks)-1].frozenValue; got != served {
		t.Errorf("frozen_value = %q, want the served value %q", got, served)
	}
	if got, _ := mr.Get(vwapKey5m(pair)); got != served {
		t.Errorf("served during the freeze = %q, want %q", got, served)
	}
	if got, err := mr.Get(covKey); err != nil || got != wantCov {
		t.Errorf("served coverage during the freeze = %q (%v), want %q kept alive", got, err, wantCov)
	}
}

// A complete window is scored exactly as scoreMinutes scores it.
func TestScoreCoveredMinutes_CompleteWindowIsUnchanged(t *testing.T) {
	pair := xlmUsdtPair(t)
	base := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
	var trades []canonical.Trade
	for i := int64(0); i < 4; i++ {
		trades = append(trades, buildTrade(t, big.NewInt(100_000_000), big.NewInt(10_000_000+i*1_000), base.Add(time.Duration(i)*time.Minute)))
	}
	rolling := big.NewRat(1, 10)
	a := New(nil, nil, Config{}).scoreCoveredMinutes(trades, pair, "k", rolling, cachekeys.WindowCoverage{})
	b := New(nil, nil, Config{}).scoreMinutes(trades, pair, "k", rolling)
	if len(a.minutes) != len(b.minutes) || a.rolling != b.rolling || (a.pred == nil) != (b.pred == nil) {
		t.Fatalf("complete window scored differently: %+v vs %+v", a, b)
	}
	for i := range a.minutes {
		if !a.minutes[i].at.Equal(b.minutes[i].at) || a.minutes[i].vwap.Cmp(b.minutes[i].vwap) != 0 {
			t.Fatalf("minute %d: %+v vs %+v", i, a.minutes[i], b.minutes[i])
		}
	}
	prev := big.NewRat(1, 10)
	if ra, rb := a.returns(prev), b.returns(prev); len(ra) != len(rb) {
		t.Fatalf("returns differ: %v vs %v", ra, rb)
	}

	// Truncated at the second minute's first print: only the two minutes after it are whole (the newest scored against the
	// other), and no slice VWAP stands in.
	cut := New(nil, nil, Config{}).scoreCoveredMinutes(trades, pair, "k", rolling,
		cachekeys.WindowCoverage{Truncated: true, CoveredFrom: base.Add(time.Minute)})
	if len(cut.minutes) != 1 || !cut.minutes[0].at.Equal(base.Add(3*time.Minute)) || cut.pred == nil ||
		!cut.pred.at.Equal(base.Add(2*time.Minute)) || cut.rolling != nil {
		t.Fatalf("truncated scoring = %+v, want minute 3 against minute 2 and no rolling stand-in", cut)
	}
}

// The composite reference never reads a slice against a full window: a truncated leg or a truncated direct VWAP is unavailable.
func TestCompositeReference_TruncationIsUnavailable(t *testing.T) {
	leg := xlmUsdtPair(t)
	window := 5 * time.Minute
	o := New(nil, nil, Config{})
	o.tickLegRefs = map[time.Duration]map[string]legRef{window: {leg.String(): {
		price: big.NewRat(1, 10), sources: 5,
		coverage: cachekeys.WindowCoverage{Truncated: true, CoveredFrom: time.Now()},
	}}}
	if _, _, why := o.referenceLeg(context.Background(), leg, window, time.Now(), CompositeReferenceConfig{}.withDefaults()); why != "leg_truncated" {
		t.Errorf("truncated leg: why = %q, want leg_truncated", why)
	}
	ref := o.evaluateCompositeReference(context.Background(), leg, window, time.Now(), big.NewRat(1, 10),
		cachekeys.WindowCoverage{Truncated: true, CoveredFrom: time.Now()})
	if ref.verdict != compositeVerdictUnavailable || ref.unavailable != "direct_truncated" {
		t.Errorf("truncated direct: verdict %q cause %q, want unavailable direct_truncated", ref.verdict, ref.unavailable)
	}
}
