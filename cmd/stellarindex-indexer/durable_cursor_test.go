package main

import (
	"context"
	"io"
	"log/slog"
	"sync"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/Stellar-Index/StellarIndex/internal/obs"
	"github.com/Stellar-Index/StellarIndex/internal/pipeline"
)

// fakeCursorWriter keeps the highest value each forward-only upsert would leave, as the store's WHERE guards do.
type fakeCursorWriter struct {
	cursor, account, classic uint32
	cursorSrc                string
}

func (f *fakeCursorWriter) UpsertCursor(_ context.Context, source, _ string, lastLedger uint32) error {
	f.cursorSrc = source
	f.cursor = max(f.cursor, lastLedger)
	return nil
}

func (f *fakeCursorWriter) UpsertAccountObserverWatermark(_ context.Context, l uint32) error {
	f.account = max(f.account, l)
	return nil
}

func (f *fakeCursorWriter) UpsertClassicObserverWatermark(_ context.Context, l uint32) error {
	f.classic = max(f.classic, l)
	return nil
}

type fixedMarks struct{ processed, durable uint32 }

func (m *fixedMarks) Processed() uint32      { return m.processed }
func (m *fixedMarks) DurableThrough() uint32 { return m.durable }
func (m *fixedMarks) AllLanded()             { m.durable = m.processed }

// Ledgers 101..105 are processed but a row of 103 has not landed: the cursor and both observer watermarks must stop at
// 102, or a crash now resumes at 106 and 103's row is never written.
func TestDurableCursor_CommitsDurableLedgerNotProcessed(t *testing.T) {
	store := &fakeCursorWriter{}
	marks := &fixedMarks{processed: 105, durable: 102}
	c := &durableCursor{
		store: store, marks: marks, logger: slog.New(slog.NewTextHandler(io.Discard, nil)), written: 100,
		accountObserverActive: true, classicObserverActive: true,
	}

	c.checkpoint(context.Background())

	if store.cursor != 102 || store.cursorSrc != cursorSource {
		t.Fatalf("cursor = (%q, %d), want (%q, 102): it passed a ledger whose rows have not landed", store.cursorSrc, store.cursor, cursorSource)
	}
	if store.account != 102 || store.classic != 102 {
		t.Fatalf("watermarks account=%d classic=%d, want 102 each", store.account, store.classic)
	}
	if got := testutil.ToFloat64(obs.CursorDurableLagLedgers); got != 3 {
		t.Fatalf("durable lag gauge = %v, want 3", got)
	}
	if got := testutil.ToFloat64(obs.CursorLastLedger.WithLabelValues(cursorSource)); got != 102 {
		t.Fatalf("cursor gauge = %v, want 102", got)
	}

	// The stuck row lands: the next checkpoint catches the cursor up to the processed ledger.
	marks.durable = 105
	c.checkpoint(context.Background())
	if store.cursor != 105 || store.account != 105 || store.classic != 105 {
		t.Fatalf("after landing: cursor=%d account=%d classic=%d, want 105", store.cursor, store.account, store.classic)
	}
	if got := testutil.ToFloat64(obs.CursorDurableLagLedgers); got != 0 {
		t.Fatalf("durable lag gauge = %v, want 0", got)
	}
}

// An inactive observer's watermark must not advance, whatever the cursor does.
func TestDurableCursor_InactiveObserversStayPut(t *testing.T) {
	store := &fakeCursorWriter{}
	c := &durableCursor{
		store: store, marks: &fixedMarks{processed: 7, durable: 7},
		logger: slog.New(slog.NewTextHandler(io.Discard, nil)), written: 5,
	}
	c.checkpoint(context.Background())
	if store.cursor != 7 || store.account != 0 || store.classic != 0 {
		t.Fatalf("cursor=%d account=%d classic=%d, want 7/0/0", store.cursor, store.account, store.classic)
	}
}

// Ledgers 101..105 are processed and the durable mark is 102 when the sink lane returns. Only a closed channel drained
// with nothing abandoned may commit 105; otherwise the cursor stays at 102 so the restart re-walks 103..105.
func TestDurableCursor_FinalCommit(t *testing.T) {
	for _, tc := range []struct {
		name        string
		loss        pipeline.ShutdownLoss
		safeToClose bool
		want        uint32
	}{
		{"abandoned rows keep the durable mark", pipeline.ShutdownLoss{Rows: 1, MinLedger: 104}, true, 102},
		{"channel left open keeps the durable mark", pipeline.ShutdownLoss{}, false, 102},
		{"clean drain commits the processed ledger", pipeline.ShutdownLoss{}, true, 105},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &fakeCursorWriter{}
			marks := &fixedMarks{processed: 105, durable: 102}
			c := &durableCursor{
				store: store, marks: marks, logger: slog.New(slog.NewTextHandler(io.Discard, nil)), written: 100,
				accountObserverActive: true, classicObserverActive: true,
			}
			c.checkpoint(context.Background())

			c.finalCommit(context.Background(), tc.loss, tc.safeToClose)

			if store.cursor != tc.want || store.account != tc.want || store.classic != tc.want {
				t.Fatalf("cursor=%d account=%d classic=%d, want %d each", store.cursor, store.account, store.classic, tc.want)
			}
		})
	}
}

// The cursor for a ledger must be committed when its last row lands, not when the next ledger arrives: follow commits
// on the marks' signal and reports the move once.
func TestDurableCursor_FollowCommitsWhenRowsLand(t *testing.T) {
	store := &fakeCursorWriter{}
	marks := &fixedMarks{processed: 101, durable: 100}
	moved := make(chan uint32, 4)
	c := &durableCursor{
		store: store, marks: marks, logger: slog.New(slog.NewTextHandler(io.Discard, nil)), written: 100,
		onAdvance: func(through uint32) { moved <- through },
	}
	// The producer's own checkpoint for 101 finds its row still pending.
	c.checkpoint(context.Background())
	if store.cursor != 0 || len(moved) != 0 {
		t.Fatalf("cursor=%d moved=%d before the row landed, want no commit", store.cursor, len(moved))
	}

	ctx, cancel := context.WithCancel(context.Background())
	advanced := make(chan struct{}, 1)
	done := make(chan struct{})
	go func() { defer close(done); c.follow(ctx, advanced) }()

	marks.durable = 101
	c.censused.Store(101)
	advanced <- struct{}{}
	if got := <-moved; got != 101 {
		t.Fatalf("reported move to %d, want 101", got)
	}
	cancel()
	<-done
	if store.cursor != 101 {
		t.Fatalf("cursor = %d, want 101 committed on the landed signal", store.cursor)
	}
	// A repeat signal for the same ledger is a no-op and reports nothing.
	c.checkpoint(context.Background())
	if len(moved) != 0 {
		t.Fatalf("an unchanged cursor reported %d extra move(s)", len(moved))
	}
}

// The follower must not commit a ledger whose census row the producer has not written yet: a crash there would
// resume past the ledger and leave ledger_ingest_log without it. The producer's own checkpoint commits it.
func TestDurableCursor_FollowerStopsAtCensusedLedger(t *testing.T) {
	store := &fakeCursorWriter{}
	marks := &fixedMarks{processed: 102, durable: 102}
	var moves []uint32
	c := &durableCursor{
		store: store, marks: marks, logger: slog.New(slog.NewTextHandler(io.Discard, nil)), written: 100,
		onAdvance: func(through uint32) { moves = append(moves, through) },
	}
	c.censused.Store(101)
	c.checkpointUpTo(context.Background(), c.censused.Load())
	if store.cursor != 101 {
		t.Fatalf("follower cursor = %d, want 101: ledger 102 is durable but not censused", store.cursor)
	}
	c.censused.Store(102)
	c.checkpoint(context.Background())
	if store.cursor != 102 {
		t.Fatalf("producer cursor = %d, want 102 after its census write", store.cursor)
	}
	if len(moves) != 2 || moves[0] != 101 || moves[1] != 102 {
		t.Fatalf("moves = %v, want [101 102]", moves)
	}
}

// The same rule through follow itself: a landed signal for a durable but uncensused ledger commits only the censused one.
func TestDurableCursor_FollowHoldsAtCensusedLedger(t *testing.T) {
	store := &fakeCursorWriter{}
	moved := make(chan uint32, 4)
	c := &durableCursor{
		store: store, marks: &fixedMarks{processed: 102, durable: 102},
		logger: slog.New(slog.NewTextHandler(io.Discard, nil)), written: 100,
		onAdvance: func(through uint32) { moved <- through },
	}
	c.censused.Store(101)
	ctx, cancel := context.WithCancel(context.Background())
	advanced := make(chan struct{}, 1)
	done := make(chan struct{})
	go func() { defer close(done); c.follow(ctx, advanced) }()
	advanced <- struct{}{}
	got := <-moved
	cancel()
	<-done
	if got != 101 || store.cursor != 101 {
		t.Fatalf("follow moved to %d, cursor = %d; want 101: ledger 102 has no census row yet", got, store.cursor)
	}
}

// The follower waits for the raw event sink before it commits, and commits only what was censused before the wait:
// a ledger that became durable and censused during the wait may still have raw rows in flight.
func TestDurableCursor_FollowWaitsForRawEventSink(t *testing.T) {
	store := &fakeCursorWriter{}
	marks := &fixedMarks{processed: 101, durable: 101}
	c := &durableCursor{store: store, marks: marks, logger: slog.New(slog.NewTextHandler(io.Discard, nil)), written: 100}
	c.censused.Store(101)
	c.rawBarrier = func(context.Context) error {
		if store.cursor != 0 {
			t.Errorf("cursor = %d committed before the raw event sink settled", store.cursor)
		}
		marks.processed, marks.durable = 102, 102
		c.censused.Store(102)
		return nil
	}
	c.followOnce(context.Background())
	if store.cursor != 101 {
		t.Fatalf("cursor = %d, want 101: ledger 102 arrived during the wait", store.cursor)
	}

	// A barrier that fails or times out commits nothing; the producer's checkpoint still does.
	c.rawBarrier = func(context.Context) error { return context.DeadlineExceeded }
	c.followOnce(context.Background())
	if store.cursor != 101 {
		t.Fatalf("cursor = %d moved although the raw event sink had not settled", store.cursor)
	}
	c.checkpoint(context.Background())
	if store.cursor != 102 {
		t.Fatalf("producer cursor = %d, want 102", store.cursor)
	}
}

// The producer and the follower checkpoint concurrently. The race detector fails this test if commit stops
// serialising them (the fake store and written are unsynchronised on purpose).
func TestDurableCursor_ConcurrentCheckpointsAreSerialised(t *testing.T) {
	store := &fakeCursorWriter{}
	c := &durableCursor{
		store: store, marks: pipeline.NewLedgerMarks(500), logger: slog.New(slog.NewTextHandler(io.Discard, nil)), written: 100,
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 50 {
				c.checkpoint(context.Background())
			}
		})
	}
	wg.Wait()
	if store.cursor != 500 {
		t.Fatalf("cursor = %d, want 500", store.cursor)
	}
}
