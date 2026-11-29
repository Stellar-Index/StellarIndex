package orchestrator

import (
	"context"
	"fmt"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/cachekeys"
	"github.com/Stellar-Index/StellarIndex/internal/canonical"
)

// A composite priced through a truncated leg is served truncated with the latest covered_from across its legs, complete only when
// every leg is, unknown when a leg's coverage is.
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
			got, err := mr.Get(cachekeys.VWAPCoverage(target.Base, target.Quote, window).String())
			switch {
			case tc.want == "" && err == nil:
				t.Errorf("composite coverage = %q, want absent (a leg's coverage is unknown)", got)
			case tc.want != "" && got != tc.want:
				t.Errorf("composite coverage = %q (%v), want %q", got, err, tc.want)
			}
		})
	}
}

type recordingContributionSink struct{ recs []ContributionRecord }

func (s *recordingContributionSink) RecordContributions(_ context.Context, rec ContributionRecord) error {
	s.recs = append(s.recs, rec)
	return nil
}

// Coverage is carried for marking only: the same buckets read truncated and read whole take identical freeze, publish, comparator
// and corroboration decisions and write identical contributions; only the published and stored coverage mark differs.
func TestTick_TruncationChangesOnlyTheMark(t *testing.T) {
	pair := xlmUsdtPair(t)
	leg2 := mkPair(t, "crypto", "USDT", "fiat", "EUR")
	target := mkPair(t, "crypto", "XLM", "fiat", "EUR")
	window := 5 * time.Minute
	stateKey := pair.String() + ":" + window.String()
	start := time.Now().UTC().Truncate(time.Minute).Add(-4 * time.Minute)
	quotes := []int64{100_000_000, 100_500_000, 105_000_000, 105_100_000, 100_400_000}

	type outcome struct{ decision, coverage []string }
	run := func(t *testing.T, maxTrades int) outcome {
		t.Helper()
		ctx := context.Background()
		store := &mockStore{}
		marker := &recordingFreezeMarker{}
		sink := &recordingContributionSink{}
		o, mr := newOrch5m(t, store, pair, Config{
			MaxTradesPerWindow: maxTrades, Anomaly: newAnomalyChecker(t, pair), FreezeWriter: marker, ContributionSink: sink,
			Triangulations: []TriangulationChain{{Target: target, Legs: []canonical.Pair{pair, leg2}}},
		})
		if err := mr.Set(cachekeys.VWAP(leg2.Base, leg2.Quote, window).String(), "0.900000000000"); err != nil {
			t.Fatal(err)
		}
		if err := mr.Set(cachekeys.VWAPCoverage(leg2.Base, leg2.Quote, window).String(), "complete"); err != nil {
			t.Fatal(err)
		}
		var out outcome
		get := func(key string) string { v, _ := mr.Get(key); return v }
		for i, q := range quotes {
			ts := start.Add(time.Duration(i) * 10 * time.Second)
			store.trades = []canonical.Trade{
				buildTrade(t, big.NewInt(100_000_000), big.NewInt(q), ts),
				buildTrade(t, big.NewInt(100_000_000), big.NewInt(q), ts),
			}
			delete(o.decidedBuckets, stateKey)
			if err := o.Tick(ctx); err != nil {
				t.Fatalf("Tick %d: %v", i, err)
			}
			frozenValue := ""
			if len(marker.marks) > 0 {
				frozenValue = marker.marks[len(marker.marks)-1].frozenValue
			}
			_, corroborated := o.lastComposites[compositeKey(target, window)]
			contrib := ""
			if n := len(sink.recs); n > 0 {
				rec := sink.recs[n-1]
				contrib = fmt.Sprintf("%v %v", rec.Contributions, rec.SourceUSDVolume)
				out.coverage = append(out.coverage, fmt.Sprintf("contrib %d %+v", i, rec.Coverage.Truncated))
			}
			out.decision = append(out.decision, fmt.Sprintf(
				"step %d: served=%s composite=%s prev=%v shadow=%v active=%v marks=%d frozen_value=%s corroborated=%v contrib=%s",
				i, get(vwapKey5m(pair)), get(cachekeys.VWAP(target.Base, target.Quote, window).String()),
				o.prevVWAPs[stateKey], o.frozenPrevVWAPs[stateKey], o.freezeStates[stateKey].Active(), len(marker.marks),
				frozenValue, corroborated, contrib))
			out.coverage = append(out.coverage, fmt.Sprintf("step %d: direct=%v composite=%v", i,
				get(cachekeys.VWAPCoverage(pair.Base, pair.Quote, window).String()) != "complete",
				get(cachekeys.VWAPCoverage(target.Base, target.Quote, window).String()) != "complete"))
		}
		return out
	}

	truncated, whole := run(t, 2), run(t, 3)
	if joined := strings.Join(whole.decision, "\n"); !strings.Contains(joined, "active=true") || !strings.Contains(joined, "corroborated=true") {
		t.Fatalf("the sequence must both freeze and corroborate to exercise those decisions:\n%s", joined)
	}
	for i := range whole.decision {
		if truncated.decision[i] != whole.decision[i] {
			t.Errorf("decision diverged under truncation:\n truncated %s\n whole     %s", truncated.decision[i], whole.decision[i])
		}
	}
	marked := 0
	for i := range whole.coverage {
		if whole.coverage[i] != truncated.coverage[i] {
			marked++
		}
	}
	if marked == 0 {
		t.Fatalf("no coverage mark differed; truncation was not exercised:\n%v\n%v", truncated.coverage, whole.coverage)
	}
	t.Logf("truncated: %v\nwhole: %v", truncated.coverage, whole.coverage)
}

// A freeze records exactly the value it keeps serving, and that value's coverage stays alive beside it, also when the held value
// is a truncated slice.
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
	if wantCov == "complete" || wantCov == "" {
		t.Fatalf("served coverage = %q, want the truncation mark", wantCov)
	}

	store.trades = []canonical.Trade{buildTrade(t, big.NewInt(100_000_000), big.NewInt(105_000_000), ts.Add(time.Second))}
	o.cfg.MaxTradesPerWindow = 0
	delete(o.decidedBuckets, stateKey)
	if err := o.Tick(ctx); err != nil {
		t.Fatalf("Tick 2: %v", err)
	}
	if len(marker.marks) == 0 {
		t.Fatal("the jump did not freeze")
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
