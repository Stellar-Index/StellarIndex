package orchestrator

import (
	"testing"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/aggregate/freeze"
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
