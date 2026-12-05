package orchestrator

import (
	"context"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/Stellar-Index/StellarIndex/internal/aggregate/freeze"
	"github.com/Stellar-Index/StellarIndex/internal/cachekeys"
	"github.com/Stellar-Index/StellarIndex/internal/canonical"
	"github.com/Stellar-Index/StellarIndex/internal/obs"
)

// newMarkerLossFixture is the wired fixture with marker_loss_holds on, frozen on a manipulated print.
func newMarkerLossFixture(t *testing.T) (*freezeFixture, *freeze.Writer, string) {
	t.Helper()
	f := newWiredFreezeFixture(t)
	f.orch.cfg.FreezeMarkerLossHolds = true
	f.orch.cfg.FreezeHeld = &freeze.HeldPairs{}
	w, ok := f.orch.cfg.FreezeWriter.(*freeze.Writer)
	if !ok {
		t.Fatal("setup: the wired fixture must use freeze.Writer")
	}
	held := f.served(t)
	f.feed(t, manipQuoteAmount, "soroswap")
	f.advance(t, closedBucket)
	if !f.state().Active() {
		t.Fatal("setup: freeze did not fire")
	}
	if got := f.served(t); got != held {
		t.Fatalf("setup: served %q while frozen, want the last good %q", got, held)
	}
	return f, w, held
}

// stallPastMarker lets the marker and the durable hold lapse with no tick, then returns the time to tick at.
func (f *freezeFixture) stallPastMarker(t *testing.T, late time.Duration) time.Duration {
	t.Helper()
	d := f.state().HoldUntil.Sub(f.now) + late
	f.feed(t, manipQuoteAmount, "soroswap")
	f.mr.FastForward(d)
	if f.mr.Exists(cachekeys.Freeze(f.pair.Base, f.pair.Quote).String()) {
		t.Fatal("setup: the marker outlived the stall")
	}
	return d
}

// rowSweep runs one recovery sweep over the fixture's pair and reports whether it closed the row.
func (f *freezeFixture) rowSweep(t *testing.T) bool {
	t.Helper()
	closer := &countingRecoverer{}
	r := freeze.NewRecovery(f.rdb, onePairLister{f.pair}, closer, freeze.RecoveryOptions{
		Interval: time.Hour, Ladder: f.ladders, Held: f.orch.cfg.FreezeHeld,
		Clock: func() time.Time { return f.now },
	})
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_ = r.Run(ctx)
	return closer.n > 0
}

type onePairLister struct{ pair canonical.Pair }

func (l onePairLister) ListOpen(context.Context) ([]freeze.OpenFreezePair, error) {
	return []freeze.OpenFreezePair{{Asset: l.pair.Base, Quote: l.pair.Quote}}, nil
}

type countingRecoverer struct{ n int }

func (c *countingRecoverer) MarkRecovered(context.Context, canonical.Asset, canonical.Asset, string) error {
	c.n++
	return nil
}

// A tick stall that outlives the marker (hold plus grace) does not end the freeze: the first evaluation after it holds,
// keeps serving the last good value, writes the marker again and slides the hold without a rung.
func TestMarkerLoss_StallPastTheMarkerHoldsTheFreeze(t *testing.T) {
	for _, late := range []time.Duration{6 * time.Minute, 20 * time.Minute, 3 * time.Hour} {
		t.Run(late.String(), func(t *testing.T) {
			f, _, held := newMarkerLossFixture(t)
			marker := cachekeys.Freeze(f.pair.Base, f.pair.Quote).String()
			lost := testutil.ToFloat64(obs.AnomalyFreezeMarkerLostTotal)
			released := testutil.ToFloat64(obs.AnomalyFreezeReleasedTotal.WithLabelValues("lapsed"))

			d := f.stallPastMarker(t, late)
			f.now = f.now.Add(d)
			if f.rowSweep(t) {
				t.Error("the recovery sweep closed the row of a freeze the stalled owner still holds")
			}
			f.now = f.now.Add(-d)
			f.tick(t, d)

			st := f.state()
			if !st.Active() || st.Escalated || st.ExtensionsUsed != 0 || st.LapsedSlides != 1 {
				t.Fatalf("after a stall %s past the expiry: %+v, want frozen with one lapsed slide", late, st)
			}
			// The held value's own TTL ran out with the marker's, so nothing may be cached; what must not be there is the
			// bucket the freeze refused.
			if got, err := f.mr.Get(f.vwapKey()); err == nil && got != held {
				t.Errorf("cached %q after the stall, want the last good %q or nothing: the withheld price was published", got, held)
			}
			if !f.mr.Exists(marker) {
				t.Error("the marker was not written again")
			}
			if got := testutil.ToFloat64(obs.AnomalyFreezeMarkerLostTotal) - lost; got != 1 {
				t.Errorf("marker_lost counter moved by %v, want 1", got)
			}
			if got := testutil.ToFloat64(obs.AnomalyFreezeReleasedTotal.WithLabelValues("lapsed")) - released; got != 0 {
				t.Errorf("released{lapsed} moved by %v, want 0", got)
			}
		})
	}
}

// An override left over from an older freeze is not this freeze's release: after the marker lapses the freeze holds.
func TestMarkerLoss_OverrideOlderThanTheFreezeHolds(t *testing.T) {
	f := newWiredFreezeFixture(t)
	f.orch.cfg.FreezeMarkerLossHolds = true
	w, _ := f.orch.cfg.FreezeWriter.(*freeze.Writer)
	if err := w.RecordOverride(context.Background(), f.pair.Base, f.pair.Quote, "oncall", "an earlier freeze"); err != nil {
		t.Fatalf("RecordOverride: %v", err)
	}
	f.feed(t, manipQuoteAmount, "soroswap")
	f.advance(t, closedBucket)
	if !f.state().Active() {
		t.Fatal("setup: freeze did not fire")
	}
	f.tick(t, f.stallPastMarker(t, 6*time.Minute))
	if !f.state().Active() {
		t.Fatal("an override older than the freeze released it")
	}
	if !f.mr.Exists(cachekeys.Freeze(f.pair.Base, f.pair.Quote).String()) {
		t.Error("the marker was not written again")
	}
}

// An operator override recorded after the freeze fired still releases it, counted as an operator release.
func TestMarkerLoss_OverrideSinceTheFreezeReleases(t *testing.T) {
	f, w, _ := newMarkerLossFixture(t)
	ctx := context.Background()
	before := testutil.ToFloat64(obs.AnomalyFreezeReleasedTotal.WithLabelValues("operator"))
	f.now = f.now.Add(time.Second)
	if err := w.RecordOverride(ctx, f.pair.Base, f.pair.Quote, "oncall", "verified by hand"); err != nil {
		t.Fatalf("RecordOverride: %v", err)
	}
	if err := w.Clear(ctx, f.pair.Base, f.pair.Quote); err != nil {
		t.Fatalf("Clear: %v", err)
	}

	f.feed(t, manipQuoteAmount, "soroswap")
	f.advance(t, closedBucket)
	if f.state().Active() {
		t.Fatalf("an override recorded after the freeze did not release it: %+v", f.state())
	}
	if got := testutil.ToFloat64(obs.AnomalyFreezeReleasedTotal.WithLabelValues("operator")) - before; got != 1 {
		t.Errorf("released{operator} moved by %v, want 1", got)
	}
}

// An override that cannot be read neither releases the freeze nor is buried by a fresh marker: the bucket is withheld,
// and the override releases the freeze once it can be read.
func TestMarkerLoss_UnreadableOverrideHoldsWithoutRemarking(t *testing.T) {
	f, w, held := newMarkerLossFixture(t)
	marker := cachekeys.Freeze(f.pair.Base, f.pair.Quote).String()
	f.now = f.now.Add(time.Second)
	if err := w.RecordOverride(context.Background(), f.pair.Base, f.pair.Quote, "oncall", "verified by hand"); err != nil {
		t.Fatalf("RecordOverride: %v", err)
	}
	readable := f.orch.overrideAt
	f.orch.overrideAt = failingOverrideAt{}
	f.tick(t, f.stallPastMarker(t, 6*time.Minute))
	if !f.state().Active() {
		t.Fatal("an unreadable override released the freeze")
	}
	if f.mr.Exists(marker) {
		t.Fatal("the marker was written again over an override that could not be read")
	}
	if got, err := f.mr.Get(f.vwapKey()); err == nil && got != held {
		t.Errorf("cached %q while the override was unreadable, want the last good %q or nothing", got, held)
	}

	f.orch.overrideAt = readable
	f.feed(t, manipQuoteAmount, "soroswap")
	f.advance(t, closedBucket)
	if f.state().Active() {
		t.Fatalf("the override did not release the freeze once it could be read: %+v", f.state())
	}
}

// The held set follows the in-memory freeze: in it while frozen, out of it once released.
func TestMarkerLoss_HeldSetFollowsTheFreeze(t *testing.T) {
	f, w, _ := newMarkerLossFixture(t)
	held := f.orch.cfg.FreezeHeld
	if !held.Holds(f.pair.Base, f.pair.Quote) {
		t.Fatal("a frozen pair is not in the held set")
	}
	ctx := context.Background()
	f.now = f.now.Add(time.Second)
	if err := w.RecordOverride(ctx, f.pair.Base, f.pair.Quote, "oncall", "verified by hand"); err != nil {
		t.Fatalf("RecordOverride: %v", err)
	}
	if err := w.Clear(ctx, f.pair.Base, f.pair.Quote); err != nil {
		t.Fatalf("Clear: %v", err)
	}
	f.feed(t, manipQuoteAmount, "soroswap")
	f.advance(t, closedBucket)
	if held.Holds(f.pair.Base, f.pair.Quote) {
		t.Error("a released pair stayed in the held set")
	}
}

type failingOverrideAt struct{}

func (failingOverrideAt) OverrideRecordedAt(context.Context, canonical.Asset, canonical.Asset) (time.Time, bool, error) {
	return time.Time{}, false, context.DeadlineExceeded
}

// A writer that cannot date an override cannot tell a release from a loss, so the switch stays off for it.
func TestMarkerLoss_SwitchNeedsADatedOverride(t *testing.T) {
	f := newFreezeFixture(t)
	o := New(nil, f.orch.cache, Config{
		Pairs: []canonical.Pair{f.pair}, Windows: []time.Duration{freezeTestWindow},
		FreezeWriter: f.marker, FreezeMarkerLossHolds: true,
	})
	if o.cfg.FreezeMarkerLossHolds {
		t.Error("marker_loss_holds stayed on with a writer that cannot date an override")
	}
}
