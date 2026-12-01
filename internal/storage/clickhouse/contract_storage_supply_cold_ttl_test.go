package clickhouse

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
)

// blockingTTLConn holds ttl_live_until lookups while block is set, until release closes or their ctx ends, and records the
// deadline the last one ran under.
type blockingTTLConn struct {
	*storageRowsConn
	block    atomic.Bool
	release  chan struct{}
	started  chan struct{}
	deadline atomic.Int64 // unix nanos
}

func newBlockingTTLConn(c *storageRowsConn) *blockingTTLConn {
	b := &blockingTTLConn{storageRowsConn: c, release: make(chan struct{}), started: make(chan struct{}, 1)}
	b.block.Store(true)
	return b
}

func (c *blockingTTLConn) Query(ctx context.Context, query string, args ...any) (driver.Rows, error) {
	if strings.Contains(query, "ttl_live_until") && c.block.Load() {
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

// cancelOnStart cancels the returned ctx once the conn's first blocked lookup has started.
func cancelOnStart(t *testing.T, conn *blockingTTLConn) context.Context {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	go func() {
		select {
		case <-conn.started:
			cancel()
		case <-ctx.Done():
		}
	}()
	return ctx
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

func flightsIdle(m *supplyTTLMemo) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.flights) == 0
}

func memoAt(m *supplyTTLMemo, contractID string) (bool, time.Time) {
	got, at := m.get(contractID)
	return got != nil, at
}

// A contract with no memo gets its full TTL lookup on the detached deadline, not the fill's: a fill that gives up still leaves
// the lookup running, and once it completes the memo it stored lets the next fill skip every live key.
func TestDetachedTTLLookupOutlivesTheFillAndStoresTheMemo(t *testing.T) {
	h := newMemoHarness(t)
	for _, k := range h.keys {
		h.conn.liveUntil[k] = h.conn.tip + 100
	}
	h.script()
	conn := newBlockingTTLConn(h.conn)
	r := newExplorerReader(conn)

	_, err := r.ContractStorageSupply(cancelOnStart(t, conn), caocxwnxContractID)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want the fill's own cancellation", err)
	}
	if !strings.Contains(err.Error(), "ttl_detached=true") {
		t.Errorf("error does not say the lookup ran detached: %v", err)
	}
	if left := time.Until(time.Unix(0, conn.deadline.Load())); left < detachedTTLLookupTimeout-time.Minute {
		t.Errorf("detached lookup deadline %s away, want about %s", left, detachedTTLLookupTimeout)
	}
	if ok, _ := memoAt(&r.supplyTTL, caocxwnxContractID); ok {
		t.Fatal("a memo was stored before the full lookup completed")
	}

	close(conn.release)
	waitFor(t, "the detached lookup", func() bool { return flightsIdle(&r.supplyTTL) })
	if ok, _ := memoAt(&r.supplyTTL, caocxwnxContractID); !ok {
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
func TestDetachedTTLLookupFailureStoresNoMemo(t *testing.T) {
	h := newMemoHarness(t)
	h.script()
	h.conn.ttlErr = errors.New("ttl lookup failed")
	if _, err := h.r.ContractStorageSupply(t.Context(), caocxwnxContractID); err == nil {
		t.Fatal("fill succeeded despite a failing TTL lookup")
	}
	if !flightsIdle(&h.r.supplyTTL) {
		t.Fatal("a failed lookup kept its queue place")
	}
	if ok, _ := memoAt(&h.r.supplyTTL, caocxwnxContractID); ok {
		t.Fatal("a failed lookup stored a memo")
	}
}

// From supplyTTLMemoRefreshAge the next full lookup starts detached while the old memo keeps serving; the new memo is dated
// from that lookup's start. Past supplyTTLMemoMaxAge the old memo is not used even though the refresh has not landed.
func TestSupplyTTLMemoRefreshesEarlyAndNeverServesPastMaxAge(t *testing.T) {
	h := newMemoHarness(t)
	for _, k := range h.keys {
		h.conn.liveUntil[k] = h.conn.tip + 100
	}
	conn := newBlockingTTLConn(h.conn)
	conn.block.Store(false)
	r := newExplorerReader(conn)
	t0 := time.Unix(1_000_000, 0)
	var clock atomic.Int64
	clock.Store(t0.UnixNano())
	r.supplyTTL.now = func() time.Time { return time.Unix(0, clock.Load()) }
	fill := func(ctx context.Context) error {
		h.script()
		_, err := r.ContractStorageSupply(ctx, caocxwnxContractID)
		return err
	}
	if err := fill(t.Context()); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the first lookup", func() bool { return flightsIdle(&r.supplyTTL) })

	refreshAt := t0.Add(supplyTTLMemoRefreshAge + time.Minute)
	clock.Store(refreshAt.UnixNano())
	conn.block.Store(true)
	if err := fill(t.Context()); err != nil {
		t.Fatalf("fill at %s: %v, want the old memo served while the refresh runs", supplyTTLMemoRefreshAge+time.Minute, err)
	}
	<-conn.started
	if _, at := memoAt(&r.supplyTTL, caocxwnxContractID); !at.Equal(t0) {
		t.Fatalf("memo dated %v while the refresh runs, want the old one (%v)", at, t0)
	}

	clock.Store(t0.Add(supplyTTLMemoMaxAge + time.Minute).UnixNano())
	if ok, _ := memoAt(&r.supplyTTL, caocxwnxContractID); ok {
		t.Fatal("the memo is served past supplyTTLMemoMaxAge")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if err := fill(ctx); err == nil {
		t.Fatal("a fill past the memo's age succeeded without a full lookup")
	}

	close(conn.release)
	waitFor(t, "the refresh", func() bool { return flightsIdle(&r.supplyTTL) })
	if ok, at := memoAt(&r.supplyTTL, caocxwnxContractID); !ok || !at.Equal(refreshAt) {
		t.Fatalf("memo present=%v dated %v, want the refresh's dated from its start %v", ok, at, refreshAt)
	}
}

// Detached lookups run at most detachedTTLLookupSlots at once, the rest queue, one per contract; a second fill of a contract
// joins its lookup; the queue is bounded; a panic and the reader's Close release everything.
func TestDetachedTTLLookupsAreBoundedAndQueued(t *testing.T) {
	var m supplyTTLMemo
	release := make(chan struct{})
	var running atomic.Int32
	slow := func(ctx context.Context) (map[string]uint32, error) {
		running.Add(1)
		defer running.Add(-1)
		select {
		case <-release:
			return map[string]uint32{"k": 1}, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	leaderDone := make(chan error, 1)
	go func() {
		found, ran, err := m.detachedLookup(context.Background(), "A", slow)
		if err == nil && (!ran || found["k"] != 1) {
			err = errors.New("leader did not get its own result")
		}
		leaderDone <- err
	}()
	for _, id := range []string{"B", "C"} {
		m.refresh(id, slow)
	}
	waitFor(t, "two lookups running", func() bool { return running.Load() == 2 })
	time.Sleep(20 * time.Millisecond)
	if n := running.Load(); n != 2 {
		t.Fatalf("%d lookups running, want %d", n, detachedTTLLookupSlots)
	}

	joinCtx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if _, ran, err := m.detachedLookup(joinCtx, "A", slow); ran || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("joiner: ran=%v err=%v, want it to wait on its own deadline without starting a lookup", ran, err)
	}
	for i := 0; i < supplyTTLMemoMaxContracts; i++ {
		m.refresh("q"+strconv.Itoa(i), slow)
	}
	if _, _, err := m.detachedLookup(t.Context(), "overflow", slow); !errors.Is(err, errDetachedTTLLookupsFull) {
		t.Fatalf("err = %v, want errDetachedTTLLookupsFull once the queue is full", err)
	}

	close(release)
	if err := <-leaderDone; err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the queue to drain", func() bool { return flightsIdle(&m) })

	if _, _, err := m.detachedLookup(t.Context(), "P", func(context.Context) (map[string]uint32, error) { panic("boom") }); !errors.Is(err, errDetachedTTLLookupPanicked) {
		t.Fatalf("err = %v, want the panic reported", err)
	}

	block := make(chan struct{})
	defer close(block)
	stopped := make(chan error, 1)
	go func() {
		_, _, err := m.detachedLookup(context.Background(), "S", func(ctx context.Context) (map[string]uint32, error) {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-block:
				return nil, nil
			}
		})
		stopped <- err
	}()
	waitFor(t, "the lookup to queue", func() bool { return !flightsIdle(&m) })
	m.stop()
	if err := <-stopped; err == nil {
		t.Fatal("a detached lookup survived the reader's Close")
	}
	if _, _, err := m.detachedLookup(t.Context(), "after", slow); !errors.Is(err, errReaderClosed) {
		t.Fatalf("err = %v after Close, want errReaderClosed", err)
	}
}
