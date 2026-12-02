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
	store := &fakeStore{haveCursor: true, projectorCursor: 10, tipLedger: 10}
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
	store.mu.Lock()
	store.tipLedger = 12
	store.mu.Unlock()
	deadline := time.Now().Add(Interval / 2)
	for cursor() != 12 {
		if time.Now().After(deadline) {
			t.Fatalf("cursor = %d after %s, want 12 from the wake", cursor(), Interval/2)
		}
		p.Wake()
		time.Sleep(10 * time.Millisecond)
	}
}

// Only a source at the live tip with no failed row cycles on a wake. A retrying source would spend its cycle-counted
// give-up budget early, and a source catching up is woken on every cursor move.
func TestProjector_WakeAllowedOnlyAtTheTipWithNoFailedRow(t *testing.T) {
	p := New(nil, Registry{Sources: []Source{{Name: "a"}}}, nil, nil)
	var tr poisonTracker
	if p.wakeAllowed("a", &tr) {
		t.Fatal("a source with no measured lag must wait for its tick")
	}
	p.publishLag("a", 101, 101)
	if !p.wakeAllowed("a", &tr) {
		t.Fatal("a source one ledger behind the tip must cycle on a wake")
	}
	p.publishLag("a", 101, 101+wakeMaxLagLedgers)
	if p.wakeAllowed("a", &tr) {
		t.Fatal("a source catching up must keep the ticker's pace")
	}
	p.publishLag("a", 101, 101)
	tr.fail(rowIdentity{})
	if p.wakeAllowed("a", &tr) {
		t.Fatal("a source retrying a failed row must keep the ticker's pace")
	}
}
