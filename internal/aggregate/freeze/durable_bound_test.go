package freeze_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/aggregate/anomaly"
	"github.com/Stellar-Index/StellarIndex/internal/aggregate/freeze"
	"github.com/Stellar-Index/StellarIndex/internal/canonical"
)

// hangingSink blocks every call until its context ends, as a stalled database does, and counts the calls that reached it.
type hangingSink struct {
	calls atomic.Int64
	hang  atomic.Bool
}

func (s *hangingSink) RecordFreeze(ctx context.Context, _, _ canonical.Asset, _ string, _ anomaly.Decision) error {
	s.calls.Add(1)
	if !s.hang.Load() {
		return nil
	}
	<-ctx.Done()
	return ctx.Err()
}

// A hanging durable store costs the writer one bounded call; the calls that follow are skipped until the cooldown ends,
// and the Redis marker is written throughout. After the cooldown the store is tried again and, healthy, used normally.
func TestWriter_DurableCallBoundSkipsAHangingStore(t *testing.T) {
	_, rdb := newRedis(t)
	sink := &hangingSink{}
	sink.hang.Store(true)
	var clock atomic.Int64
	start := time.Now().UTC()
	clock.Store(start.UnixNano())
	now := func() time.Time { return time.Unix(0, clock.Load()).UTC() }
	w, err := freeze.NewWriter(rdb, 0,
		freeze.WithEventSink(sink),
		freeze.WithClock(now),
		freeze.WithDurableCallBound(50*time.Millisecond, 30*time.Second))
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}
	l, _ := freeze.NewLooker(rdb)
	asset, quote := nativeUSD(t)
	mark := func() time.Duration {
		t.Helper()
		began := time.Now()
		if err := w.MarkHold(context.Background(), asset, quote, "0.1",
			anomaly.Decision{Action: anomaly.ActionFreeze}, freeze.State{FiredAt: now()}, time.Hour); err != nil {
			t.Fatalf("MarkHold: %v", err)
		}
		return time.Since(began)
	}

	first := mark()
	if first > 2*time.Second {
		t.Fatalf("the first MarkHold took %v against a hanging store, want about one 50ms bound", first)
	}
	reached := sink.calls.Load()
	if reached == 0 {
		t.Fatal("setup: the store was never called")
	}
	for range 20 {
		if took := mark(); took > 40*time.Millisecond {
			t.Fatalf("a MarkHold inside the cooldown took %v, want it to skip the store", took)
		}
	}
	if got := sink.calls.Load(); got != reached {
		t.Errorf("store calls inside the cooldown = %d, want none past the first %d", got-reached, reached)
	}
	if frozen, _ := l.FrozenForPair(context.Background(), asset, quote); !frozen {
		t.Fatal("the Redis marker was not written while the durable store was skipped")
	}

	sink.hang.Store(false)
	clock.Store(start.Add(31 * time.Second).UnixNano())
	mark()
	if got := sink.calls.Load(); got != reached+1 {
		t.Errorf("store calls after the cooldown = %d, want exactly one", got-reached)
	}
}

// A caller that cancels its own context does not open the cooldown: that says nothing about the store.
func TestWriter_DurableCallBoundIgnoresCallerCancellation(t *testing.T) {
	_, rdb := newRedis(t)
	sink := &hangingSink{}
	sink.hang.Store(true)
	w, err := freeze.NewWriter(rdb, 0,
		freeze.WithEventSink(sink),
		freeze.WithDurableCallBound(time.Minute, time.Hour))
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}
	asset, quote := nativeUSD(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	// The Redis write shares the cancelled context, so MarkHold itself may fail; only the store's call count matters here.
	_ = w.MarkHold(ctx, asset, quote, "0.1", anomaly.Decision{Action: anomaly.ActionFreeze},
		freeze.State{FiredAt: time.Now().UTC()}, time.Hour)
	before := sink.calls.Load()

	sink.hang.Store(false)
	if err := w.MarkHold(context.Background(), asset, quote, "0.1", anomaly.Decision{Action: anomaly.ActionFreeze},
		freeze.State{FiredAt: time.Now().UTC()}, time.Hour); err != nil && !errors.Is(err, context.Canceled) {
		t.Fatalf("MarkHold: %v", err)
	}
	if got := sink.calls.Load(); got == before {
		t.Error("the store was skipped after the caller cancelled; only the bound's own timeout may open the cooldown")
	}
}
