package clickhouse

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
)

// blockingTTLConn holds every ttl_live_until lookup until release closes (or its ctx ends) and records the deadline it ran under.
type blockingTTLConn struct {
	*storageRowsConn
	release  chan struct{}
	started  chan struct{}
	deadline atomic.Int64 // unix nanos of the lookup ctx's deadline
}

func (c *blockingTTLConn) Query(ctx context.Context, query string, args ...any) (driver.Rows, error) {
	if strings.Contains(query, "ttl_live_until") {
		if dl, ok := ctx.Deadline(); ok {
			c.deadline.Store(dl.UnixNano())
		}
		select {
		case c.started <- struct{}{}:
		default:
		}
		select {
		case <-c.release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return c.storageRowsConn.Query(ctx, query, args...)
}

// waitFor polls cond in 1 ms steps for at most 5 s.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		if cond() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

func coldSlotFree(m *supplyTTLMemo) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.cold == nil
}

// A contract with no memo gets its full TTL lookup on the detached cold deadline, not the fill's: a fill that gives up still
// leaves the lookup running, and once it completes the memo it stored lets the next fill skip every live key.
func TestColdTTLLookupOutlivesTheFillAndStoresTheMemo(t *testing.T) {
	h := newMemoHarness(t)
	for _, k := range h.keys {
		h.conn.liveUntil[k] = h.conn.tip + 100
	}
	h.script()
	conn := &blockingTTLConn{storageRowsConn: h.conn, release: make(chan struct{}), started: make(chan struct{}, 1)}
	r := newExplorerReader(conn)

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	_, err := r.ContractStorageSupply(ctx, caocxwnxContractID)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want the fill's own deadline", err)
	}
	if !strings.Contains(err.Error(), "ttl_detached=true") {
		t.Errorf("error does not say the lookup ran detached: %v", err)
	}
	if left := time.Until(time.Unix(0, conn.deadline.Load())); left < coldTTLLookupTimeout-time.Minute {
		t.Errorf("detached lookup deadline %s away, want about %s", left, coldTTLLookupTimeout)
	}
	if r.supplyTTL.get(caocxwnxContractID) != nil {
		t.Fatal("a memo was stored before the full lookup completed")
	}

	close(conn.release)
	waitFor(t, "the detached lookup", func() bool { return coldSlotFree(&r.supplyTTL) })
	if r.supplyTTL.get(caocxwnxContractID) == nil {
		t.Fatal("the completed detached lookup stored no memo")
	}
	h.conn.ttlLookups = nil
	h.script()
	got, err := r.ContractStorageSupply(t.Context(), caocxwnxContractID)
	if err != nil {
		t.Fatalf("fill after the detached lookup: %v", err)
	}
	if n := len(h.conn.ttlLookups); n != 0 {
		t.Errorf("fill after the detached lookup ran %d TTL lookups, want 0: every key is live in the memo", n)
	}
	h.script()
	want, err := newExplorerReader(h.conn).ContractStorageSupply(t.Context(), caocxwnxContractID)
	if err != nil {
		t.Fatal(err)
	}
	if !sameSupply(got, want) {
		t.Errorf("reading from the memo %+v differs from a full lookup %+v", got, want)
	}
}

// A detached lookup that fails stores nothing: only a complete lookup produces a memo.
func TestColdTTLLookupFailureStoresNoMemo(t *testing.T) {
	h := newMemoHarness(t)
	h.script()
	h.conn.ttlErr = errors.New("ttl lookup failed")
	if _, err := h.r.ContractStorageSupply(t.Context(), caocxwnxContractID); err == nil {
		t.Fatal("fill succeeded despite a failing TTL lookup")
	}
	if !coldSlotFree(&h.r.supplyTTL) {
		t.Fatal("a failed lookup kept the detached slot")
	}
	if h.r.supplyTTL.get(caocxwnxContractID) != nil {
		t.Fatal("a failed lookup stored a memo")
	}
}

// One detached lookup at a time: a second contract does not wait for the slot and looks up under its own deadline, a second
// fill of the same contract joins the running lookup, and a panic releases the slot.
func TestColdTTLLookupHoldsOneSlot(t *testing.T) {
	var m supplyTTLMemo
	release := make(chan struct{})
	var calls atomic.Int32
	slow := func(ctx context.Context) (map[string]uint32, error) {
		calls.Add(1)
		select {
		case <-release:
			return map[string]uint32{"k": 1}, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	leaderDone := make(chan error, 1)
	go func() {
		found, ran, err := m.coldLookup(context.Background(), "A", slow)
		if err == nil && (!ran || found["k"] != 1) {
			err = errors.New("leader did not get its own result")
		}
		leaderDone <- err
	}()
	waitFor(t, "the first lookup to start", func() bool { return calls.Load() == 1 })

	_, ran, err := m.coldLookup(t.Context(), "B", func(context.Context) (map[string]uint32, error) {
		t.Error("a second contract's lookup ran detached while the slot was held")
		return nil, nil
	})
	if ran || err != nil {
		t.Fatalf("second contract: ran=%v err=%v, want ran=false with no error so it looks up under its own deadline", ran, err)
	}

	joinCtx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if _, ran, err := m.coldLookup(joinCtx, "A", slow); ran || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("joiner: ran=%v err=%v, want it to wait on its own deadline without starting a lookup", ran, err)
	}
	close(release)
	if err := <-leaderDone; err != nil {
		t.Fatal(err)
	}
	if n := calls.Load(); n != 1 {
		t.Fatalf("lookups ran %d times, want 1", n)
	}

	_, _, err = m.coldLookup(t.Context(), "C", func(context.Context) (map[string]uint32, error) { panic("boom") })
	if !errors.Is(err, errColdTTLLookupPanicked) {
		t.Fatalf("err = %v, want the panic reported", err)
	}
	if !coldSlotFree(&m) {
		t.Fatal("a panicking lookup kept the slot")
	}
}
