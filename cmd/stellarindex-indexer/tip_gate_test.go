package main

import (
	"testing"
	"time"
)

// The projector scans to the lower of the cursor and the lake, so a wake before both cover a ledger finds nothing and
// logs a held watermark. One wake per ledger, whichever bound lands last.
func TestTipGate_WakesOncePerLedgerWhenBothBoundsCoverIt(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		name  string
		steps func(g *tipGate)
		want  int
	}{
		{"cursor then lake", func(g *tipGate) { g.cursorAt(101); g.lakeAt(101) }, 1},
		{"lake then cursor", func(g *tipGate) { g.lakeAt(101); g.cursorAt(101) }, 1},
		{"cursor alone", func(g *tipGate) { g.cursorAt(101); g.cursorAt(102) }, 0},
		{"lake alone", func(g *tipGate) { g.lakeAt(101) }, 0},
		{"repeat reports", func(g *tipGate) { g.cursorAt(101); g.lakeAt(101); g.lakeAt(101); g.cursorAt(101) }, 1},
		{"two ledgers", func(g *tipGate) { g.cursorAt(101); g.lakeAt(101); g.lakeAt(102); g.cursorAt(102) }, 2},
		{"lake batch", func(g *tipGate) { g.cursorAt(101); g.cursorAt(102); g.lakeAt(102) }, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wakes := 0
			g := &tipGate{wake: func() { wakes++ }}
			g.observe(now.Add(-3*time.Second), now)
			tc.steps(g)
			if wakes != tc.want {
				t.Fatalf("wakes = %d, want %d", wakes, tc.want)
			}
		})
	}
}

// A replay must not wake the projector at all, and the first live ledger after it wakes once, not once per replayed one.
func TestTipGate_NoWakeWhileReplaying(t *testing.T) {
	now := time.Now()
	wakes := 0
	g := &tipGate{wake: func() { wakes++ }}
	g.observe(now.Add(-time.Hour), now)
	for l := uint32(101); l <= 150; l++ {
		g.cursorAt(l)
		g.lakeAt(l)
	}
	if wakes != 0 {
		t.Fatalf("wakes = %d during a replay, want 0", wakes)
	}
	g.observe(now.Add(-tipGateLiveWithin), now)
	g.cursorAt(151)
	g.lakeAt(151)
	if wakes != 1 {
		t.Fatalf("wakes = %d at the first live ledger, want 1", wakes)
	}
}

// With no lake in the projector's scan bound the cursor alone wakes it, once per ledger.
func TestTipGate_LakelessWakesOnTheCursor(t *testing.T) {
	now := time.Now()
	wakes := 0
	g := &tipGate{lakeless: true, wake: func() { wakes++ }}
	g.observe(now, now)
	g.cursorAt(101)
	g.cursorAt(101)
	g.cursorAt(102)
	if wakes != 2 {
		t.Fatalf("wakes = %d, want 2", wakes)
	}
}
