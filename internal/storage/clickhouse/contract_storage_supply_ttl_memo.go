package clickhouse

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/worker"
)

// A Soroban TTL's liveUntilLedgerSeq only grows while its entry lives (extension, restore), so a key whose last known live_until
// is still at or beyond the tip, and whose entry has not been rewritten since, stays live and needs no lookup. stellar.ttl_live_until
// itself is NOT monotone per key (argMax(version) takes the latest write, and a deleted-then-recreated entry restarts at a lower
// live_until), which is why a changed entry ledger_seq always forces a fresh lookup.
const (
	// supplyTTLMemoMaxAge is counted from the START of the last FULL lookup (its snapshot), so no verdict is more than this old: a
	// TTL row that lagged its entry row at one fill is corrected by the next full lookup.
	supplyTTLMemoMaxAge = time.Hour
	// supplyTTLMemoRefreshAge starts the next full lookup detached while the memo still serves, so a lookup slower than one fill
	// lands before the memo reaches supplyTTLMemoMaxAge.
	supplyTTLMemoRefreshAge = 50 * time.Minute
	// supplyTTLMemoMaxContracts bounds memory: a contract holds at most maxContractStorageBalanceEntries (25,000) entries at about
	// 100 bytes each (32-byte hash key + 8 bytes of value + map overhead), 2.5 MB, so the memo is at most ~80 MB. It also bounds
	// the detached lookups queued at once.
	supplyTTLMemoMaxContracts = 32
	// detachedTTLLookupSlots bounds detached full lookups running at once; the rest wait in arrival order.
	detachedTTLLookupSlots = 2
	// detachedTTLLookupTimeout bounds one detached full lookup once it runs: the TTL-verdict refresh's bound over the same table.
	detachedTTLLookupTimeout = ttlVerdictRefreshTimeout
)

// supplyTTLEntry is what the last successful fill learned about one live key.
type supplyTTLEntry struct {
	liveUntil uint32
	ledger    uint32 // the contract-data entry's ledger_seq when liveUntil was read
}

// supplyTTLMemo keeps, per contract, the live_until of every key that was provably live at its last full lookup, and runs the
// detached full lookups that renew it.
type supplyTTLMemo struct {
	mu         sync.Mutex
	now        func() time.Time // nil means time.Now
	byContract map[string]supplyTTLMemoSet
	// flights holds the detached full lookups queued or running, one per contract; slots admits detachedTTLLookupSlots of them.
	flights map[string]*ttlLookupFlight
	slots   chan struct{}
	// life ends when the reader closes (end), ending every detached lookup.
	life context.Context
	end  context.CancelFunc
}

type supplyTTLMemoSet struct {
	at      time.Time // when the full lookup behind it started
	entries map[[32]byte]supplyTTLEntry
}

// ttlLookupFlight is one detached full TTL lookup. found and err are readable only after done closes.
type ttlLookupFlight struct {
	done  chan struct{}
	found map[string]uint32
	err   error
}

var (
	errDetachedTTLLookupPanicked = errors.New("clickhouse: detached contract storage TTL lookup panicked")
	errDetachedTTLLookupsFull    = errors.New("clickhouse: detached contract storage TTL lookups at capacity; retry shortly")
	errReaderClosed              = errors.New("clickhouse: reader closed")
)

func (m *supplyTTLMemo) clock() time.Time {
	if m.now != nil {
		return m.now()
	}
	return time.Now()
}

// get returns the contract's last good map and when its full lookup started, or nil when absent or older than
// supplyTTLMemoMaxAge. Callers only read the map.
func (m *supplyTTLMemo) get(contractID string) (map[[32]byte]supplyTTLEntry, time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	set, ok := m.byContract[contractID]
	if !ok || m.clock().Sub(set.at) >= supplyTTLMemoMaxAge {
		return nil, time.Time{}
	}
	return set.entries, set.at
}

// refreshDue reports a memo dated at old enough that its successor's full lookup should start now.
func (m *supplyTTLMemo) refreshDue(at time.Time) bool {
	return m.clock().Sub(at) >= supplyTTLMemoRefreshAge
}

// store records a fill's map, evicting an arbitrary other contract when full. A full map is dated at, its lookup's start, and
// never replaces a newer one. A partial map extends the memo dated at that it was read against, and is dropped when that memo
// has since been replaced or evicted, so no verdict is ever dated later than the full lookup that produced it.
func (m *supplyTTLMemo) store(contractID string, entries map[[32]byte]supplyTTLEntry, at time.Time, full bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.byContract == nil {
		m.byContract = make(map[string]supplyTTLMemoSet)
	}
	old, ok := m.byContract[contractID]
	switch {
	case !full && (!ok || !old.at.Equal(at)):
		return
	case full && ok && old.at.After(at):
		return
	case !ok && len(m.byContract) >= supplyTTLMemoMaxContracts:
		for k := range m.byContract {
			delete(m.byContract, k)
			break
		}
	}
	m.byContract[contractID] = supplyTTLMemoSet{at: at, entries: entries}
}

// detachedLookup runs a contract's full TTL lookup detached, on detachedTTLLookupTimeout once a slot admits it, so a lookup that
// outlasts the caller's fill deadline on a busy host still completes; lookup stores the memo itself, and only a complete lookup
// does. The caller waits on its own ctx. ran is true for the caller that started the lookup, which gets its result; a caller that
// joined its contract's queued or running lookup gets only its error and reads the memo after. No caller runs a full lookup of
// its own: with every queue place taken it gets errDetachedTTLLookupsFull and the reading is unread.
func (m *supplyTTLMemo) detachedLookup(
	ctx context.Context, contractID string, lookup func(context.Context) (map[string]uint32, error),
) (found map[string]uint32, ran bool, err error) {
	m.mu.Lock()
	fl, leader, err := m.startLocked(contractID, lookup) //nolint:contextcheck // intentional detach: the lookup runs on the reader's lifecycle; the caller waits on ctx
	m.mu.Unlock()
	if err != nil {
		return nil, false, err
	}
	select {
	case <-fl.done:
	case <-ctx.Done():
		return nil, leader, ctx.Err()
	}
	if !leader {
		return nil, false, fl.err
	}
	return fl.found, true, fl.err
}

// refresh starts the contract's full lookup detached, unless one is queued or running, and does not wait for it.
func (m *supplyTTLMemo) refresh(contractID string, lookup func(context.Context) (map[string]uint32, error)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, _, _ = m.startLocked(contractID, lookup)
}

// stop ends every detached lookup and refuses new ones; the reader's Close calls it.
func (m *supplyTTLMemo) stop() {
	m.mu.Lock()
	m.initLocked()
	m.mu.Unlock()
	m.end()
}

func (m *supplyTTLMemo) initLocked() {
	if m.flights == nil {
		m.flights = map[string]*ttlLookupFlight{}
		m.slots = make(chan struct{}, detachedTTLLookupSlots)
		m.life, m.end = context.WithCancel(context.Background())
	}
}

// startLocked joins the contract's lookup or queues a new one; the caller holds mu.
func (m *supplyTTLMemo) startLocked(
	contractID string, lookup func(context.Context) (map[string]uint32, error),
) (fl *ttlLookupFlight, leader bool, err error) {
	m.initLocked()
	if m.life.Err() != nil {
		return nil, false, errReaderClosed
	}
	if fl, ok := m.flights[contractID]; ok {
		return fl, false, nil
	}
	if len(m.flights) >= supplyTTLMemoMaxContracts {
		return nil, false, errDetachedTTLLookupsFull
	}
	fl = &ttlLookupFlight{done: make(chan struct{})}
	m.flights[contractID] = fl
	go m.runDetachedLookup(contractID, fl, lookup)
	return fl, true, nil
}

func (m *supplyTTLMemo) runDetachedLookup(contractID string, fl *ttlLookupFlight, lookup func(context.Context) (map[string]uint32, error)) {
	var start time.Time
	// Releases the queue place and the waiters from a defer, so a panic in lookup cannot wedge every later fill of the contract.
	defer func() {
		if rec := recover(); rec != nil {
			worker.Report(nil, "clickhouse-supply-ttl-detached-lookup", rec)
			fl.found, fl.err = nil, errDetachedTTLLookupPanicked
		}
		m.mu.Lock()
		delete(m.flights, contractID)
		m.mu.Unlock()
		logDetachedLookup(contractID, len(fl.found), start, fl.err)
		close(fl.done)
	}()
	select {
	case m.slots <- struct{}{}:
	case <-m.life.Done():
		fl.err = errReaderClosed
		return
	}
	defer func() { <-m.slots }()
	start = time.Now()
	ctx, cancel := context.WithTimeout(m.life, detachedTTLLookupTimeout)
	defer cancel()
	fl.found, fl.err = lookup(ctx)
}

// logDetachedLookup records each detached lookup, whose caller may have stopped waiting: about one per contract per memo age.
func logDetachedLookup(contractID string, keys int, start time.Time, err error) {
	var took int64
	if !start.IsZero() {
		took = time.Since(start).Milliseconds()
	}
	if err != nil {
		slog.Default().Warn("supply: detached contract storage TTL lookup failed",
			"contract_id", contractID, "took_ms", took, "err", err)
		return
	}
	slog.Default().Info("supply: detached contract storage TTL lookup completed",
		"contract_id", contractID, "keys", keys, "took_ms", took)
}
