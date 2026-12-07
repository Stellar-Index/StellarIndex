package orchestrator

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/aggregate/freeze"
	"github.com/Stellar-Index/StellarIndex/internal/canonical"
)

// An automatic release whose durable retire fails is finished on a later tick: the durable ladder a restart would
// rehydrate the released freeze from does not outlive the store's recovery, and the pending entry is then dropped.
func TestFreezeLifecycle_ReleaseIsFinishedOnceTheStoreAnswers(t *testing.T) {
	const driftedQuoteAmount = 131_700_000_000

	f := newWiredFreezeFixture(t)
	seedDivergence(t, f, agreeingLens(f.pair, 0.1242, 0.1317))
	f.feed(t, manipQuoteAmount, "soroswap")
	f.advance(t, closedBucket)
	if !f.state().Active() {
		t.Fatal("setup: freeze did not fire")
	}
	f.feed(t, driftedQuoteAmount, "soroswap")
	f.advance(t, closedBucket)
	f.feed(t, driftedQuoteAmount, "soroswap")
	f.advance(t, freeze.DefaultInitialHold+time.Minute)
	if len(f.ladders.windows) == 0 {
		t.Fatal("setup: no durable ladder was recorded for the freeze")
	}

	f.ladders.failSaves = true
	f.feed(t, driftedQuoteAmount, "soroswap")
	f.advance(t, closedBucket)
	if f.state().Active() {
		t.Fatalf("setup: the freeze did not release: %+v", f.state())
	}
	if len(f.ladders.windows) == 0 {
		t.Fatal("setup: the durable retire landed although the store was failing")
	}
	if got := len(f.orch.pendingReleases); got != 1 {
		t.Fatalf("pending releases after a failed durable retire = %d, want 1", got)
	}

	// Still failing: the release stays pending and is not dropped.
	f.feed(t, driftedQuoteAmount, "soroswap")
	f.advance(t, closedBucket)
	if got := len(f.orch.pendingReleases); got != 1 {
		t.Fatalf("pending releases while the store still fails = %d, want 1", got)
	}

	f.ladders.failSaves = false
	f.feed(t, driftedQuoteAmount, "soroswap")
	f.advance(t, closedBucket)
	if len(f.ladders.windows) != 0 {
		t.Errorf("durable ladder still live after the store recovered: %+v; a restart would re-hold the released pair", f.ladders.windows)
	}
	if got := len(f.orch.pendingReleases); got != 0 {
		t.Errorf("pending releases after the durable retire landed = %d, want 0", got)
	}
	if f.state().Active() {
		t.Errorf("finishing the release froze the window again: %+v", f.state())
	}
}

// A window that freezes again owns its marker and ladder: the older release is dropped, not finished over them.
func TestFreezeLifecycle_RefreezeDropsThePendingRelease(t *testing.T) {
	const driftedQuoteAmount = 131_700_000_000

	f := newWiredFreezeFixture(t)
	seedDivergence(t, f, agreeingLens(f.pair, 0.1242, 0.1317))
	f.feed(t, manipQuoteAmount, "soroswap")
	f.advance(t, closedBucket)
	f.feed(t, driftedQuoteAmount, "soroswap")
	f.advance(t, closedBucket)
	f.feed(t, driftedQuoteAmount, "soroswap")
	f.advance(t, freeze.DefaultInitialHold+time.Minute)
	f.ladders.failSaves = true
	f.feed(t, driftedQuoteAmount, "soroswap")
	f.advance(t, closedBucket)
	if f.state().Active() || len(f.orch.pendingReleases) != 1 {
		t.Fatalf("setup: want a released window with one pending release, got active=%v pending=%d",
			f.state().Active(), len(f.orch.pendingReleases))
	}

	f.ladders.failSaves = false
	f.feed(t, manipQuoteAmount*3, "soroswap")
	f.advance(t, closedBucket)
	if !f.state().Active() {
		t.Fatal("setup: the second manipulation did not fire")
	}
	if got := len(f.orch.pendingReleases); got != 0 {
		t.Errorf("pending releases after the window froze again = %d, want 0", got)
	}
	if len(f.ladders.windows) == 0 {
		t.Error("the new freeze's durable ladder was retired by the older release")
	}
	if frozen, _, _ := f.orch.cfg.FreezeWriter.LoadState(t.Context(), f.pair.Base, f.pair.Quote); !frozen.Active() {
		t.Error("the new freeze's marker was cleared by the older release")
	}
}

// scriptedFinisher fails FinishRelease for the listed windows and records what it was asked.
type scriptedFinisher struct {
	failFor    map[time.Duration]bool
	calls      []time.Duration
	pairHeld   []bool
	releasedAt []time.Time
}

func (s *scriptedFinisher) FinishRelease(_ context.Context, _, _ canonical.Asset, window time.Duration, pairHeld bool, releasedAt time.Time) error {
	s.releasedAt = append(s.releasedAt, releasedAt)
	s.calls = append(s.calls, window)
	s.pairHeld = append(s.pairHeld, pairHeld)
	if s.failFor[window] {
		return errors.New("postgres: connection reset")
	}
	return nil
}

// One release that cannot be finished does not hold back the others in the same pass.
func TestFinishPendingReleases_OneFailureDoesNotBlockTheRest(t *testing.T) {
	f := newWiredFreezeFixture(t)
	fin := &scriptedFinisher{failFor: map[time.Duration]bool{time.Minute: true}}
	f.orch.releaseFinisher = fin
	// Sorted by key, the failing 1m entry comes before the 5m and 1h ones.
	for _, w := range []time.Duration{time.Minute, 5 * time.Minute, time.Hour} {
		f.orch.pendingReleases[f.pair.String()+":"+w.String()] = pendingRelease{pair: f.pair, window: w}
	}
	f.orch.finishPendingReleases(context.Background())
	if len(fin.calls) != 3 {
		t.Fatalf("FinishRelease calls = %v, want all three windows tried", fin.calls)
	}
	if len(f.orch.pendingReleases) != 1 {
		t.Fatalf("pending after the pass = %d, want only the failing entry", len(f.orch.pendingReleases))
	}
	if _, still := f.orch.pendingReleases[f.pair.String()+":"+time.Minute.String()]; !still {
		t.Error("the failing entry was dropped; it must be retried next tick")
	}
}

// A release whose durable half fails keeps its own time: the retry ticks later closes the row as of the release.
func TestFinishPendingReleases_RetryCarriesTheReleaseTime(t *testing.T) {
	f := newWiredFreezeFixture(t)
	ctx := context.Background()
	held := freeze.State{FiredAt: f.now.Add(-time.Hour), HoldUntil: f.now.Add(-time.Minute)}
	f.orch.freezeStates[f.stateKey()] = held
	releasedAt := f.now
	f.orch.releaseFreeze(ctx, f.pair, freezeTestWindow, f.stateKey(), held, freeze.TransitionReleased)

	fin := &scriptedFinisher{failFor: map[time.Duration]bool{freezeTestWindow: true}}
	f.orch.releaseFinisher = fin
	f.advance(t, 3*time.Minute) // the tick's own pending pass fails
	fin.failFor = nil
	f.advance(t, 3*time.Minute) // and the next one lands
	if !f.now.After(releasedAt) {
		t.Fatal("setup: the fixture clock did not move past the release")
	}

	if len(fin.releasedAt) != 2 || !fin.releasedAt[0].Equal(releasedAt) || !fin.releasedAt[1].Equal(releasedAt) {
		t.Errorf("release times passed = %v, want %s on both tries", fin.releasedAt, releasedAt)
	}
	if len(f.orch.pendingReleases) != 0 {
		t.Errorf("pending after the successful retry = %d, want 0", len(f.orch.pendingReleases))
	}
}

// Two windows of one pair pending together: whichever retry closes the pair's row carries the later release time.
func TestFinishPendingReleases_PairClosesAtItsLastRelease(t *testing.T) {
	f := newWiredFreezeFixture(t)
	ctx := context.Background()
	long := time.Hour
	f.orch.cfg.Windows = []time.Duration{freezeTestWindow, long}
	longKey := f.pair.String() + ":" + long.String()
	held := freeze.State{FiredAt: f.now.Add(-2 * time.Hour), HoldUntil: f.now.Add(-time.Minute)}
	f.orch.freezeStates[longKey], f.orch.freezeStates[f.stateKey()] = held, held
	fin := &scriptedFinisher{failFor: map[time.Duration]bool{long: true, freezeTestWindow: true}}
	f.orch.releaseFinisher = fin

	f.orch.releaseFreeze(ctx, f.pair, long, longKey, held, freeze.TransitionReleased)
	f.now = f.now.Add(10 * time.Minute)
	last := f.now
	f.orch.releaseFreeze(ctx, f.pair, freezeTestWindow, f.stateKey(), held, freeze.TransitionReleased)
	f.now = f.now.Add(10 * time.Minute)
	f.orch.finishPendingReleases(ctx)

	if len(fin.releasedAt) != 2 {
		t.Fatalf("FinishRelease calls = %d, want both windows", len(fin.releasedAt))
	}
	for i, at := range fin.releasedAt {
		if !at.Equal(last) {
			t.Errorf("window %s closes at %s, want the pair's last release %s", fin.calls[i], at, last)
		}
	}
}

// A sibling window that ends by lapse or override, not by its own release, still moves the pair's pending release
// forward; another pair's release does not.
func TestFinishPendingReleases_SiblingLapseMovesOnlyItsPair(t *testing.T) {
	f := newWiredFreezeFixture(t)
	ctx := context.Background()
	long := time.Hour
	f.orch.cfg.Windows = []time.Duration{freezeTestWindow, long}
	longKey := f.pair.String() + ":" + long.String()
	other := xlmUsdtPair(t)
	otherKey := other.String() + ":" + freezeTestWindow.String()
	held := freeze.State{FiredAt: f.now.Add(-2 * time.Hour), HoldUntil: f.now.Add(-time.Minute)}
	f.orch.freezeStates[longKey], f.orch.freezeStates[f.stateKey()], f.orch.freezeStates[otherKey] = held, held, held
	fin := &scriptedFinisher{failFor: map[time.Duration]bool{freezeTestWindow: true}}
	f.orch.releaseFinisher = fin

	first := f.now
	f.orch.releaseFreeze(ctx, f.pair, freezeTestWindow, f.stateKey(), held, freeze.TransitionReleased)
	f.orch.releaseFreeze(ctx, other, freezeTestWindow, otherKey, held, freeze.TransitionReleased)
	f.now = f.now.Add(10 * time.Minute)
	lapsed := f.now
	f.orch.releaseFreeze(ctx, f.pair, long, longKey, held, freeze.TransitionOverridden)

	if got := f.orch.pendingReleases[f.stateKey()].releasedAt; !got.Equal(lapsed) {
		t.Errorf("the pair's pending release is at %s, want the sibling's end %s", got, lapsed)
	}
	if got := f.orch.pendingReleases[otherKey].releasedAt; !got.Equal(first) {
		t.Errorf("another pair's pending release moved to %s, want its own %s", got, first)
	}
}

// A sibling window still frozen in this process is passed to the finisher, which must then leave the pair's row alone.
func TestFinishPendingReleases_PassesAFrozenSibling(t *testing.T) {
	f := newWiredFreezeFixture(t)
	f.orch.cfg.Windows = []time.Duration{freezeTestWindow, 24 * time.Hour}
	fin := &scriptedFinisher{}
	f.orch.releaseFinisher = fin
	f.orch.freezeStates[f.pair.String()+":"+(24*time.Hour).String()] = freeze.State{FiredAt: f.now, HoldUntil: f.now.Add(time.Hour)}
	f.orch.pendingReleases[f.stateKey()] = pendingRelease{pair: f.pair, window: freezeTestWindow}
	f.orch.finishPendingReleases(context.Background())
	if len(fin.pairHeld) != 1 || !fin.pairHeld[0] {
		t.Errorf("pairHeld passed = %v, want [true]", fin.pairHeld)
	}
}

// A marker still live when a release is pending may be a freeze the pair inherited from a frozen leg, so the pending
// pass leaves it and the open row alone, and does not keep retrying against it.
func TestFinishPendingReleases_LeavesALiveMarker(t *testing.T) {
	f := newWiredFreezeFixture(t)
	w, ok := f.orch.cfg.FreezeWriter.(*freeze.Writer)
	if !ok {
		t.Fatal("setup: the wired fixture must use freeze.Writer")
	}
	ctx := context.Background()
	if err := w.Mark(ctx, f.pair.Base, f.pair.Quote, "0.1242", coldSiblingDecision()); err != nil {
		t.Fatalf("Mark: %v", err)
	}
	f.orch.pendingReleases[f.stateKey()] = pendingRelease{pair: f.pair, window: freezeTestWindow}

	f.orch.finishPendingReleases(ctx)

	if _, present, _ := w.LoadState(ctx, f.pair.Base, f.pair.Quote); !present {
		t.Error("the pending release cleared a live marker")
	}
	if f.ladders.retired {
		t.Error("the pending release retired the pair's durable ladder under a live marker")
	}
	if n := len(f.orch.pendingReleases); n != 0 {
		t.Errorf("pending = %d, want 0: a live marker ends this release's claim on the row", n)
	}
}
