package chops

import (
	"context"
	"fmt"
	"io"
	"math"

	"github.com/Stellar-Index/StellarIndex/internal/cometlp"
	"github.com/Stellar-Index/StellarIndex/internal/storage/clickhouse"
)

// cometWalk tracks each Comet pool's walk progress over one run's windows: the last ledger its history is derived through
// contiguously from its creation ledger. Progress only ever moves contiguously, so creation..progress is fully derived;
// a pool is marked walked once its progress reaches the watermark read at the start of the run that gets it there.
type cometWalk struct {
	pools []cometWalkPool
	set   func(pool string, thru uint32) error // writes the progress row
	mark  func(pool string, thru uint32) error // writes the walked marker
	log   io.Writer
}

type cometWalkPool struct {
	id                       string
	deployed, progress, done uint32 // progress and done (the walked marker): 0 = none
}

// loadCometWalk reads the progress and walked marker of each curated Comet pool of reg.
func loadCometWalk(ctx context.Context, addr string, reg []clickhouse.LendingContract, log io.Writer) (*cometWalk, error) {
	w := &cometWalk{
		set:  func(pool string, thru uint32) error { return clickhouse.SetCometWalkProgress(ctx, addr, pool, thru) },
		mark: func(pool string, thru uint32) error { return clickhouse.MarkCometPoolWalked(ctx, addr, pool, thru) },
		log:  log,
	}
	for _, c := range reg {
		deployed, ok := cometlp.PoolDeployed(c.ID)
		if c.Protocol != clickhouse.LendingComet || !ok {
			continue
		}
		progress, err := clickhouse.CometWalkProgress(ctx, addr, c.ID)
		if err != nil {
			return nil, err
		}
		done, err := clickhouse.CometPoolWalked(ctx, addr, c.ID)
		if err != nil {
			return nil, err
		}
		w.pools = append(w.pools, cometWalkPool{id: c.ID, deployed: deployed, progress: progress, done: done})
	}
	return w, nil
}

// scopedStart is where a scoped run asked to start at lo begins, and why. Only an unfinished walk resumes: with -to given,
// another contract in scope, or a pool already walked, the run is a re-derive of [lo, hi] and starts at lo.
func scopedStart(w *cometWalk, lo uint32, toGiven, allComet bool) (uint32, string) {
	switch {
	case toGiven:
		return lo, "re-derive (-to given; no resume)"
	case !allComet:
		return lo, "re-derive (a contract in scope is not a Comet pool; no resume)"
	}
	if s := w.resume(lo); s > lo {
		return s, "resuming an unfinished walk after every scoped pool's walk progress"
	}
	return lo, "from -from (a pool is walked already, or there is no progress to resume after)"
}

// resume is where an unfinished walk asked to start at lo continues: past every pool's progress when none is marked
// walked, each has progress and lo is at or below its progress+1 (the lowest such point); else lo itself.
func (w *cometWalk) resume(lo uint32) uint32 {
	if len(w.pools) == 0 {
		return lo
	}
	start := uint32(math.MaxUint32)
	for _, p := range w.pools {
		if p.done >= p.deployed || p.progress == 0 || lo > p.progress+1 {
			return lo
		}
		start = min(start, p.progress+1)
	}
	return max(lo, start)
}

// advance records [a, b] derived. A pool's progress moves to b only when the window continues it (a ≤ progress+1) or,
// with no progress yet, starts at or below its creation ledger; any other window leaves it, so it never skips a gap.
func (w *cometWalk) advance(a, b uint32) error {
	for i := range w.pools {
		p := &w.pools[i]
		continues := p.progress > 0 && a <= p.progress+1
		starts := p.progress == 0 && a <= p.deployed
		if !continues && !starts || b <= p.progress {
			continue
		}
		if err := w.set(p.id, b); err != nil {
			return err
		}
		p.progress = b
	}
	return nil
}

// mainPassMark is the main pass's per-window step: progress first, then the watermark. A failed progress write then
// leaves the watermark short too, so the next run re-derives the window and progress catches up; the reverse order would
// leave progress behind a watermark no later run re-derives below.
func (w *cometWalk) mainPassMark(setWM func(lo, hi uint32, txLedgers uint64) error) func(lo, hi uint32, txLedgers uint64) error {
	return func(lo, hi uint32, txLedgers uint64) error {
		if err := w.advance(lo, hi); err != nil {
			return err
		}
		return setWM(lo, hi, txLedgers)
	}
}

// finish is the last step of a run that derived every window without error: it marks walked each unmarked pool created
// at or below wm (the watermark read at the run's start) whose progress reached wm, and names the others' resume point.
func (w *cometWalk) finish(wm uint32) error {
	for _, p := range w.pools {
		switch {
		case p.deployed > wm || p.done >= p.deployed:
			continue
		case p.progress < wm:
			_, _ = fmt.Fprintf(w.log, "%s: comet %s walk progress %d, short of the watermark %d: not marked walked; re-run the "+
				"scoped walk with -from %d (or lower) to resume from %d\n", lendingJob, p.id, p.progress, wm, w.resumeHint(p), w.resumeHint(p))
			continue
		}
		if err := w.mark(p.id, p.progress); err != nil {
			return fmt.Errorf("%w: the pool reads as not walked until a run reaching the watermark records it", err)
		}
		_, _ = fmt.Fprintf(w.log, "%s: comet %s walked from its creation (%d) through %d\n", lendingJob, p.id, p.deployed, p.progress)
	}
	return nil
}

// resumeHint is where p's walk continues: progress+1, or its creation ledger when it has none.
func (w *cometWalk) resumeHint(p cometWalkPool) uint32 {
	if p.progress == 0 {
		return p.deployed
	}
	return p.progress + 1
}

// cometWalkNote is a Comet pool's walk state for the prover, and whether its history below wm is walked.
func cometWalkNote(deployed, walked, progress, wm uint32) (string, bool) {
	switch {
	case deployed > wm:
		return fmt.Sprintf("created at %d, after the watermark", deployed), true
	case walked < deployed:
		return fmt.Sprintf("none (walk progress %d of watermark %d)", progress, wm), false
	}
	return fmt.Sprintf("walked from its creation (%d) through %d (walk progress %d of watermark %d)", deployed, walked, progress, wm), true
}

// cometWalked prints a Comet pool's walked marker and progress, and reports whether its history below wm is walked (true
// for any other contract).
func cometWalked(ctx context.Context, addr string, c clickhouse.LendingContract, wm uint32, out io.Writer) (bool, error) {
	deployed, ok := cometlp.PoolDeployed(c.ID)
	if c.Protocol != clickhouse.LendingComet || !ok {
		return true, nil
	}
	walked, err := clickhouse.CometPoolWalked(ctx, addr, c.ID)
	if err != nil {
		return false, err
	}
	progress, err := clickhouse.CometWalkProgress(ctx, addr, c.ID)
	if err != nil {
		return false, err
	}
	note, ok := cometWalkNote(deployed, walked, progress, wm)
	_, err = fmt.Fprintf(out, "lending_state: comet %s walked marker: %s\n", c.ID, note)
	return ok, err
}
