package projector

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/consumer"
	"github.com/Stellar-Index/StellarIndex/internal/events"
)

// Wake leaves exactly one pending signal per source and never blocks, however often it is called.
func TestProjector_WakeSignalsEverySourceOnce(t *testing.T) {
	p := New(nil, Registry{Sources: []Source{{Name: "a"}, {Name: "b"}}}, nil, nil)
	p.Wake()
	p.Wake()
	for _, name := range []string{"a", "b"} {
		select {
		case <-p.wake[name]:
		default:
			t.Fatalf("source %s was not woken", name)
		}
		select {
		case <-p.wake[name]:
			t.Fatalf("source %s holds more than one pending wake", name)
		default:
		}
	}
}

// A woken source projects a newly durable ledger without waiting out the 5 s ticker.
func TestProjector_WakeCyclesBeforeTheTicker(t *testing.T) {
	store := &fakeStore{haveCursor: true, projectorCursor: 8, tipLedger: 10}
	src := Source{Name: "a"}
	p := New(nil, Registry{Sources: []Source{src}}, func(context.Context, consumer.Event) error { return nil }, nil)
	p.store = store
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); p.runOneSource(ctx, src) }()
	defer func() { cancel(); <-done }()

	cursor := func() uint32 {
		store.mu.Lock()
		defer store.mu.Unlock()
		return store.projectorCursor
	}
	// Let the immediate first cycle commit 10, so only a wake (or the 5 s tick) can reach 12.
	for cursor() != 10 {
		time.Sleep(time.Millisecond)
	}
	store.mu.Lock()
	store.tipLedger = 12
	store.mu.Unlock()
	p.Wake()
	deadline := time.Now().Add(Interval / 2)
	for cursor() != 12 {
		if time.Now().After(deadline) {
			t.Fatalf("cursor = %d after %s, want 12 from the wake", cursor(), Interval/2)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// A source counting a failed row toward a give-up budget must not be woken: the budgets are counted in cycles.
func TestPoisonTracker_RetryingWhileAFailureIsCounted(t *testing.T) {
	var tr poisonTracker
	if tr.retrying() {
		t.Fatal("a fresh tracker is not retrying")
	}
	tr.fail(rowIdentity{})
	if !tr.retrying() {
		t.Fatal("a counted failure must report retrying")
	}
}

// A source retrying a failed row must ignore wakes: each cycle spends one unit of its give-up budget, which is sized
// in ticks. The wakes are consumed, but only the ticker may run the next attempt.
func TestProjector_WakeIgnoredWhileARowIsRetrying(t *testing.T) {
	var mu sync.Mutex
	attempts := 0
	h := newWedgeHarness(t, "wake-retrying", []events.Event{lakeEvent(101, 1)}, 101, func(consumer.Event) error {
		mu.Lock()
		defer mu.Unlock()
		attempts++
		return errors.New("unclassified sink failure")
	})
	h.proj.wake = map[string]chan struct{}{h.src.Name: make(chan struct{}, 1)}
	count := func() int {
		mu.Lock()
		defer mu.Unlock()
		return attempts
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); h.proj.runOneSource(ctx, h.src) }()
	defer func() { cancel(); <-done }()

	for count() == 0 {
		time.Sleep(time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond) // let the first cycle record its failure
	first := count()
	for range 20 {
		h.proj.Wake()
		time.Sleep(10 * time.Millisecond)
	}
	if len(h.proj.wake[h.src.Name]) != 0 {
		t.Fatal("the source did not consume its wake, so the test proves nothing")
	}
	if got := count(); got != first {
		t.Fatalf("sink attempts went %d -> %d on wakes; a retrying row must wait for the ticker", first, got)
	}
}
