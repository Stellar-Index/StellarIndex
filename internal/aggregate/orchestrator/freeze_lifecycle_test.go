package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"math/big"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/redis/go-redis/v9"

	"github.com/Stellar-Index/StellarIndex/internal/aggregate/anomaly"
	"github.com/Stellar-Index/StellarIndex/internal/aggregate/baseline"
	"github.com/Stellar-Index/StellarIndex/internal/aggregate/freeze"
	"github.com/Stellar-Index/StellarIndex/internal/cachekeys"
	"github.com/Stellar-Index/StellarIndex/internal/canonical"
	"github.com/Stellar-Index/StellarIndex/internal/divergence"
	"github.com/Stellar-Index/StellarIndex/internal/obs"
)

// ADR-0019 fixtures: one pair (native/fiat:USD), one 1m window, baseline MAD 0.001 so z = return / 0.001.
// lkgPrice 0.1242: z 0, confidence 0.4972 (clears auto-unfreeze: > 0.30, z < 3.0).
// manipPrice 0.2000: z 610, confidence 0 (fires: < 0.45, z > 5.0, sources <= 1). Measured against the real combiner.
const (
	lkgBaseAmount    = 1_000_000_000_000 // 100,000 XLM at 1e7
	lkgQuoteAmount   = 124_200_000_000   // $12,420 at 1e7 → price 0.1242
	manipQuoteAmount = 200_000_000_000   // $20,000 at 1e7 → price 0.2000

	lkgFormatted   = "0.124200000000"
	manipFormatted = "0.200000000000"

	freezeTestWindow = time.Minute
)

// freezeFixture: an orchestrator with a controllable clock, swappable trades
// and direct access to the Redis and marker state the freeze path writes.
type freezeFixture struct {
	orch   *Orchestrator
	store  *mockStore
	marker *recordingFreezeMarker
	rdb    *redis.Client
	mr     *miniredis.Miniredis
	pair   canonical.Pair
	now    time.Time
}

// newFreezeFixture seeds the LKG in cache and in the prev-VWAP comparator
// slot: the state right after a healthy publish.
func newFreezeFixture(t *testing.T) *freezeFixture {
	t.Helper()
	return newFreezeFixtureWith(t, 0.001, nil)
}

// newFreezeFixtureWith sets the baseline MAD and lets mod adjust the Config.
func newFreezeFixtureWith(t *testing.T, mad float64, mod func(*Config)) *freezeFixture {
	t.Helper()
	pair := xlmUSDPair(t)
	rdb, mr := newTestRedis(t)
	marker := &recordingFreezeMarker{}
	store := &mockStore{}

	cfg := Config{
		Pairs:        []canonical.Pair{pair},
		Windows:      []time.Duration{freezeTestWindow},
		Interval:     time.Hour,
		FreezeWriter: marker,
		Baselines: stubBaselineSource{
			multi: baseline.MultiBaseline{
				// Fully observed 30d window: quality factor 1.0, no bootstrap cap.
				Day30: &baseline.Baseline{Median: 0, MAD: mad, N: maxDay30Returns},
			},
		},
	}
	if mod != nil {
		mod(&cfg)
	}
	orch := New(store, rdb, cfg)

	f := &freezeFixture{
		orch:   orch,
		store:  store,
		marker: marker,
		rdb:    rdb,
		mr:     mr,
		pair:   pair,
		now:    time.Date(2026, 7, 25, 12, 0, 0, 0, time.UTC),
	}
	orch.clock = func() time.Time { return f.now }

	orch.prevVWAPs[f.stateKey()] = big.NewRat(lkgQuoteAmount, lkgBaseAmount)
	if err := rdb.Set(context.Background(), f.vwapKey(), lkgFormatted, time.Minute).Err(); err != nil {
		t.Fatalf("seed LKG: %v", err)
	}
	return f
}

func (f *freezeFixture) stateKey() string {
	return f.pair.String() + ":" + freezeTestWindow.String()
}

func (f *freezeFixture) vwapKey() string {
	return cachekeys.VWAP(f.pair.Base, f.pair.Quote, freezeTestWindow).String()
}

// feed sets the window's trades: one per source, all at quote/base = the price.
func (f *freezeFixture) feed(t *testing.T, quoteAmount int64, sources ...string) {
	t.Helper()
	trades := make([]canonical.Trade, 0, len(sources))
	for _, src := range sources {
		trades = append(trades, makeXLMUSDTrade(t, src,
			lkgBaseAmount/int64(len(sources)),
			quoteAmount/int64(len(sources)),
			f.now.Add(-10*time.Second)))
	}
	f.store.trades = trades
}

// tick advances the fake clock by d, then runs one Tick.
func (f *freezeFixture) tick(t *testing.T, d time.Duration) {
	t.Helper()
	f.now = f.now.Add(d)
	if err := f.orch.Tick(context.Background()); err != nil {
		t.Fatalf("Tick: %v", err)
	}
}

// served returns the value the API would serve for the pair.
func (f *freezeFixture) served(t *testing.T) string {
	t.Helper()
	got, err := f.mr.Get(f.vwapKey())
	if err != nil {
		t.Fatalf("cached VWAP missing: %v", err)
	}
	return got
}

// state returns the orchestrator's live lifecycle state for the pair.
func (f *freezeFixture) state() freeze.State {
	return f.orch.freezeStates[f.stateKey()]
}

// restart swaps in a brand-new Orchestrator on the same Redis, as a deploy would.
func (f *freezeFixture) restart(fm FreezeMarker) *Orchestrator {
	o := New(f.store, f.rdb, Config{
		Pairs:        []canonical.Pair{f.pair},
		Windows:      []time.Duration{freezeTestWindow},
		Interval:     time.Hour,
		FreezeWriter: fm,
		Baselines: stubBaselineSource{
			multi: baseline.MultiBaseline{
				Day30: &baseline.Baseline{Median: 0, MAD: 0.001, N: maxDay30Returns},
			},
		},
	})
	o.clock = func() time.Time { return f.now }
	f.orch = o
	return o
}

// seedDivergence installs a cross-oracle divergence result at the key
// lookupCrossOracle reads, as the divergence worker does in production.
func seedDivergence(t *testing.T, f *freezeFixture, res divergence.CachedResult) {
	t.Helper()
	seedDivergenceCache(t, f.rdb, f.pair, res)
}

// seedDivergenceCache is seedDivergence for harnesses without a freezeFixture.
func seedDivergenceCache(t *testing.T, cache Cache, pair canonical.Pair, res divergence.CachedResult) {
	t.Helper()
	raw, err := json.Marshal(res)
	if err != nil {
		t.Fatalf("marshal divergence result: %v", err)
	}
	if err := cache.Set(context.Background(), cachekeys.Divergence(pair).String(), raw, time.Hour).Err(); err != nil {
		t.Fatalf("seed divergence: %v", err)
	}
}

// agreeingLens is the divergence entry production writes when references sit AT level while we serve servedPrice.
// OurPrice is the served price (mid-freeze, the pinned last-known-good); the release gate reads only Median, against
// the fresh candidate.
func agreeingLens(pair canonical.Pair, servedPrice, level float64) divergence.CachedResult {
	pct := 0.0
	if level > 0 {
		pct = math.Abs(servedPrice-level) / level * 100
	}
	// AgreementCount counts references within tolerance of OurPrice
	// (compare.go CountAgreeing); seed only producible values.
	agreeing := 3
	if pct > 5.0 {
		agreeing = 0
	}
	return divergence.CachedResult{
		PairID:         pair.String(),
		OurPrice:       servedPrice,
		Median:         level,
		DivergencePct:  pct,
		SuccessCount:   3, // ≥ divergenceMinSources: trusted multi-reference signal
		AgreementCount: agreeing,
	}
}

// TestFreezeLifecycle_SingleCleanBucketDoesNotRelease: a second source at the same manipulated price must not clear the freeze; ADR-0019 releases only on confidence > 0.30 AND z < 3.0 for two consecutive buckets past the minimum hold.
func TestFreezeLifecycle_SingleCleanBucketDoesNotRelease(t *testing.T) {
	f := newFreezeFixture(t)

	// Bucket 1: single-source manipulated print → freeze fires.
	f.feed(t, manipQuoteAmount, "soroswap")
	f.tick(t, closedBucket)
	if !f.state().Active() {
		t.Fatal("setup: manipulated single-source bucket did not freeze")
	}
	if got := f.served(t); got != lkgFormatted {
		t.Fatalf("setup: freeze published %q, want the LKG %q", got, lkgFormatted)
	}

	// Bucket 2: same price on TWO venues; source_count = 2 breaks the 3-signal AND.
	f.feed(t, manipQuoteAmount, "soroswap", "phoenix")
	f.tick(t, closedBucket)

	if got := f.served(t); got != lkgFormatted {
		t.Errorf("a second-source bucket released the freeze and published %q; want the held LKG %q (still 61%% off)",
			got, lkgFormatted)
	}
	if !f.state().Active() {
		t.Error("freeze state cleared on a bucket that met no auto-unfreeze condition")
	}
	if f.orch.prevVWAPs[f.stateKey()].Cmp(big.NewRat(lkgQuoteAmount, lkgBaseAmount)) != 0 {
		t.Error("prev-VWAP comparator moved to the manipulated price")
	}
}

// One healthy bucket back at the LKG is half of the two auto-unfreeze needs,
// and the initial hold is a minimum; releasing here lets a parked
// manipulation walk free.
func TestFreezeLifecycle_HoldSurvivesAHealthyBucket(t *testing.T) {
	f := newFreezeFixture(t)
	// References agree with the LKG, so the return TO it is corroborated and may earn the streak.
	seedDivergence(t, f, agreeingLens(f.pair, 0.1242, 0.1242))

	f.feed(t, manipQuoteAmount, "soroswap")
	f.tick(t, closedBucket)
	if !f.state().Active() {
		t.Fatal("setup: freeze did not fire")
	}

	// The first bucket back at LKG is a jump against the shadow comparator
	// and cannot start the streak; the second settled bucket does.
	f.feed(t, lkgQuoteAmount, "soroswap")
	f.tick(t, closedBucket)
	if got := f.state().UnfreezeStreak; got != 0 {
		t.Errorf("UnfreezeStreak = %d on the transition bucket, want 0 (it is a jump)", got)
	}
	f.feed(t, lkgQuoteAmount, "soroswap")
	f.tick(t, closedBucket)

	if got := f.served(t); got != lkgFormatted {
		t.Errorf("served %q during the hold", got)
	}
	if !f.state().Active() {
		t.Error("freeze released inside the initial hold")
	}
	if got := f.state().UnfreezeStreak; got != 1 {
		t.Errorf("UnfreezeStreak = %d after one settled bucket, want 1", got)
	}
}

// Release path: past the initial hold with two healthy buckets the fresh value
// publishes, the marker is DELETED (not left to lapse, which would keep
// flags.frozen true) and the release is counted.
func TestFreezeLifecycle_AutoUnfreezeAfterTwoHealthyBucketsPastTheHold(t *testing.T) {
	f := newFreezeFixture(t)
	before := testutil.ToFloat64(obs.AnomalyFreezeReleasedTotal.WithLabelValues("auto"))

	// Corroborated release candidate, and the full 30-minute hold.
	seedDivergence(t, f, agreeingLens(f.pair, 0.1242, 0.1242))

	f.feed(t, manipQuoteAmount, "soroswap")
	f.tick(t, closedBucket)
	if !f.state().Active() {
		t.Fatal("setup: freeze did not fire")
	}
	if got := testutil.ToFloat64(obs.AnomalyFreezeActive); got != 1 {
		t.Errorf("AnomalyFreezeActive = %v while one pair is frozen, want 1", got)
	}

	// The settling bucket is a jump and must not count toward the streak.
	f.feed(t, lkgQuoteAmount, "soroswap")
	f.tick(t, closedBucket)
	// Two settled healthy buckets, the second after the 30-minute hold.
	f.tick(t, freeze.DefaultInitialHold+time.Minute)
	if !f.state().Active() {
		t.Fatal("released at expiry on a streak of one — the ADR wants two consecutive")
	}
	f.tick(t, closedBucket)

	if f.state().Active() {
		t.Fatalf("still frozen after two consecutive healthy buckets past the hold: %+v", f.state())
	}
	if got := f.served(t); got != lkgFormatted {
		t.Errorf("served %q after release; want the freshly published %q", got, lkgFormatted)
	}
	if f.marker.present {
		t.Error("freeze marker still present after release")
	}
	if f.marker.clears == 0 {
		t.Error("release did not Clear the marker")
	}
	after := testutil.ToFloat64(obs.AnomalyFreezeReleasedTotal.WithLabelValues("auto"))
	if after-before != 1 {
		t.Errorf("AnomalyFreezeReleasedTotal{auto} delta = %v, want 1", after-before)
	}
	// The gauge must fall back to zero, not stay latched.
	if got := testutil.ToFloat64(obs.AnomalyFreezeActive); got != 0 {
		t.Errorf("AnomalyFreezeActive = %v after release, want 0", got)
	}
}

// A pair with no corroborating lens (no divergence entry, no triangulation) cannot prove a calm level is the market
// rather than a parked manipulation, so the streak must not accumulate and the ladder walks to an operator.
func TestFreezeLifecycle_NoLensMeansNoAutoRelease(t *testing.T) {
	f := newFreezeFixture(t)

	f.feed(t, manipQuoteAmount, "soroswap")
	f.tick(t, closedBucket)
	if !f.state().Active() {
		t.Fatal("setup: freeze did not fire")
	}

	// As the release test, but past the uncorroborated 10-minute hold.
	f.feed(t, lkgQuoteAmount, "soroswap")
	f.tick(t, closedBucket)
	f.tick(t, freeze.DefaultUncorroboratedInitialHold+time.Minute)
	f.tick(t, closedBucket)

	if !f.state().Active() {
		t.Fatal("a pair with no corroborating lens auto-released")
	}
	if got := f.state().UnfreezeStreak; got != 0 {
		t.Errorf("UnfreezeStreak = %d with no lens, want 0", got)
	}
	if got := f.served(t); got != lkgFormatted {
		t.Errorf("served %q; want the held LKG %q", got, lkgFormatted)
	}
}

// TestFreezeLifecycle_ExtendsThenEscalates: a held manipulation earns no release, so each hold expiry grants one 30-minute extension until four are spent, then it escalates to operator review.
// The streak counts only buckets whose FRESH candidate a lens agrees with; mid-freeze OurPrice = Median = LKG, so the candidate-vs-median check (61% >> 5%) refuses it.
func TestFreezeLifecycle_ExtendsThenEscalates(t *testing.T) {
	f := newFreezeFixture(t)
	beforeExt := testutil.ToFloat64(obs.AnomalyFreezeExtensionsTotal)
	beforeEsc := testutil.ToFloat64(obs.AnomalyFreezeEscalatedTotal)

	// The reachable mid-freeze lens state: references at the served LKG.
	seedDivergence(t, f, agreeingLens(f.pair, 0.1242, 0.1242))

	f.feed(t, manipQuoteAmount, "soroswap")
	f.tick(t, closedBucket)

	// Each step lands just past the current hold; a lens was consulted, so the hold is 30 minutes.
	f.tick(t, freeze.DefaultInitialHold+time.Minute)
	for i := 2; i <= freeze.DefaultMaxExtensions; i++ {
		f.tick(t, freeze.DefaultExtension+time.Minute)
		used := f.state().ExtensionsUsed
		if used != i {
			t.Fatalf("after expiry %d: ExtensionsUsed = %d, want %d", i, used, i)
		}
		if f.state().Escalated {
			t.Fatalf("escalated after only %d extensions, want %d",
				used, freeze.DefaultMaxExtensions)
		}
	}
	if got := testutil.ToFloat64(obs.AnomalyFreezeExtensionsTotal) - beforeExt; got != float64(freeze.DefaultMaxExtensions) {
		t.Errorf("extensions counter delta = %v, want %d", got, freeze.DefaultMaxExtensions)
	}

	// One more expiry: the ladder is spent → escalate.
	f.tick(t, freeze.DefaultExtension+time.Minute)
	if !f.state().Escalated {
		t.Fatalf("did not escalate after %d extensions: %+v", freeze.DefaultMaxExtensions, f.state())
	}
	if got := testutil.ToFloat64(obs.AnomalyFreezeEscalatedTotal) - beforeEsc; got != 1 {
		t.Errorf("escalation counter delta = %v, want 1 (the P1 alert's only producer)", got)
	}
	if got := f.served(t); got != lkgFormatted {
		t.Errorf("served %q while escalated; want the LKG %q", got, lkgFormatted)
	}

	// An escalated freeze holds "until manual unfreeze" (ADR-0019), however healthy the pair looks.
	f.feed(t, lkgQuoteAmount, "soroswap")
	f.tick(t, closedBucket)
	f.tick(t, closedBucket)
	f.tick(t, freeze.DefaultExtension+time.Minute)
	if !f.state().Active() {
		t.Error("escalated freeze auto-unfroze")
	}
	if got := f.served(t); got != lkgFormatted {
		t.Errorf("escalated freeze published %q", got)
	}
}

// TestFreezeLifecycle_SustainedUnscoreableRunEscalates: a frozen pair whose buckets can no longer be
// scored (empty/thin, or no baseline) slides up to MaxExtensions times, then escalates to an operator
// through the P1 counter; it never auto-releases and keeps serving the LKG.
func TestFreezeLifecycle_SustainedUnscoreableRunEscalates(t *testing.T) {
	cases := []struct {
		name       string
		unscorable func(t *testing.T, f *freezeFixture)
	}{
		{name: "unpriced", unscorable: func(_ *testing.T, f *freezeFixture) { f.store.trades = nil }},
		{name: "no_baseline", unscorable: func(t *testing.T, f *freezeFixture) {
			f.orch.cfg.Baselines = stubBaselineSource{err: errors.New("no baseline row")}
			f.feed(t, lkgQuoteAmount, "soroswap")
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFreezeFixture(t)
			beforeSlid := testutil.ToFloat64(obs.AnomalyFreezeHeldUnscoredTotal)
			beforeEsc := testutil.ToFloat64(obs.AnomalyFreezeEscalatedTotal)

			f.feed(t, manipQuoteAmount, "soroswap")
			f.tick(t, closedBucket)
			if !f.state().Active() {
				t.Fatal("setup: freeze did not fire")
			}

			tc.unscorable(t, f)
			step := freeze.DefaultUncorroboratedInitialHold + time.Minute
			for i := 1; i <= freeze.DefaultMaxExtensions; i++ {
				f.tick(t, step)
				step = freeze.DefaultExtension + time.Minute
				if st := f.state(); st.UnscoredSlides != i || st.Escalated || st.ExtensionsUsed != 0 {
					t.Fatalf("unscored expiry %d: %+v, want slides=%d, not escalated", i, st, i)
				}
			}
			if got := testutil.ToFloat64(obs.AnomalyFreezeHeldUnscoredTotal) - beforeSlid; got != float64(freeze.DefaultMaxExtensions) {
				t.Errorf("held_unscored delta = %v, want %d", got, freeze.DefaultMaxExtensions)
			}

			f.tick(t, step)
			if st := f.state(); !st.Active() || !st.Escalated {
				t.Fatalf("sustained unscored run did not escalate: %+v", st)
			}
			if got := testutil.ToFloat64(obs.AnomalyFreezeEscalatedTotal) - beforeEsc; got != 1 {
				t.Errorf("escalation counter delta = %v, want 1", got)
			}
			if got := f.served(t); got != lkgFormatted {
				t.Errorf("served %q after escalation; want the LKG %q", got, lkgFormatted)
			}

			// Operator-only from here: scoring recovering does not release it.
			f.orch.cfg.Baselines = stubBaselineSource{multi: baseline.MultiBaseline{
				Day30: &baseline.Baseline{Median: 0, MAD: 0.001, N: maxDay30Returns},
			}}
			f.feed(t, lkgQuoteAmount, "soroswap")
			for range 3 {
				f.tick(t, closedBucket)
			}
			if !f.state().Active() {
				t.Error("escalated freeze auto-released once scoring returned")
			}
		})
	}
}

// A freeze with a corroborating lens (trusted cross-oracle result) serves the
// ADR's 30 minutes; with no lens at all it serves 10, since false freezes
// concentrate there and bill the customer in stale LKG price.
func TestFreezeLifecycle_CorroborationScalesInitialHold(t *testing.T) {
	holdFor := func(t *testing.T, seedCrossOracle bool) (freeze.State, time.Duration) {
		t.Helper()
		f := newFreezeFixture(t)
		if seedCrossOracle {
			seedDivergence(t, f, divergence.CachedResult{
				PairID:         f.pair.String(),
				DivergencePct:  0.3, // inside tolerance
				SuccessCount:   3,   // above divergenceMinSources
				AgreementCount: 2,
			})
		}
		f.feed(t, manipQuoteAmount, "soroswap")
		f.tick(t, closedBucket)
		if !f.state().Active() {
			t.Fatal("setup: freeze did not fire")
		}
		return f.state(), f.state().HoldUntil.Sub(f.now)
	}

	uncorrState, uncorrHold := holdFor(t, false)
	corrState, corrHold := holdFor(t, true)

	if uncorrState.Corroborated {
		t.Error("pair with no cross-oracle and no triangulation read as corroborated")
	}
	if !corrState.Corroborated {
		t.Fatal("pair with a trusted cross-oracle result read as uncorroborated")
	}
	if uncorrHold != freeze.DefaultUncorroboratedInitialHold {
		t.Errorf("uncorroborated initial hold = %v, want %v",
			uncorrHold, freeze.DefaultUncorroboratedInitialHold)
	}
	if corrHold != freeze.DefaultInitialHold {
		t.Errorf("corroborated initial hold = %v, want ADR-0019's %v",
			corrHold, freeze.DefaultInitialHold)
	}
	if uncorrHold >= corrHold {
		t.Errorf("uncorroborated hold %v is not shorter than corroborated %v", uncorrHold, corrHold)
	}
}

// The marker's expiry must cover the remaining hold plus the silence grace,
// and the LKG value must outlive it: a short marker ends a freeze early under
// a stalled aggregator.
func TestFreezeLifecycle_MarkerTTLCoversTheHold(t *testing.T) {
	f := newFreezeFixture(t)
	f.feed(t, manipQuoteAmount, "soroswap")
	f.tick(t, closedBucket)

	if len(f.marker.marks) != 1 {
		t.Fatalf("marker written %d times, want 1", len(f.marker.marks))
	}
	m := f.marker.marks[0]
	want := freeze.DefaultUncorroboratedInitialHold + freeze.DefaultMarkerGrace
	if m.ttl != want {
		t.Errorf("marker TTL = %v, want hold+grace %v", m.ttl, want)
	}
	if m.frozenValue != lkgFormatted {
		t.Errorf("frozen value = %q, want the LKG %q", m.frozenValue, lkgFormatted)
	}
	if m.state.HoldUntil.IsZero() || m.state.FiredAt.IsZero() {
		t.Errorf("marker carries no lifecycle state: %+v", m.state)
	}
	if ttl := f.mr.TTL(f.vwapKey()); ttl != want {
		t.Errorf("LKG VWAP TTL = %v, want %v (it must outlive the marker)", ttl, want)
	}
}

// ADR-0019 operator override: deleting the marker force-unfreezes. The
// orchestrator must notice, or its in-memory ladder re-writes the marker.
func TestFreezeLifecycle_OperatorOverrideReleases(t *testing.T) {
	f := newFreezeFixture(t)
	before := testutil.ToFloat64(obs.AnomalyFreezeReleasedTotal.WithLabelValues("operator"))

	f.feed(t, manipQuoteAmount, "soroswap")
	f.tick(t, closedBucket)
	if !f.state().Active() {
		t.Fatal("setup: freeze did not fire")
	}

	// Operator clears the marker out of band, mid-hold.
	f.marker.present = false

	f.tick(t, closedBucket)
	if f.state().Active() {
		t.Fatalf("in-memory ladder survived the operator override: %+v", f.state())
	}
	if got := f.served(t); got != manipFormatted {
		t.Errorf("served %q after the override; want the fresh bucket %q", got, manipFormatted)
	}
	after := testutil.ToFloat64(obs.AnomalyFreezeReleasedTotal.WithLabelValues("operator"))
	if after-before != 1 {
		t.Errorf("AnomalyFreezeReleasedTotal{operator} delta = %v, want 1", after-before)
	}
}

// A restart mid-freeze must not restart the 2-hour escalation clock nor publish the refused bucket. The new process
// has no prev-VWAP comparator, so it holds on the marker state alone: an unscored bucket is no evidence of recovery.
func TestFreezeLifecycle_RehydratesLadderAcrossRestart(t *testing.T) {
	f := newFreezeFixture(t)
	f.feed(t, manipQuoteAmount, "soroswap")
	f.tick(t, closedBucket)
	f.tick(t, freeze.DefaultUncorroboratedInitialHold+time.Minute) // one extension
	if got := f.state().ExtensionsUsed; got != 1 {
		t.Fatalf("setup: ExtensionsUsed = %d, want 1", got)
	}

	restarted := f.restart(f.marker)
	f.tick(t, closedBucket)

	st := restarted.freezeStates[f.stateKey()]
	if !st.Active() {
		t.Fatal("restarted aggregator lost the freeze and would publish the manipulated bucket")
	}
	if st.ExtensionsUsed != 1 {
		t.Errorf("ExtensionsUsed = %d after restart, want 1 (the escalation clock restarted)", st.ExtensionsUsed)
	}
	if got := f.served(t); got != lkgFormatted {
		t.Errorf("restarted aggregator published %q, want the held LKG %q", got, lkgFormatted)
	}
}

// flakyLoadFreezeMarker fails the next loadErrs marker reads, like a Redis
// still loading its dataset on the first tick after a restart.
type flakyLoadFreezeMarker struct {
	*recordingFreezeMarker
	loadErrs int
}

func (m *flakyLoadFreezeMarker) LoadState(ctx context.Context, asset, quote canonical.Asset) (freeze.State, bool, error) {
	if m.loadErrs > 0 {
		m.loadErrs--
		return freeze.State{}, false, errors.New("LOADING Redis is loading the dataset in memory")
	}
	return m.recordingFreezeMarker.LoadState(ctx, asset, quote)
}

// A marker read that errors on a restarted process's first evaluation is not evidence the pair is unfrozen. That
// bucket is unscored and cannot re-fire the freeze, so the read must withhold and retry rather than cache
// never-frozen.
func TestFreezeLifecycle_ColdMarkerReadErrorWithholdsAndRetries(t *testing.T) {
	f := newFreezeFixture(t)
	f.feed(t, manipQuoteAmount, "soroswap")
	f.tick(t, closedBucket)
	if !f.state().Active() {
		t.Fatal("setup: the manipulated bucket did not freeze the pair")
	}

	flaky := &flakyLoadFreezeMarker{recordingFreezeMarker: f.marker, loadErrs: 1}
	f.restart(flaky)

	f.tick(t, closedBucket)
	if got := f.served(t); got != lkgFormatted {
		t.Fatalf("marker read failed on a cold key and the aggregator published %q; want the held LKG %q", got, lkgFormatted)
	}
	if !f.marker.present {
		t.Error("a failed marker read cleared the freeze marker")
	}

	f.tick(t, closedBucket)
	if !f.state().Active() {
		t.Error("the marker was never re-read after the failed read: the freeze was not rehydrated")
	}
	if got := f.served(t); got != lkgFormatted {
		t.Errorf("after the rehydrate the aggregator published %q, want the held LKG %q", got, lkgFormatted)
	}
}

// Phase 1 (per-class deviation) and Phase 2 (per-asset baseline) share ONE lifecycle per freeze:<asset>:<quote> key.
// Two owners would truncate a Phase 2 hold or hold forever without escalating; a Phase 1 freeze keeps holding after
// it stops flagging.
func TestFreezeLifecycle_Phase1SharesTheLadder(t *testing.T) {
	pair := xlmUsdtPair(t)
	cache, mr := newTestRedis(t)
	marker := &recordingFreezeMarker{}
	store := &mockStore{}
	o := New(store, cache, Config{
		Pairs:        []canonical.Pair{pair},
		Windows:      []time.Duration{5 * time.Minute},
		Interval:     time.Hour,
		Anomaly:      newAnomalyChecker(t, pair), // stablecoin: freeze at 2% deviation
		FreezeWriter: marker,
	})
	now := time.Date(2026, 7, 25, 12, 0, 0, 0, time.UTC)
	o.clock = func() time.Time { return now }

	stateKey := pair.String() + ":" + (5 * time.Minute).String()
	o.prevVWAPs[stateKey] = big.NewRat(1, 1)
	cacheKey := cachekeys.VWAP(pair.Base, pair.Quote, 5*time.Minute).String()
	if err := cache.Set(context.Background(), cacheKey, "1.000000000000", time.Minute).Err(); err != nil {
		t.Fatalf("seed LKG: %v", err)
	}

	// 110% deviation on a single source → Phase 1 freezes.
	store.trades = []canonical.Trade{
		buildTrade(t, big.NewInt(100_000_000), big.NewInt(210_000_000), now),
	}
	if err := o.Tick(context.Background()); err != nil {
		t.Fatalf("Tick: %v", err)
	}
	st := o.freezeStates[stateKey]
	if !st.Active() {
		t.Fatal("Phase 1 freeze did not enter the lifecycle")
	}
	if got := st.HoldUntil.Sub(now); got != freeze.DefaultUncorroboratedInitialHold {
		t.Errorf("Phase 1 hold = %v, want the uncorroborated %v (no corroboration signal before the confidence step)",
			got, freeze.DefaultUncorroboratedInitialHold)
	}

	// Back at the LKG: Phase 1 now says Allow.
	store.trades = []canonical.Trade{
		buildTrade(t, big.NewInt(100_000_000), big.NewInt(100_000_000), now),
	}
	now = now.Add(30 * time.Second)
	if err := o.Tick(context.Background()); err != nil {
		t.Fatalf("Tick: %v", err)
	}
	if !o.freezeStates[stateKey].Active() {
		t.Error("Phase 1 freeze ended the moment Phase 1 stopped flagging the pair")
	}
	if got, err := mr.Get(cacheKey); err != nil || got != "1.000000000000" {
		t.Errorf("cached VWAP = %q (err %v); the held LKG must not be overwritten", got, err)
	}
}

// windowRoutedStore returns a different trade fixture per WINDOW, keyed by the
// query range width, so one tick can drive two windows of a pair down divergent
// freeze paths (mockStore is per-pair only).
type windowRoutedStore struct {
	byWindow map[time.Duration][]canonical.Trade
}

func (s *windowRoutedStore) TradesInRange(
	_ context.Context, _ canonical.Pair, from, to time.Time, _ int,
) ([]canonical.Trade, error) {
	return s.byWindow[to.Sub(from)], nil
}

// newTwoWindowFreeze wires two windows (5m, 1h) for one pair, both seeded at
// the LKG, with a per-window store; the closures drive the shared clock.
func newTwoWindowFreeze(t *testing.T) (
	orch *Orchestrator,
	marker *recordingFreezeMarker,
	feed func(shortQuote, longQuote int64),
	tick func(d time.Duration),
	served func(w time.Duration) string,
	shortWindow, longWindow time.Duration,
	pair canonical.Pair,
) {
	t.Helper()
	shortWindow, longWindow = 5*time.Minute, time.Hour
	pair = xlmUSDPair(t)
	rdb, mr := newTestRedis(t)
	marker = &recordingFreezeMarker{}
	store := &windowRoutedStore{byWindow: map[time.Duration][]canonical.Trade{}}

	orch = New(store, rdb, Config{
		Pairs:        []canonical.Pair{pair},
		Windows:      []time.Duration{shortWindow, longWindow},
		Interval:     time.Hour,
		FreezeWriter: marker,
		Baselines: stubBaselineSource{
			multi: baseline.MultiBaseline{
				Day30: &baseline.Baseline{Median: 0, MAD: 0.001, N: maxDay30Returns},
			},
		},
	})
	now := time.Date(2026, 7, 25, 12, 0, 0, 0, time.UTC)
	orch.clock = func() time.Time { return now }

	lkg := big.NewRat(lkgQuoteAmount, lkgBaseAmount)
	for _, w := range []time.Duration{shortWindow, longWindow} {
		orch.prevVWAPs[pair.String()+":"+w.String()] = new(big.Rat).Set(lkg)
		k := cachekeys.VWAP(pair.Base, pair.Quote, w).String()
		if err := rdb.Set(context.Background(), k, lkgFormatted, time.Hour).Err(); err != nil {
			t.Fatalf("seed LKG for %v: %v", w, err)
		}
	}

	feed = func(shortQuote, longQuote int64) {
		ts := now.Add(-10 * time.Second)
		store.byWindow[shortWindow] = []canonical.Trade{
			makeXLMUSDTrade(t, "soroswap", lkgBaseAmount, shortQuote, ts),
		}
		store.byWindow[longWindow] = []canonical.Trade{
			makeXLMUSDTrade(t, "soroswap", lkgBaseAmount, longQuote, ts),
		}
	}
	tick = func(d time.Duration) {
		now = now.Add(d)
		if err := orch.Tick(context.Background()); err != nil {
			t.Fatalf("Tick: %v", err)
		}
	}
	served = func(w time.Duration) string {
		got, err := mr.Get(cachekeys.VWAP(pair.Base, pair.Quote, w).String())
		if err != nil {
			t.Fatalf("cached VWAP missing for %v: %v", w, err)
		}
		return got
	}
	return orch, marker, feed, tick, served, shortWindow, longWindow, pair
}

// TestFreezeLifecycle_SiblingWindowReleaseKeepsLongWindowFrozen: marker, ladder and lookup are keyed by (asset, quote) but the lifecycle runs per window, so a short-window release must not clear the marker under a still-frozen longer window.
func TestFreezeLifecycle_SiblingWindowReleaseKeepsLongWindowFrozen(t *testing.T) {
	orch, marker, feed, tick, served, shortWindow, longWindow, pair := newTwoWindowFreeze(t)
	shortKey := pair.String() + ":" + shortWindow.String()
	longKey := pair.String() + ":" + longWindow.String()
	lkg := big.NewRat(lkgQuoteAmount, lkgBaseAmount)

	// References agree with the LKG: the short window's return is release-corroborated;
	// the long window's swinging manipulation never is.
	seedDivergenceCache(t, orch.cache, pair, agreeingLens(pair, 0.1242, 0.1242))

	// Tick 1: manipulated print on BOTH windows → both freeze.
	feed(manipQuoteAmount, manipQuoteAmount)
	tick(closedBucket)
	if !orch.freezeStates[shortKey].Active() || !orch.freezeStates[longKey].Active() {
		t.Fatalf("setup: both windows should freeze (short=%v long=%v)",
			orch.freezeStates[shortKey].Active(), orch.freezeStates[longKey].Active())
	}
	if !marker.present {
		t.Fatal("setup: freeze marker should be present after both windows froze")
	}

	// Short recovers (its first healthy bucket settles the level); the long
	// window keeps swinging, since a HELD level reads calm per tick.
	feed(lkgQuoteAmount, manipQuoteAmount)
	tick(closedBucket)
	// Past the 30-minute hold: short has streak=1, long fires on a fresh swing.
	feed(lkgQuoteAmount, manipQuoteAmount*3/2)
	tick(freeze.DefaultInitialHold + time.Minute)
	if !orch.freezeStates[shortKey].Active() {
		t.Fatal("short window released on a single healthy bucket; ADR-0019 needs two consecutive")
	}
	if !orch.freezeStates[longKey].Active() {
		t.Fatal("long window released while still manipulated")
	}

	// Short window's SECOND consecutive healthy bucket releases; long swings again.
	feed(lkgQuoteAmount, manipQuoteAmount*2)
	tick(closedBucket)

	if orch.freezeStates[shortKey].Active() {
		t.Fatal("short window did not auto-release after two healthy buckets past the hold")
	}

	// The shared marker, the long window's lifecycle and its LKG must survive.
	if !marker.present {
		t.Error("W3-freeze-1: short-window release cleared the shared freeze marker while the long window is frozen")
	}
	if !orch.freezeStates[longKey].Active() {
		t.Error("W3-freeze-1: long window read the cleared marker as an operator override")
	}
	if got := served(longWindow); got != lkgFormatted {
		t.Errorf("W3-freeze-1: long window published %q; want the held LKG %q", got, lkgFormatted)
	}
	if orch.prevVWAPs[longKey].Cmp(lkg) != 0 {
		t.Error("W3-freeze-1: long window's prev-VWAP comparator advanced off the LKG")
	}
}

// The sibling-active check on the shared marker Clear must not block an
// operator force-unfreeze: deleting the marker releases EVERY window, each
// observing the missing marker in loadFreezeState.
func TestFreezeLifecycle_OperatorOverrideReleasesAllWindows(t *testing.T) {
	orch, marker, feed, tick, _, shortWindow, longWindow, pair := newTwoWindowFreeze(t)
	shortKey := pair.String() + ":" + shortWindow.String()
	longKey := pair.String() + ":" + longWindow.String()

	feed(manipQuoteAmount, manipQuoteAmount)
	tick(closedBucket)
	if !orch.freezeStates[shortKey].Active() || !orch.freezeStates[longKey].Active() {
		t.Fatal("setup: both windows should be frozen")
	}

	// Operator deletes the marker out of band.
	marker.present = false

	feed(manipQuoteAmount, manipQuoteAmount)
	tick(closedBucket)

	if orch.freezeStates[shortKey].Active() {
		t.Error("operator override left the short window frozen")
	}
	if orch.freezeStates[longKey].Active() {
		t.Error("operator override left the LONG window frozen")
	}
}

// bandQuoteAmount is +2.5% over the LKG (0.127305), where the phases DISAGREE:
// Phase 1 (FreezePct 2%) fires on it, but Phase 2 (MAD 0.02) scores z = 1.25 < 3
// with confidence ~0.49 > 0.30, i.e. healthy.
const bandQuoteAmount = 127_305_000_000 // 0.127305, +2.5% vs the 0.1242 LKG

// TestFreezeLifecycle_Phase1FreezeReleasesWhenAnomalyClears: Phase 1 measures against the pinned LKG, so a residual level re-fires it every bucket; Phase 2 must drive the lifecycle once a freeze is active so the auto-unfreeze streak can accrue.
func TestFreezeLifecycle_Phase1FreezeReleasesWhenAnomalyClears(t *testing.T) {
	pair := xlmUSDPair(t)
	// MAD 0.02: the 2.5% band bucket scores z = 1.25, below the auto-unfreeze bound.
	f := newFreezeFixtureWith(t, 0.02, func(c *Config) {
		c.Anomaly = newAnomalyChecker(t, pair) // native forced to stablecoin: FreezePct 2%
	})
	// References sit at the residual band level, so the release candidate is corroborated.
	seedDivergence(t, f, agreeingLens(pair, 0.1242, 0.127305))

	// A manipulated single-source spike: Phase 1 freezes.
	f.feed(t, manipQuoteAmount, "soroswap")
	f.tick(t, closedBucket)
	if !f.state().Active() {
		t.Fatal("setup: manipulated single-source bucket did not enter a Phase 1 freeze")
	}
	if got := f.served(t); got != lkgFormatted {
		t.Fatalf("setup: freeze published %q, want the LKG %q held", got, lkgFormatted)
	}

	// The anomaly clears to the band: healthy by Phase 2 but past Phase 1's 2%
	// threshold. Require a release within a bounded number of ticks; each tick
	// advances far enough that two healthy buckets straddle the initial hold.
	const maxTicks = 8
	released := false
	for i := 0; i < maxTicks; i++ {
		f.feed(t, bandQuoteAmount, "soroswap")
		f.tick(t, 6*time.Minute)
		if !f.state().Active() {
			released = true
			break
		}
	}
	if !released {
		t.Fatalf("W3-freeze-3: Phase 1 freeze never released after the anomaly cleared; stuck after %d ticks (state=%+v)",
			maxTicks, f.state())
	}

	// Released: the live band price is served (not the LKG), the marker is
	// cleared, and the comparator advances off the LKG so the freeze self-heals.
	wantBand := formatRatFixed(big.NewRat(bandQuoteAmount, lkgBaseAmount), 12)
	if got := f.served(t); got != wantBand {
		t.Errorf("after release served %q, want the freshly published live price %q (LKG was %q)",
			got, wantBand, lkgFormatted)
	}
	if f.marker.present {
		t.Error("freeze marker still present after release")
	}
	if f.orch.prevVWAPs[f.stateKey()].Cmp(big.NewRat(lkgQuoteAmount, lkgBaseAmount)) == 0 {
		t.Error("prev-VWAP comparator still pinned to the LKG after release; Phase 1 would re-fire")
	}
}

// TestFreezeLifecycle_AutoUnfreezeAtANewStablePriceLevel: a market that settles at a new level (~6% above LKG) must release; frozenPrevVWAPs scores each refused bucket against the previous refused one, so z measures calm now, not drift since freeze.
func TestFreezeLifecycle_AutoUnfreezeAtANewStablePriceLevel(t *testing.T) {
	// 0.1317: +6.04% from the LKG. z ~ 60 against the pinned prev, 0 tick-over-tick.
	const driftedQuoteAmount = 131_700_000_000
	const driftedFormatted = "0.131700000000"

	f := newFreezeFixture(t)
	before := testutil.ToFloat64(obs.AnomalyFreezeReleasedTotal.WithLabelValues("auto"))
	// A genuine repricing carries the references with it: Median at the new level
	// while OurPrice is still the pinned LKG. That separates this release from the
	// held manipulation in ExtendsThenEscalates, whose references stay at the LKG.
	seedDivergence(t, f, agreeingLens(f.pair, 0.1242, 0.1317))

	f.feed(t, manipQuoteAmount, "soroswap")
	f.tick(t, closedBucket)
	if !f.state().Active() {
		t.Fatal("setup: freeze did not fire")
	}

	// The first bucket at the new level is a real jump: no streak, still refused.
	f.feed(t, driftedQuoteAmount, "soroswap")
	f.tick(t, closedBucket)
	if !f.state().Active() {
		t.Fatal("released inside the initial hold")
	}

	// Two buckets AT the new level, the second after the 30-minute hold expires.
	f.feed(t, driftedQuoteAmount, "soroswap")
	f.tick(t, freeze.DefaultInitialHold+time.Minute)
	f.feed(t, driftedQuoteAmount, "soroswap")
	f.tick(t, closedBucket)

	if f.state().Active() {
		t.Fatalf("still frozen after a NEW stable level held two buckets past the hold (drift ratchet): %+v", f.state())
	}
	if got := f.served(t); got != driftedFormatted {
		t.Errorf("served %q after release; want the freshly published new-level %q", got, driftedFormatted)
	}
	if f.marker.present {
		t.Error("freeze marker still present after release")
	}
	after := testutil.ToFloat64(obs.AnomalyFreezeReleasedTotal.WithLabelValues("auto"))
	if after-before != 1 {
		t.Errorf("AnomalyFreezeReleasedTotal{auto} delta = %v, want 1", after-before)
	}
}

// TestFreezeLifecycle_RefireAfterOverrideReturnsEscalated pins that force-unfreezing an escalated pair whose anomaly
// is still live does not zero the state: a re-fire as a fresh hold with extensions_used=0 would not page again for
// two hours.
func TestFreezeLifecycle_RefireAfterOverrideReturnsEscalated(t *testing.T) {
	f := newFreezeFixture(t)
	escalated := freeze.State{
		FiredAt:        f.now.Add(-3 * time.Hour),
		HoldUntil:      f.now.Add(20 * time.Minute),
		ExtensionsUsed: freeze.DefaultMaxExtensions,
		Escalated:      true,
	}
	f.orch.freezeStates[f.stateKey()] = escalated
	f.marker.present, f.marker.state = true, escalated
	beforeEsc := testutil.ToFloat64(obs.AnomalyFreezeEscalatedTotal)
	beforeRefire := testutil.ToFloat64(obs.AnomalyFreezeRefiredAfterOverrideTotal)

	// Override: the marker goes; the next bucket publishes, as asked.
	f.marker.present = false
	f.feed(t, manipQuoteAmount, "soroswap")
	f.tick(t, closedBucket)
	if f.state().Active() {
		t.Fatalf("setup: the override did not release: %+v", f.state())
	}

	// Still anomalous one bucket later.
	f.feed(t, manipQuoteAmount*3/2, "soroswap")
	f.tick(t, closedBucket)
	st := f.state()
	if !st.Active() || !st.Escalated || st.ExtensionsUsed != freeze.DefaultMaxExtensions {
		t.Fatalf("re-fire after override = %+v, want the escalated ladder resumed", st)
	}
	if got := testutil.ToFloat64(obs.AnomalyFreezeEscalatedTotal) - beforeEsc; got != 1 {
		t.Errorf("escalation counter delta = %v, want 1: the P1 must page again", got)
	}
	if got := testutil.ToFloat64(obs.AnomalyFreezeRefiredAfterOverrideTotal) - beforeRefire; got != 1 {
		t.Errorf("refired-after-override counter delta = %v, want 1", got)
	}
}

// TestFreezeLifecycle_ReleaseModeTellsOperatorFromLapse pins that a live freeze whose marker and ladder are gone is
// not counted as mode=operator; freeze-unfreeze's tombstone separates a manual unfreeze from a lapse.
func TestFreezeLifecycle_ReleaseModeTellsOperatorFromLapse(t *testing.T) {
	for _, tc := range []struct {
		name      string
		tombstone bool
		want      string
	}{
		{name: "freeze_unfreeze", tombstone: true, want: "operator"},
		{name: "lapse", tombstone: false, want: "lapsed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newWiredFreezeFixture(t)
			w, ok := f.orch.cfg.FreezeWriter.(*freeze.Writer)
			if !ok {
				t.Fatal("setup: the wired fixture must use freeze.Writer")
			}
			f.feed(t, manipQuoteAmount, "soroswap")
			f.advance(t, closedBucket)
			if !f.state().Active() {
				t.Fatal("setup: freeze did not fire")
			}

			ctx := context.Background()
			if tc.tombstone {
				if err := w.RecordOverride(ctx, f.pair.Base, f.pair.Quote, "oncall", "verified by hand"); err != nil {
					t.Fatalf("RecordOverride: %v", err)
				}
			}
			if err := w.Clear(ctx, f.pair.Base, f.pair.Quote); err != nil {
				t.Fatalf("Clear: %v", err)
			}
			before := map[string]float64{}
			for _, m := range []string{"operator", "lapsed"} {
				before[m] = testutil.ToFloat64(obs.AnomalyFreezeReleasedTotal.WithLabelValues(m))
			}

			f.advance(t, closedBucket)
			if f.state().Active() {
				t.Fatalf("setup: the missing marker did not release: %+v", f.state())
			}
			for _, m := range []string{"operator", "lapsed"} {
				want := 0.0
				if m == tc.want {
					want = 1
				}
				if got := testutil.ToFloat64(obs.AnomalyFreezeReleasedTotal.WithLabelValues(m)) - before[m]; got != want {
					t.Errorf("AnomalyFreezeReleasedTotal{%s} delta = %v, want %v", m, got, want)
				}
			}
		})
	}
}

// TestFreezeLifecycle_ReleaseDuringRedisLossKeepsEscalatedSibling drives the real entry point: after a deploy the 5m
// window is live, the 1h window (under the volume floor) has not reached the freeze step, Redis loses the marker, and
// the 5m window earns its release.
func TestFreezeLifecycle_ReleaseDuringRedisLossKeepsEscalatedSibling(t *testing.T) {
	f := newProductionWiredFixture(t)
	ctx := context.Background()
	_, recovering := f.freezeBoth(f.newOrch())

	o := f.newOrch() // the deploy: every key cold
	o.freezeStates[f.key(f.short)] = recovering
	f.flushRedis()

	refused := o.stepFreezeLifecycle(ctx, f.pair, f.short, f.key(f.short), healthySignal(),
		coldSiblingDecision())
	if refused {
		t.Fatal("setup: the 5m window was expected to earn its release on this tick")
	}
	if f.store.retired {
		t.Error("the 5m window's release retired the WHOLE durable record during a Redis loss")
	}
	if got := f.store.windows[f.long]; !got.Escalated || got.ExtensionsUsed != freeze.DefaultMaxExtensions {
		t.Errorf("1h durable ladder after the 5m release = %+v, want the escalated ladder intact", got)
	}
	if f.store.windows[f.short].Active() {
		t.Error("the released 5m window's durable ladder survived its release")
	}

	// The 1h window's next qualifying bucket: its first evaluation in this
	// process, against the only record left.
	st, overridden, err := o.loadFreezeState(ctx, f.pair, f.long, f.key(f.long))
	if err != nil {
		t.Fatalf("loadFreezeState: %v", err)
	}
	if overridden {
		t.Error("a Redis loss read as the operator override for the 1h window")
	}
	out := o.cfg.Phase2Thresholds.Lifecycle.Evaluate(st, healthySignal())
	if !st.Escalated || !out.Frozen {
		t.Errorf("1h window after its sibling's release: state=%+v Frozen=%v, want it escalated and "+
			"FROZEN — ADR-0019 holds an escalated freeze until manual unfreeze, and it published",
			st, out.Frozen)
	}
}

// TestFreezeLifecycle_RestartAfterOutageKeepsLapsedEscalatedWindow: the aggregator was down longer than the 1h
// escalated hold plus grace, so the marker expired; on restart the 5m window re-marks first and later auto-releases.
// Neither may end the escalation: only an operator does.
func TestFreezeLifecycle_RestartAfterOutageKeepsLapsedEscalatedWindow(t *testing.T) {
	f := newProductionWiredFixture(t)
	ctx := context.Background()
	_, recovering := f.freezeBoth(f.newOrch())
	lapsed := f.store.windows[f.long]
	lapsed.HoldUntil = time.Now().UTC().Add(-36 * time.Minute)
	f.store.windows[f.long] = lapsed
	f.flushRedis()

	o := f.newOrch()
	frozen := freeze.State{FiredAt: time.Now().UTC().Add(-time.Minute), HoldUntil: time.Now().UTC().Add(9 * time.Minute)}
	o.freezeStates[f.key(f.short)] = frozen
	if refused := o.stepFreezeLifecycle(ctx, f.pair, f.short, f.key(f.short), freeze.Signal{Now: time.Now().UTC()},
		coldSiblingDecision()); !refused {
		t.Fatal("setup: an unscored tick must keep the 5m window frozen and re-mark the pair")
	}
	assertEscalatedHeld := func(when string) {
		t.Helper()
		st, overridden, err := o.loadFreezeState(ctx, f.pair, f.long, f.key(f.long))
		if err != nil {
			t.Fatalf("loadFreezeState(1h) %s: %v", when, err)
		}
		out := o.cfg.Phase2Thresholds.Lifecycle.Evaluate(st, healthySignal())
		if overridden || !st.Escalated || !out.Frozen {
			t.Fatalf("1h window %s: state=%+v overridden=%v Frozen=%v, want escalated and FROZEN", when, st, overridden, out.Frozen)
		}
	}
	assertEscalatedHeld("after the 5m window rebuilt the marker")

	o.freezeStates[f.key(f.short)] = recovering
	if refused := o.stepFreezeLifecycle(ctx, f.pair, f.short, f.key(f.short), healthySignal(),
		coldSiblingDecision()); refused {
		t.Fatal("setup: the 5m window was expected to earn its release on this tick")
	}
	if f.store.retired {
		t.Error("the 5m release retired the whole durable record while the 1h window was escalated")
	}
	if got := f.store.windows[f.long]; !got.Escalated {
		t.Errorf("1h durable ladder after the 5m release = %+v, want it escalated", got)
	}
	delete(o.freezeStates, f.key(f.long))
	assertEscalatedHeld("after the 5m window released")
}

// TestFreezeLifecycle_OperatorOverrideStillSticksWithADurableRecord: consulting the durable record before a clear must not defeat freeze-unfreeze; every window sees the absent marker, releases, and nothing re-freezes.
func TestFreezeLifecycle_OperatorOverrideStillSticksWithADurableRecord(t *testing.T) {
	f := newProductionWiredFixture(t)
	ctx := context.Background()
	o := f.newOrch()
	escalated, recovering := f.freezeBoth(o)
	o.freezeStates[f.key(f.long)] = escalated
	o.freezeStates[f.key(f.short)] = recovering

	if err := o.cfg.FreezeWriter.Clear(ctx, f.pair.Base, f.pair.Quote); err != nil {
		t.Fatalf("operator Clear: %v", err)
	}

	for _, w := range []time.Duration{f.short, f.long} {
		if _, overridden, err := o.loadFreezeState(ctx, f.pair, w, f.key(w)); err != nil || !overridden {
			t.Fatalf("window %s did not observe the operator override", w)
		}
		o.releaseFreeze(ctx, f.pair, w, f.key(w), o.freezeStates[f.key(w)], freeze.TransitionOverridden)
		if o.freezeStates[f.key(w)].Active() {
			t.Errorf("window %s is still frozen in memory after the override", w)
		}
	}
	if len(f.store.windows) != 0 {
		t.Errorf("durable ladders after the override = %+v, want none", f.store.windows)
	}
	if st, present, _ := o.cfg.FreezeWriter.LoadState(ctx, f.pair.Base, f.pair.Quote); present {
		t.Errorf("the pair still reads as frozen after the override: %+v", st)
	}
}

// TestFreezeLifecycle_UnpricedBucketsKeepTheFreezeAlive: empty or under-floor buckets must still advance the lifecycle (refreshing marker and ladder), else the next priced bucket reads the lapse as an operator override and publishes the manipulated print.
func TestFreezeLifecycle_UnpricedBucketsKeepTheFreezeAlive(t *testing.T) {
	cases := []struct {
		name         string
		thin, priced func(t *testing.T, f *freezeFixture)
	}{
		{
			name:   "empty",
			thin:   func(_ *testing.T, f *freezeFixture) { f.store.trades = nil },
			priced: func(t *testing.T, f *freezeFixture) { f.feed(t, manipQuoteAmount, "soroswap") },
		},
		{
			name:   "below_min_usd_volume",
			thin:   func(_ *testing.T, f *freezeFixture) { f.orch.cfg.MinUSDVolume = 1e9 },
			priced: func(_ *testing.T, f *freezeFixture) { f.orch.cfg.MinUSDVolume = 0 },
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newWiredFreezeFixture(t)
			operator := obs.AnomalyFreezeReleasedTotal.WithLabelValues("operator")
			before := testutil.ToFloat64(operator)

			f.feed(t, manipQuoteAmount, "soroswap")
			f.advance(t, closedBucket)
			if !f.state().Active() {
				t.Fatal("setup: freeze did not fire")
			}

			// Twenty unpriced buckets: well past the 10-minute hold plus the
			// 5-minute marker and ladder grace.
			tc.thin(t, f)
			for range 20 {
				f.advance(t, closedBucket)
			}
			if !f.mr.Exists(cachekeys.Freeze(f.pair.Base, f.pair.Quote).String()) {
				t.Error("freeze marker lapsed during unpriced buckets: flags.frozen is off for a live freeze")
			}

			tc.priced(t, f)
			f.advance(t, closedBucket)
			st := f.state()
			if !st.Active() {
				t.Fatalf("freeze ended after unpriced buckets: %+v", st)
			}
			if st.ExtensionsUsed != 0 {
				t.Errorf("ExtensionsUsed = %d; unscored buckets must slide the hold, not climb the ladder", st.ExtensionsUsed)
			}
			if got := f.served(t); got != lkgFormatted {
				t.Errorf("served %q, want the held LKG %q", got, lkgFormatted)
			}
			if d := testutil.ToFloat64(operator) - before; d != 0 {
				t.Errorf("AnomalyFreezeReleasedTotal{operator} delta = %v with no operator action", d)
			}
		})
	}
}

// A release must not clear a sibling it has never seen. The marker is pair-scoped with one ladder per window, and "last window" was decided from o.freezeStates alone, which misses windows not yet at the freeze step in this process (under the volume floor, or after a restart).
// Clearing then retired an escalated freeze that ADR-0019 holds until manual unfreeze, leaving nothing to re-fire on.

func coldSiblingDecision() anomaly.Decision {
	return anomaly.Decision{
		Action: anomaly.ActionFreeze,
		Class:  anomaly.ClassCrypto,
		Reason: "phase2:3_signal_AND",
	}
}

// newWiredFreezeFixture is newFreezeFixture with the production writer — a
// real freeze.Writer with a ladder store on the fixture's miniredis — so
// marker and ladder expiry are real. Drive it with advance, not tick.
func newWiredFreezeFixture(t *testing.T) *freezeFixture {
	t.Helper()
	f := newFreezeFixture(t)
	w, err := freeze.NewWriter(f.rdb, 0,
		freeze.WithLadderStore(newSinkShapedLadderStore(), 0),
		freeze.WithClock(func() time.Time { return f.now }))
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}
	f.orch = New(f.store, f.rdb, Config{
		Pairs:        []canonical.Pair{f.pair},
		Windows:      []time.Duration{freezeTestWindow},
		Interval:     time.Hour,
		FreezeWriter: w,
		Baselines: stubBaselineSource{multi: baseline.MultiBaseline{
			Day30: &baseline.Baseline{Median: 0, MAD: 0.001, N: maxDay30Returns},
		}},
	})
	f.orch.clock = func() time.Time { return f.now }
	f.orch.prevVWAPs[f.stateKey()] = big.NewRat(lkgQuoteAmount, lkgBaseAmount)
	// Outlive the first advance; from then on only the freeze keeps it.
	f.mr.SetTTL(f.vwapKey(), 2*closedBucket)
	return f
}

// advance moves both the fixture clock and miniredis's TTL clock by d, then
// runs one Tick.
func (f *freezeFixture) advance(t *testing.T, d time.Duration) {
	t.Helper()
	f.mr.FastForward(d)
	f.tick(t, d)
}

// TestFrozenLeg_DoesNotOutliveTheHold bounds the carry-over: an unevaluated window's in-memory ladder is never advanced or released, so an unbounded read would refuse chains through that pair long after the marker and LKG expired. The bound is hold plus marker grace.
func TestFrozenLeg_DoesNotOutliveTheHold(t *testing.T) {
	leg := xlmUsdtPair(t)
	window := 5 * time.Minute
	cache, _ := newTestRedis(t)
	o := New(nil, cache, Config{
		Pairs:   []canonical.Pair{leg},
		Windows: []time.Duration{window},
	})
	now := time.Date(2026, 9, 18, 12, 0, 0, 0, time.UTC)
	o.clock = func() time.Time { return now }
	grace := o.cfg.Phase2Thresholds.Lifecycle.WithDefaults().MarkerGrace

	st := o.freezeStates[leg.String()+":"+window.String()]
	st.FiredAt = now.Add(-20 * time.Minute)
	st.HoldUntil = now.Add(-time.Minute) // hold over, inside the grace
	o.freezeStates[leg.String()+":"+window.String()] = st
	if !o.frozenLeg(leg, window) {
		t.Error("a leg inside its marker grace must still be refused: its LKG is still in cache")
	}

	now = st.HoldUntil.Add(grace + time.Second)
	if o.frozenLeg(leg, window) {
		t.Error("a leg whose hold and grace have both lapsed is still refused — its marker and " +
			"LKG are gone, and nothing will ever clear this in-memory ladder while the " +
			"window stays empty")
	}

	// A different window of the same pair is not implicated.
	now = st.HoldUntil.Add(-time.Minute)
	if o.frozenLeg(leg, time.Hour) {
		t.Error("the 1h window read as frozen on the 5m window's ladder")
	}
}

// TestFreezeKeepsTheHeldValuesObservationStamp pins the writer half of the observed_at contract: every publish writes the value's :observed_at sibling, and a freeze keeps the stamp alive as long as the held value. The key is spelled out on the wire because the reader is another binary.
func TestFreezeKeepsTheHeldValuesObservationStamp(t *testing.T) {
	f := newFreezeFixture(t)
	stampKey := f.vwapKey() + ":observed_at"

	// A healthy two-venue bucket publishes; its stamp is its bucket end.
	f.feed(t, lkgQuoteAmount, "soroswap", "phoenix")
	f.tick(t, closedBucket)
	published := f.now.Truncate(closedBucket)
	assertStamp(t, f, stampKey, published, "after the publish")

	// A manipulated single-source print freezes the pair, and the hold
	// outlives several window-lengths of buckets.
	for i := 0; i < 3; i++ {
		f.feed(t, manipQuoteAmount, "soroswap")
		f.tick(t, closedBucket)
		if !f.state().Active() {
			t.Fatalf("bucket %d: manipulated print did not hold the freeze", i+1)
		}
		if got := f.served(t); got != lkgFormatted {
			t.Fatalf("bucket %d: served %q, want the held %q", i+1, got, lkgFormatted)
		}
		assertStamp(t, f, stampKey, published, "during the hold")
		if valTTL, atTTL := f.mr.TTL(f.vwapKey()), f.mr.TTL(stampKey); atTTL != valTTL || atTTL <= freezeTestWindow {
			t.Errorf("bucket %d: stamp TTL = %v, value TTL = %v — the stamp must be kept alive "+
				"with the held value, past its %v window", i+1, atTTL, valTTL, freezeTestWindow)
		}
	}
}

func assertStamp(t *testing.T, f *freezeFixture, key string, want time.Time, when string) {
	t.Helper()
	raw, err := f.mr.Get(key)
	if err != nil {
		t.Fatalf("%s: no observed_at stamp beside the served value: %v", when, err)
	}
	got, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		t.Fatalf("%s: stamp %q is not RFC 3339: %v", when, raw, err)
	}
	if !got.Equal(want) {
		t.Errorf("%s: stamp = %s, want %s (the held value's own bucket end)", when, got, want)
	}
}

// A marker write that failed leaves no marker. The next bucket must not read that absence as the operator override:
// the freeze holds, and the write is tried again.
func TestFreezeLifecycle_FailedMarkerWriteIsNotAnOverride(t *testing.T) {
	f := newFreezeFixture(t)
	f.marker.err = errors.New("redis: connection reset")
	f.feed(t, manipQuoteAmount, "soroswap")
	f.tick(t, closedBucket)
	if !f.state().Active() || f.marker.present {
		t.Fatalf("setup: want a fired freeze with no marker; active=%v present=%v", f.state().Active(), f.marker.present)
	}

	f.marker.err = nil
	f.tick(t, closedBucket)
	if !f.state().Active() {
		t.Fatal("the freeze was released as an operator override after its own marker write failed")
	}
	if got := f.served(t); got != lkgFormatted {
		t.Errorf("served %q, want the held LKG %q", got, lkgFormatted)
	}
	if !f.marker.present {
		t.Fatal("the marker write was not tried again")
	}

	// With the marker written, its removal is the operator override again.
	f.marker.present = false
	f.tick(t, closedBucket)
	if f.state().Active() {
		t.Error("an operator override after the marker landed did not release the freeze")
	}
}

type stubOverrideAt struct{ at time.Time }

func (s stubOverrideAt) OverrideRecordedAt(context.Context, canonical.Asset, canonical.Asset) (time.Time, bool, error) {
	return s.at, true, nil
}

// While a key's marker write keeps failing, an operator release must still land: a tombstone newer than the freeze
// releases it, and an older one (a previous freeze's override) does not.
func TestFreezeLifecycle_OperatorOverrideReachesAKeyWithNoMarker(t *testing.T) {
	f := newFreezeFixture(t)
	f.marker.err = errors.New("redis: connection reset")
	f.feed(t, manipQuoteAmount, "soroswap")
	f.tick(t, closedBucket)
	fired := f.state().FiredAt
	if fired.IsZero() || f.marker.present {
		t.Fatalf("setup: want a fired freeze with no marker; fired=%v present=%v", fired, f.marker.present)
	}

	f.orch.overrideAt = stubOverrideAt{at: fired.Add(-time.Hour)}
	f.tick(t, closedBucket)
	if !f.state().Active() {
		t.Fatal("a tombstone older than the freeze released it")
	}

	f.orch.overrideAt = stubOverrideAt{at: fired.Add(time.Second)}
	f.tick(t, closedBucket)
	if f.state().Active() {
		t.Error("an operator override written after the freeze fired did not release it")
	}
}

// stall runs ticks one minute apart for d while every fetch fails, so no tick evaluates the frozen window.
func (f *freezeFixture) stall(t *testing.T, d time.Duration) {
	t.Helper()
	f.store.returnErr = errors.New("timescale: statement timeout")
	for elapsed := time.Duration(0); elapsed < d; elapsed += time.Minute {
		f.mr.FastForward(time.Minute)
		f.now = f.now.Add(time.Minute)
		_ = f.orch.Tick(context.Background())
	}
	f.store.returnErr = nil
}

// heldThroughStall asserts the freeze survived: marker present, held value served, and a still-manipulated bucket refused.
func (f *freezeFixture) heldThroughStall(t *testing.T, w *freeze.Writer, when string) {
	t.Helper()
	if _, present, err := w.LoadState(context.Background(), f.pair.Base, f.pair.Quote); err != nil || !present {
		t.Fatalf("%s: marker present=%v err=%v, want it alive", when, present, err)
	}
	if got := f.served(t); got != lkgFormatted {
		t.Fatalf("%s: served %q, want the held value %q", when, got, lkgFormatted)
	}
	f.feed(t, manipQuoteAmount, "soroswap")
	f.advance(t, closedBucket)
	if !f.state().Active() {
		t.Fatalf("%s: the first bucket after the stall released the freeze with no release check", when)
	}
	if got := f.served(t); got != lkgFormatted {
		t.Errorf("%s: served %q after the stall, want the held value %q", when, got, lkgFormatted)
	}
}

func firedWiredFreeze(t *testing.T) (*freezeFixture, *freeze.Writer) {
	t.Helper()
	f := newWiredFreezeFixture(t)
	w, ok := f.orch.cfg.FreezeWriter.(*freeze.Writer)
	if !ok {
		t.Fatal("setup: the wired fixture must use freeze.Writer")
	}
	f.feed(t, manipQuoteAmount, "soroswap")
	f.advance(t, closedBucket)
	if !f.state().Active() {
		t.Fatal("setup: freeze did not fire")
	}
	return f, w
}

// stallLongerThanTheHold outlasts the initial hold and its marker grace several times over.
const stallLongerThanTheHold = freeze.DefaultUncorroboratedInitialHold + 3*cachekeys.FreezeTTL

// A frozen window no tick decides for longer than its hold plus the marker grace must stay frozen, in this process and
// in one started during or after the stall: the next bucket faces the release check instead of publishing.
func TestFreezeLifecycle_UndecidedFreezeOutlivesItsHold(t *testing.T) {
	t.Run("same process", func(t *testing.T) {
		f, w := firedWiredFreeze(t)
		lapsed := testutil.ToFloat64(obs.AnomalyFreezeReleasedTotal.WithLabelValues("lapsed"))
		f.stall(t, stallLongerThanTheHold)
		f.heldThroughStall(t, w, "same process")
		if got := testutil.ToFloat64(obs.AnomalyFreezeReleasedTotal.WithLabelValues("lapsed")) - lapsed; got != 0 {
			t.Errorf("lapsed releases = %v, want 0", got)
		}
	})
	t.Run("restart after the stall", func(t *testing.T) {
		f, w := firedWiredFreeze(t)
		f.stall(t, stallLongerThanTheHold)
		f.restart(w)
		f.heldThroughStall(t, w, "restart after the stall")
	})
	t.Run("restart during the stall", func(t *testing.T) {
		f, w := firedWiredFreeze(t)
		f.restart(w)
		f.stall(t, stallLongerThanTheHold)
		f.heldThroughStall(t, w, "restart during the stall")
	})
	t.Run("ticks cut by their deadline", func(t *testing.T) {
		f, w := firedWiredFreeze(t)
		f.orch.cfg.TickTimeout = time.Nanosecond
		for elapsed := time.Duration(0); elapsed < stallLongerThanTheHold; elapsed += time.Minute {
			f.mr.FastForward(time.Minute)
			f.now = f.now.Add(time.Minute)
			_ = f.orch.Tick(context.Background())
		}
		f.orch.cfg.TickTimeout = time.Minute
		f.heldThroughStall(t, w, "ticks cut by their deadline")
	})
}

// A window inside its hold is not stepped by the end-of-tick pass: an undecided tick must not cost it the release streak
// it has earned.
func TestFreezeLifecycle_UndecidedTickInsideTheHoldLeavesTheLadderAlone(t *testing.T) {
	f, _ := firedWiredFreeze(t)
	before := f.state()
	f.stall(t, 2*time.Minute)
	if got := f.state(); got != before {
		t.Errorf("state after two undecided ticks inside the hold = %+v, want it untouched %+v", got, before)
	}
}

// An operator's unfreeze issued during a stall still lands: once the hold has run out the end-of-tick pass reads the removed
// marker as the override, releases the window and does not write the marker back.
func TestFreezeLifecycle_OperatorUnfreezeLandsDuringAStall(t *testing.T) {
	f, w := firedWiredFreeze(t)
	ctx := context.Background()
	if err := w.RecordOverride(ctx, f.pair.Base, f.pair.Quote, "oncall", "verified by hand"); err != nil {
		t.Fatalf("RecordOverride: %v", err)
	}
	if err := w.Clear(ctx, f.pair.Base, f.pair.Quote); err != nil {
		t.Fatalf("Clear: %v", err)
	}
	f.stall(t, stallLongerThanTheHold)
	if _, present, err := w.LoadState(ctx, f.pair.Base, f.pair.Quote); err != nil || present {
		t.Fatalf("marker after the operator cleared it: present=%v err=%v, want it left absent", present, err)
	}
	if f.state().Active() {
		t.Error("the operator's unfreeze did not release the window during the stall")
	}
}
