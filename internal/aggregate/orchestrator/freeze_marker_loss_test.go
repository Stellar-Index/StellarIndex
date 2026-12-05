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

// A tick stall that outlives the marker (hold plus grace) does not end the freeze: the first evaluation after it holds,
// keeps serving the last good value, writes the marker again and slides the hold without a rung.
func TestMarkerLoss_StallPastTheMarkerHoldsTheFreeze(t *testing.T) {
	for _, late := range []time.Duration{6 * time.Minute, 20 * time.Minute, 3 * time.Hour} {
		t.Run(late.String(), func(t *testing.T) {
			f, _, held := newMarkerLossFixture(t)
			marker := cachekeys.Freeze(f.pair.Base, f.pair.Quote).String()
			lost := testutil.ToFloat64(obs.AnomalyFreezeMarkerLostTotal)
			released := testutil.ToFloat64(obs.AnomalyFreezeReleasedTotal.WithLabelValues("lapsed"))

			f.feed(t, manipQuoteAmount, "soroswap")
			f.mr.FastForward(f.state().HoldUntil.Sub(f.now) + late)
			if f.mr.Exists(marker) {
				t.Fatal("setup: the marker outlived the stall")
			}
			f.tick(t, f.state().HoldUntil.Sub(f.now)+late)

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

// Redis losing the marker mid-hold is not a release either, with or without an override left over from an older freeze.
func TestMarkerLoss_LostMarkerMidHoldHolds(t *testing.T) {
	for _, olderOverride := range []bool{false, true} {
		f := newWiredFreezeFixture(t)
		f.orch.cfg.FreezeMarkerLossHolds = true
		w, _ := f.orch.cfg.FreezeWriter.(*freeze.Writer)
		ctx := context.Background()
		if olderOverride {
			if err := w.RecordOverride(ctx, f.pair.Base, f.pair.Quote, "oncall", "an earlier freeze"); err != nil {
				t.Fatalf("RecordOverride: %v", err)
			}
		}
		held := f.served(t)
		f.feed(t, manipQuoteAmount, "soroswap")
		f.advance(t, closedBucket)
		if !f.state().Active() {
			t.Fatal("setup: freeze did not fire")
		}
		f.mr.Del(cachekeys.Freeze(f.pair.Base, f.pair.Quote).String())

		f.feed(t, manipQuoteAmount, "soroswap")
		f.advance(t, closedBucket)
		if !f.state().Active() {
			t.Fatalf("older override=%v: a lost marker released the freeze", olderOverride)
		}
		if got := f.served(t); got != held {
			t.Errorf("older override=%v: served %q, want the last good %q", olderOverride, got, held)
		}
		if !f.mr.Exists(cachekeys.Freeze(f.pair.Base, f.pair.Quote).String()) {
			t.Errorf("older override=%v: the marker was not written again", olderOverride)
		}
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

// An override that cannot be read is not an override: the freeze holds until it can be.
func TestMarkerLoss_UnreadableOverrideHolds(t *testing.T) {
	f, _, _ := newMarkerLossFixture(t)
	f.orch.overrideAt = failingOverrideAt{}
	f.mr.Del(cachekeys.Freeze(f.pair.Base, f.pair.Quote).String())
	f.feed(t, manipQuoteAmount, "soroswap")
	f.advance(t, closedBucket)
	if !f.state().Active() {
		t.Fatal("an unreadable override released the freeze")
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
