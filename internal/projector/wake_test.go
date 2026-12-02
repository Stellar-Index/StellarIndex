package projector

import (
	"context"
	"testing"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/consumer"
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
