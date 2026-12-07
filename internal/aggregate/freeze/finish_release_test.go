package freeze_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/aggregate/freeze"
	"github.com/Stellar-Index/StellarIndex/internal/canonical"
)

// FinishRelease closes the row only when nothing holds the pair any more: a live marker, or another window's durable
// ladder, means the row belongs to a freeze that is still running.
func TestFinishRelease_ClosesTheRowOnlyWhenNothingHoldsThePair(t *testing.T) {
	ctx := context.Background()
	asset, quote := nativeUSD(t)
	newWriter := func(t *testing.T) (*freeze.Writer, *recoveringSink, *windowedFakeLadderStore) {
		t.Helper()
		_, rdb := newRedis(t)
		sink := &recoveringSink{}
		store := newWindowedFakeLadderStore()
		w, err := freeze.NewWriter(rdb, 0, freeze.WithLadderStore(store, 0), freeze.WithEventSink(sink))
		if err != nil {
			t.Fatalf("NewWriter: %v", err)
		}
		return w, sink, store
	}
	hold := func(t *testing.T, w *freeze.Writer, window time.Duration) {
		t.Helper()
		if err := w.MarkHoldForWindow(ctx, asset, quote, window, "0.1242",
			freezeDecision(), freshState(time.Now().UTC()), 14*time.Minute); err != nil {
			t.Fatalf("MarkHoldForWindow(%s): %v", window, err)
		}
	}

	t.Run("sibling window still held", func(t *testing.T) {
		w, sink, store := newWriter(t)
		hold(t, w, shortWindow)
		hold(t, w, longWindow)
		if err := w.FinishRelease(ctx, asset, quote, shortWindow, false, time.Time{}); err != nil {
			t.Fatalf("FinishRelease: %v", err)
		}
		if len(sink.fakeRecoverer.calls) != 0 {
			t.Errorf("row closed while the %s window still holds the pair", longWindow)
		}
		if _, held := store.windows[store.key(asset, quote)][longWindow]; !held {
			t.Error("the sibling window's durable ladder was retired")
		}
		if _, held := store.windows[store.key(asset, quote)][shortWindow]; held {
			t.Error("the released window's durable ladder is still live")
		}
	})

	t.Run("marker live with no durable sibling", func(t *testing.T) {
		w, sink, _ := newWriter(t)
		hold(t, w, shortWindow)
		if err := w.FinishRelease(ctx, asset, quote, shortWindow, false, time.Time{}); err != nil {
			t.Fatalf("FinishRelease: %v", err)
		}
		if len(sink.fakeRecoverer.calls) != 0 {
			t.Error("row closed under a live marker: that row belongs to the freeze the marker records")
		}
	})

	t.Run("nothing holds the pair", func(t *testing.T) {
		w, sink, store := newWriter(t)
		hold(t, w, shortWindow)
		if err := w.Clear(ctx, asset, quote); err != nil {
			t.Fatalf("Clear: %v", err)
		}
		if err := w.FinishRelease(ctx, asset, quote, shortWindow, false, time.Time{}); err != nil {
			t.Fatalf("FinishRelease: %v", err)
		}
		if len(sink.fakeRecoverer.calls) != 1 || sink.fakeRecoverer.by[0] != freeze.ReleasedBySystemRecovery {
			t.Errorf("row closes = %d by %v, want one by %s", len(sink.fakeRecoverer.calls), sink.fakeRecoverer.by, freeze.ReleasedBySystemRecovery)
		}
		if len(store.windows[store.key(asset, quote)]) != 0 {
			t.Error("a durable window ladder survived the finished release")
		}
		// Already closed is success; any other close failure is returned so the caller retries.
		sink.fakeRecoverer.failWith = freeze.ErrNoOpenRow
		if err := w.FinishRelease(ctx, asset, quote, shortWindow, false, time.Time{}); err != nil {
			t.Errorf("FinishRelease on an already-closed row = %v, want nil", err)
		}
		sink.fakeRecoverer.failWith = errors.New("postgres: connection reset")
		if err := w.FinishRelease(ctx, asset, quote, shortWindow, false, time.Time{}); err == nil {
			t.Error("a failed row close was swallowed; the caller cannot retry it")
		}
	})
}

// rowBoundLadderStore refuses ladder writes once the pair's row is closed, as the production sink does.
type rowBoundLadderStore struct {
	*windowedFakeLadderStore
	closed bool
}

func (s *rowBoundLadderStore) SaveLadder(ctx context.Context, asset, quote canonical.Asset, st freeze.State) error {
	if s.closed {
		return fmt.Errorf("store: not found (%w)", freeze.ErrNoOpenRow)
	}
	return s.windowedFakeLadderStore.SaveLadder(ctx, asset, quote, st)
}

func (s *rowBoundLadderStore) SaveWindowLadder(
	ctx context.Context, asset, quote canonical.Asset, window time.Duration, st freeze.State,
) error {
	if s.closed {
		return fmt.Errorf("store: not found (%w)", freeze.ErrNoOpenRow)
	}
	return s.windowedFakeLadderStore.SaveWindowLadder(ctx, asset, quote, window, st)
}

// rowClosingSink closes the store's row on MarkRecovered.
type rowClosingSink struct {
	recordingSink
	store  *rowBoundLadderStore
	closes int
}

func (s *rowClosingSink) MarkRecovered(context.Context, canonical.Asset, canonical.Asset, string) error {
	if s.store.closed {
		return freeze.ErrNoOpenRow
	}
	s.store.closed = true
	s.closes++
	return nil
}

// timedClosingSink also takes the release time, as the Postgres sink does.
type timedClosingSink struct {
	rowClosingSink
	at []time.Time
}

func (s *timedClosingSink) MarkRecoveredAt(ctx context.Context, asset, quote canonical.Asset, by string, at time.Time) error {
	s.at = append(s.at, at)
	return s.MarkRecovered(ctx, asset, quote, by)
}

// A close that lands on a retry is stamped with the release's own time; with no time given the sink stamps now.
func TestFinishRelease_ClosesTheRowAtTheReleaseTime(t *testing.T) {
	ctx := context.Background()
	asset, quote := nativeUSD(t)
	releasedAt := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name string
		at   time.Time
		want []time.Time
	}{
		{"release time carried", releasedAt, []time.Time{releasedAt}},
		{"no release time", time.Time{}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, rdb := newRedis(t)
			store := &rowBoundLadderStore{windowedFakeLadderStore: newWindowedFakeLadderStore()}
			sink := &timedClosingSink{rowClosingSink: rowClosingSink{store: store}}
			w, err := freeze.NewWriter(rdb, 0, freeze.WithLadderStore(store, 0), freeze.WithEventSink(sink))
			if err != nil {
				t.Fatalf("NewWriter: %v", err)
			}
			if err := w.FinishRelease(ctx, asset, quote, shortWindow, false, tc.at); err != nil {
				t.Fatalf("FinishRelease: %v", err)
			}
			if sink.closes != 1 || !slices.Equal(sink.at, tc.want) {
				t.Errorf("closes %d at %v, want 1 at %v", sink.closes, sink.at, tc.want)
			}
		})
	}
}

// A release that already closed its row is finished: the ladder writes find no open row, and that is the end state.
func TestFinishRelease_ARowAlreadyClosedIsFinished(t *testing.T) {
	ctx := context.Background()
	asset, quote := nativeUSD(t)
	_, rdb := newRedis(t)
	store := &rowBoundLadderStore{windowedFakeLadderStore: newWindowedFakeLadderStore()}
	sink := &rowClosingSink{store: store}
	w, err := freeze.NewWriter(rdb, 0, freeze.WithLadderStore(store, 0), freeze.WithEventSink(sink))
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}
	if err := w.MarkHoldForWindow(ctx, asset, quote, shortWindow, "0.1242",
		freezeDecision(), freshState(time.Now().UTC()), 14*time.Minute); err != nil {
		t.Fatalf("MarkHoldForWindow: %v", err)
	}
	if kept, err := w.ReleaseWindow(ctx, asset, quote, shortWindow); err != nil || kept {
		t.Fatalf("ReleaseWindow = (kept=%v, err=%v), want (false, nil)", kept, err)
	}
	if !store.closed || sink.closes != 1 {
		t.Fatalf("setup: the release did not close the row (closed=%v closes=%d)", store.closed, sink.closes)
	}
	if err := w.FinishRelease(ctx, asset, quote, shortWindow, false, time.Time{}); err != nil {
		t.Errorf("FinishRelease after a clean release = %v, want nil: the entry would stay pending for ever", err)
	}
	if sink.closes != 1 {
		t.Errorf("row closes = %d, want 1", sink.closes)
	}
}

// With another window of the pair still frozen in the caller, only the released window's ladder is retired.
func TestFinishRelease_PairHeldRetiresOnlyTheWindowLadder(t *testing.T) {
	ctx := context.Background()
	asset, quote := nativeUSD(t)
	_, rdb := newRedis(t)
	sink := &recoveringSink{}
	store := newWindowedFakeLadderStore()
	w, err := freeze.NewWriter(rdb, 0, freeze.WithLadderStore(store, 0), freeze.WithEventSink(sink))
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}
	if err := w.MarkHoldForWindow(ctx, asset, quote, shortWindow, "0.1242",
		freezeDecision(), freshState(time.Now().UTC()), 14*time.Minute); err != nil {
		t.Fatalf("MarkHoldForWindow: %v", err)
	}
	// The marker is lost and no durable sibling is recorded: only the caller knows the pair is still held.
	if err := rdb.FlushAll(ctx).Err(); err != nil {
		t.Fatalf("flush: %v", err)
	}
	if err := w.FinishRelease(ctx, asset, quote, shortWindow, true, time.Time{}); err != nil {
		t.Fatalf("FinishRelease: %v", err)
	}
	if len(sink.fakeRecoverer.calls) != 0 {
		t.Error("row closed although the caller still holds another window of the pair")
	}
	if _, held := store.windows[store.key(asset, quote)][shortWindow]; held {
		t.Error("the released window's durable ladder is still live")
	}
}
