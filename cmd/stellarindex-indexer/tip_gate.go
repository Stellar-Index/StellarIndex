package main

import (
	"sync"
	"time"
)

// tipGateLiveWithin is how recently a ledger must have closed for the stream to count as live.
const tipGateLiveWithin = 30 * time.Second

// tipGate wakes the projector once per live ledger, when that ledger is both under the ledgerstream cursor and in the
// ClickHouse lake: the two bounds the projector scans to. Either can land first, so each reports its position and the
// wake follows the lower one. While the stream replays history it never wakes: every wake is a full cycle per source,
// and the projector's own ticker already batches a replay.
type tipGate struct {
	wake func()

	// lakeless is set when the projector does not scan to the lake: the cursor alone then decides.
	lakeless bool

	mu           sync.Mutex
	live         bool
	cursor, lake uint32
	woken        uint32
}

// observe records whether the ledger about to be processed closed recently enough to be the live tip.
func (g *tipGate) observe(closedAt, now time.Time) {
	g.mu.Lock()
	g.live = now.Sub(closedAt) <= tipGateLiveWithin
	g.mu.Unlock()
}

func (g *tipGate) cursorAt(ledger uint32) {
	if g.lakeless {
		g.advance(&g.lake, ledger)
	}
	g.advance(&g.cursor, ledger)
}

func (g *tipGate) lakeAt(ledger uint32) { g.advance(&g.lake, ledger) }

func (g *tipGate) advance(pos *uint32, ledger uint32) {
	g.mu.Lock()
	*pos = max(*pos, ledger)
	ready := min(g.cursor, g.lake)
	fire := g.live && ready > g.woken
	if ready > g.woken {
		g.woken = ready
	}
	g.mu.Unlock()
	if fire && g.wake != nil {
		g.wake()
	}
}
