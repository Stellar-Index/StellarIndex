package freeze_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/aggregate/freeze"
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
		if err := w.FinishRelease(ctx, asset, quote, shortWindow); err != nil {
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
		if err := w.FinishRelease(ctx, asset, quote, shortWindow); err != nil {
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
		if err := w.FinishRelease(ctx, asset, quote, shortWindow); err != nil {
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
		if err := w.FinishRelease(ctx, asset, quote, shortWindow); err != nil {
			t.Errorf("FinishRelease on an already-closed row = %v, want nil", err)
		}
		sink.fakeRecoverer.failWith = errors.New("postgres: connection reset")
		if err := w.FinishRelease(ctx, asset, quote, shortWindow); err == nil {
			t.Error("a failed row close was swallowed; the caller cannot retry it")
		}
	})
}
