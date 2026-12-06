package orchestrator

import (
	"context"
	"testing"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/aggregate/baseline"
	"github.com/Stellar-Index/StellarIndex/internal/aggregate/freeze"
	"github.com/Stellar-Index/StellarIndex/internal/cachekeys"
	"github.com/Stellar-Index/StellarIndex/internal/canonical"
)

// restartHolding replaces the fixture's orchestrator and writer with fresh ones over the same Redis and durable
// ladders, as a process restart does, with marker_loss_holds on and the given rehydration horizon.
func (f *freezeFixture) restartHolding(t *testing.T, horizon time.Duration) *freeze.Writer {
	t.Helper()
	w, err := freeze.NewWriter(f.rdb, 0,
		freeze.WithLadderStore(f.ladders, 0),
		freeze.WithUnreleasedHorizon(horizon),
		freeze.WithClock(func() time.Time { return f.now }))
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}
	f.orch = New(f.store, f.rdb, Config{
		Pairs:                 []canonical.Pair{f.pair},
		Windows:               []time.Duration{freezeTestWindow},
		Interval:              time.Hour,
		FreezeWriter:          w,
		FreezeMarkerLossHolds: true,
		FreezeHeld:            &freeze.HeldPairs{},
		Baselines: stubBaselineSource{multi: baseline.MultiBaseline{
			Day30: &baseline.Baseline{Median: 0, MAD: 0.001, N: maxDay30Returns},
		}},
	})
	f.orch.clock = func() time.Time { return f.now }
	return w
}

// A restart after the marker has expired brings the freeze back from its durable ladder, which no release retired:
// the bucket the freeze refused stays unpublished and the marker is written again.
func TestRestartHolds_UnreleasedFreezeSurvivesARestartPastTheMarker(t *testing.T) {
	for _, late := range []time.Duration{6 * time.Minute, 3 * time.Hour} {
		f, _, held := newMarkerLossFixture(t)
		d := f.stallPastMarker(t, late)
		f.restartHolding(t, freeze.DefaultUnreleasedHorizon)
		f.tick(t, d)

		st := f.state()
		if !st.Active() || st.Escalated || st.ExtensionsUsed != 0 {
			t.Fatalf("restart %s past the expiry: %+v, want the freeze rehydrated with no rung spent", late, st)
		}
		if got, err := f.mr.Get(f.vwapKey()); err == nil && got != held {
			t.Errorf("restart %s past the expiry: cached %q, want the last good %q or nothing", late, got, held)
		}
		if !f.mr.Exists(cachekeys.Freeze(f.pair.Base, f.pair.Quote).String()) {
			t.Errorf("restart %s past the expiry: the marker was not written again", late)
		}
		if !f.orch.cfg.FreezeHeld.Holds(f.pair.Base, f.pair.Quote) {
			t.Errorf("restart %s past the expiry: the rehydrated pair is not in the held set", late)
		}
	}
}

// Without the horizon, or past it, the restart reads the lapsed ladder as over.
func TestRestartHolds_HorizonBoundsTheRehydration(t *testing.T) {
	for name, tc := range map[string]struct{ horizon, late time.Duration }{
		"no horizon":       {0, 6 * time.Minute},
		"past the horizon": {time.Hour, 3 * time.Hour},
	} {
		f, _, _ := newMarkerLossFixture(t)
		d := f.stallPastMarker(t, tc.late)
		f.restartHolding(t, tc.horizon)
		f.tick(t, d)
		if f.state().Active() {
			t.Errorf("%s: a lapsed ladder was rehydrated: %+v", name, f.state())
		}
	}
}

// An override recorded while the aggregator was down wins over a ladder its release never retired.
func TestRestartHolds_OverrideSinceTheFreezeIsNotRehydrated(t *testing.T) {
	f, w, _ := newMarkerLossFixture(t)
	f.now = f.now.Add(time.Second)
	if err := w.RecordOverride(context.Background(), f.pair.Base, f.pair.Quote, "oncall", "verified by hand"); err != nil {
		t.Fatalf("RecordOverride: %v", err)
	}
	d := f.stallPastMarker(t, 6*time.Minute)
	f.restartHolding(t, freeze.DefaultUnreleasedHorizon)
	f.tick(t, d)
	if f.state().Active() {
		t.Fatalf("a freeze overridden since it fired was rehydrated: %+v", f.state())
	}
	if f.mr.Exists(cachekeys.Freeze(f.pair.Base, f.pair.Quote).String()) {
		t.Error("the marker was written again over the override")
	}
}

// While the override record cannot be read the restarted key decides nothing: the bucket is withheld, no marker is
// written, and the override is honoured once it can be read.
func TestRestartHolds_UnreadableOverrideWithholdsUntilRead(t *testing.T) {
	f, w, held := newMarkerLossFixture(t)
	f.now = f.now.Add(time.Second)
	if err := w.RecordOverride(context.Background(), f.pair.Base, f.pair.Quote, "oncall", "verified by hand"); err != nil {
		t.Fatalf("RecordOverride: %v", err)
	}
	d := f.stallPastMarker(t, 6*time.Minute)
	f.restartHolding(t, freeze.DefaultUnreleasedHorizon)
	readable := f.orch.overrideAt
	f.orch.overrideAt = failingOverrideAt{}
	f.tick(t, d)
	if _, cached := f.orch.freezeStates[f.stateKey()]; cached {
		t.Fatal("a state was cached while the override record could not be read")
	}
	if f.mr.Exists(cachekeys.Freeze(f.pair.Base, f.pair.Quote).String()) {
		t.Fatal("the marker was written while the override record could not be read")
	}
	if got, err := f.mr.Get(f.vwapKey()); err == nil && got != held {
		t.Errorf("cached %q while the override was unreadable, want the last good %q or nothing", got, held)
	}

	f.orch.overrideAt = readable
	f.feed(t, manipQuoteAmount, "soroswap")
	f.advance(t, closedBucket)
	if f.state().Active() {
		t.Fatalf("the override was not honoured once it could be read: %+v", f.state())
	}
}

// A frozen key reads its marker alone: a durable ladder still inside the horizon does not stand in for a marker that
// expired, so an override recorded since the freeze still releases it.
func TestRestartHolds_WarmKeySeesAnOverridePastAnUnretiredLadder(t *testing.T) {
	f, _, _ := newMarkerLossFixture(t)
	w := f.restartHolding(t, freeze.DefaultUnreleasedHorizon)
	f.feed(t, manipQuoteAmount, "soroswap")
	f.advance(t, closedBucket)
	if !f.state().Active() {
		t.Fatal("setup: the restarted key did not rehydrate the live freeze")
	}
	f.now = f.now.Add(time.Second)
	if err := w.RecordOverride(context.Background(), f.pair.Base, f.pair.Quote, "oncall", "verified by hand"); err != nil {
		t.Fatalf("RecordOverride: %v", err)
	}
	f.tick(t, f.stallPastMarker(t, 6*time.Minute))
	if f.state().Active() {
		t.Fatalf("the unretired ladder hid the override from a frozen key: %+v", f.state())
	}
}

// An automatic release is recorded where a restart can read it.
func TestRestartHolds_AutomaticReleaseIsRecorded(t *testing.T) {
	f := newWiredFreezeFixture(t)
	f.orch.cfg.FreezeMarkerLossHolds = true
	w, _ := f.orch.cfg.FreezeWriter.(*freeze.Writer)
	f.orch.releaseRecorder = w
	seedDivergence(t, f, agreeingLens(f.pair, 0.1242, 0.1242))
	f.feed(t, manipQuoteAmount, "soroswap")
	f.advance(t, closedBucket)
	fired := f.state().FiredAt
	if fired.IsZero() {
		t.Fatal("setup: freeze did not fire")
	}
	f.feed(t, lkgQuoteAmount, "soroswap")
	f.advance(t, closedBucket)
	f.advance(t, freeze.DefaultInitialHold+time.Minute)
	f.advance(t, closedBucket)
	if f.state().Active() {
		t.Fatalf("setup: the freeze did not release: %+v", f.state())
	}
	at, recorded, err := w.ReleaseRecordedAt(context.Background(), f.pair.Base, f.pair.Quote, freezeTestWindow)
	if err != nil || !recorded || !at.After(fired) {
		t.Fatalf("ReleaseRecordedAt = (%v, %v, %v), want a record newer than the fire at %v", at, recorded, err, fired)
	}
}

// A release whose durable retire never landed is not rehydrated by a restart: the release record wins over the
// still-active ladder, and the restarted process finishes the retire.
func TestRestartHolds_ReleasedFreezeIsNotRehydratedFromAnUnretiredLadder(t *testing.T) {
	f, w, _ := newMarkerLossFixture(t)
	f.now = f.now.Add(time.Second)
	if err := w.RecordRelease(context.Background(), f.pair.Base, f.pair.Quote, freezeTestWindow); err != nil {
		t.Fatalf("RecordRelease: %v", err)
	}
	d := f.stallPastMarker(t, 6*time.Minute)
	f.restartHolding(t, freeze.DefaultUnreleasedHorizon)
	f.tick(t, d)
	if f.state().Active() {
		t.Fatalf("a released freeze was rehydrated from its unretired ladder: %+v", f.state())
	}
	if f.ladders.summary().Active() {
		t.Error("the restarted process left the released ladder unretired")
	}
}

// A release record older than the freeze belongs to an earlier one and does not stop the rehydration; one that cannot
// be read withholds the bucket and caches nothing.
func TestRestartHolds_ReleaseRecordMustBeNewerAndReadable(t *testing.T) {
	f := newWiredFreezeFixture(t)
	f.orch.cfg.FreezeMarkerLossHolds = true
	w, _ := f.orch.cfg.FreezeWriter.(*freeze.Writer)
	if err := w.RecordRelease(context.Background(), f.pair.Base, f.pair.Quote, freezeTestWindow); err != nil {
		t.Fatalf("RecordRelease: %v", err)
	}
	f.feed(t, manipQuoteAmount, "soroswap")
	f.advance(t, closedBucket)
	if !f.state().Active() {
		t.Fatal("setup: freeze did not fire")
	}
	d := f.stallPastMarker(t, 6*time.Minute)
	f.restartHolding(t, freeze.DefaultUnreleasedHorizon)
	readable := f.orch.releaseRecorder
	f.orch.releaseRecorder = failingReleaseRecorder{}
	f.tick(t, d)
	if _, cached := f.orch.freezeStates[f.stateKey()]; cached {
		t.Fatal("a state was cached while the release record could not be read")
	}

	f.orch.releaseRecorder = readable
	f.feed(t, manipQuoteAmount, "soroswap")
	f.advance(t, closedBucket)
	if !f.state().Active() {
		t.Fatal("a release record older than the freeze stopped its rehydration")
	}
}

type failingReleaseRecorder struct{}

func (failingReleaseRecorder) RecordRelease(context.Context, canonical.Asset, canonical.Asset, time.Duration) error {
	return context.DeadlineExceeded
}

func (failingReleaseRecorder) ReleaseRecordedAt(context.Context, canonical.Asset, canonical.Asset, time.Duration) (time.Time, bool, error) {
	return time.Time{}, false, context.DeadlineExceeded
}

// A configured window with no trades after the restart still runs its lifecycle: an empty bucket rehydrates the
// unreleased freeze, so only a window or pair the orchestrator does not run can leave a ladder unevaluated.
func TestRestartHolds_EmptyBucketStillRehydrates(t *testing.T) {
	f, _, _ := newMarkerLossFixture(t)
	d := f.stallPastMarker(t, 6*time.Minute)
	f.restartHolding(t, freeze.DefaultUnreleasedHorizon)
	f.feed(t, manipQuoteAmount)
	f.tick(t, d)
	if !f.state().Active() {
		t.Fatalf("an empty bucket left the restarted window's freeze unevaluated: %+v", f.state())
	}
}

func TestEvaluatesFreeze(t *testing.T) {
	f := newFreezeFixture(t)
	if !f.orch.EvaluatesFreeze(f.pair.Base, f.pair.Quote, freezeTestWindow) {
		t.Error("the configured pair and window read as unevaluated")
	}
	if f.orch.EvaluatesFreeze(f.pair.Base, f.pair.Quote, 7*time.Hour) {
		t.Error("a window that is not configured reads as evaluated")
	}
	if f.orch.EvaluatesFreeze(f.pair.Quote, f.pair.Base, freezeTestWindow) {
		t.Error("a pair that is not configured reads as evaluated")
	}
}
