package freeze

import (
	"context"
	"errors"
	"sync"
	"time"
)

// ErrDurableSkipped is returned for a durable-store call skipped because an earlier one ran out its bound.
var ErrDurableSkipped = errors.New("freeze: durable store call skipped after a timeout")

// durableBound caps every durable-store call the [Writer] makes and, once one runs the cap out, skips the next ones for a
// cooldown. The writer is called from inside the price tick against the same database the tick reads trades from, so a
// hanging store would otherwise spend the tick's whole deadline one freeze at a time. A zero timeout disables it.
type durableBound struct {
	timeout  time.Duration
	cooldown time.Duration

	mu        sync.Mutex
	openUntil time.Time
}

// WithDurableCallBound caps each durable-store call at timeout and skips them for cooldown after one times out; the
// skipped call fails with [ErrDurableSkipped], which every call site already handles as a store error.
func WithDurableCallBound(timeout, cooldown time.Duration) WriterOption {
	return func(w *Writer) {
		w.durable = &durableBound{timeout: timeout, cooldown: cooldown}
	}
}

// durableSkipping reports whether durable-store calls are currently skipped.
func (w *Writer) durableSkipping() bool {
	b := w.durable
	if b == nil || b.timeout <= 0 {
		return false
	}
	now := w.now()
	b.mu.Lock()
	defer b.mu.Unlock()
	return now.Before(b.openUntil)
}

// bounded runs one durable-store call under the writer's bound, or directly when none is set.
func (w *Writer) bounded(ctx context.Context, call func(ctx context.Context) error) error {
	b := w.durable
	if b == nil || b.timeout <= 0 {
		return call(ctx)
	}
	if w.durableSkipping() {
		return ErrDurableSkipped
	}
	cctx, cancel := context.WithTimeout(ctx, b.timeout)
	defer cancel()
	err := call(cctx)
	// Only this bound's own deadline opens the cooldown: a caller that cancelled says nothing about the store.
	if err != nil && errors.Is(cctx.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
		b.mu.Lock()
		b.openUntil = w.now().Add(b.cooldown)
		b.mu.Unlock()
		w.log().Warn("freeze: durable store call timed out; skipping durable calls for the cooldown",
			"timeout", b.timeout, "cooldown", b.cooldown, "err", err)
	}
	return err
}
