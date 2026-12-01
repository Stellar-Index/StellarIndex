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
	// supplyTTLMemoMaxAge is counted from the last FULL lookup, so no verdict is more than this old: a TTL row that lagged its entry
	// row at one fill is corrected by the next full lookup.
	supplyTTLMemoMaxAge = time.Hour
	// supplyTTLMemoMaxContracts bounds memory: a contract holds at most maxContractStorageBalanceEntries (25,000) entries at about
	// 100 bytes each (32-byte hash key + 8 bytes of value + map overhead), 2.5 MB, so the memo is at most ~80 MB.
	supplyTTLMemoMaxContracts = 32
)

// supplyTTLEntry is what the last successful fill learned about one live key.
type supplyTTLEntry struct {
	liveUntil uint32
	ledger    uint32 // the contract-data entry's ledger_seq when liveUntil was read
}

// supplyTTLMemo keeps, per contract, the live_until of every key that was provably live at its last successful fill.
type supplyTTLMemo struct {
	mu         sync.Mutex
	now        func() time.Time // nil means time.Now
	byContract map[string]supplyTTLMemoSet
	// cold is the one detached full lookup in flight ([supplyTTLMemo.coldLookup]); coldID is its contract.
	cold   *coldTTLFlight
	coldID string
}

// coldTTLLookupTimeout bounds a detached full lookup: the TTL-verdict refresh's bound over the same table, minutes under load.
const coldTTLLookupTimeout = ttlVerdictRefreshTimeout

// coldTTLFlight is one detached full TTL lookup. found and err are readable only after done closes.
type coldTTLFlight struct {
	done  chan struct{}
	found map[string]uint32
	err   error
}

var errColdTTLLookupPanicked = errors.New("clickhouse: detached contract storage TTL lookup panicked")

// coldLookup runs a full TTL lookup for a contract with no memo on a detached deadline of coldTTLLookupTimeout, so a lookup that
// outlasts the caller's fill deadline on a busy host still completes once; lookup stores the memo itself, and only a complete
// lookup does. The caller waits on its own ctx. ran is true for the caller that started the lookup, which gets its result. A
// caller joining its contract's lookup gets only its error and reads the memo after. While another contract's lookup holds the
// one slot, ran is false with no error and the caller looks up under its own deadline as before, so no fill ever waits on
// another contract's lookup and at most one detached lookup runs.
func (m *supplyTTLMemo) coldLookup(
	ctx context.Context, contractID string, lookup func(context.Context) (map[string]uint32, error),
) (found map[string]uint32, ran bool, err error) {
	m.mu.Lock()
	fl, leader := m.cold, false
	switch {
	case fl != nil && m.coldID != contractID:
		m.mu.Unlock()
		return nil, false, nil
	case fl == nil:
		fl, leader = &coldTTLFlight{done: make(chan struct{})}, true
		m.cold, m.coldID = fl, contractID
		go m.runColdLookup(context.WithoutCancel(ctx), fl, lookup)
	}
	m.mu.Unlock()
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

func (m *supplyTTLMemo) runColdLookup(ctx context.Context, fl *coldTTLFlight, lookup func(context.Context) (map[string]uint32, error)) {
	start := time.Now()
	// Releases the slot and the waiters from a defer, so a panic in lookup cannot wedge every later cold fill.
	defer func() {
		if rec := recover(); rec != nil {
			worker.Report(nil, "clickhouse-supply-ttl-cold-lookup", rec)
			fl.found, fl.err = nil, errColdTTLLookupPanicked
		}
		m.mu.Lock()
		id := m.coldID
		m.cold, m.coldID = nil, ""
		m.mu.Unlock()
		logColdLookup(id, len(fl.found), time.Since(start), fl.err)
		close(fl.done)
	}()
	lctx, cancel := context.WithTimeout(ctx, coldTTLLookupTimeout)
	defer cancel()
	fl.found, fl.err = lookup(lctx)
}

// logColdLookup records each detached lookup, whose caller may have stopped waiting: at most one per contract per memo age.
func logColdLookup(contractID string, keys int, took time.Duration, err error) {
	if err != nil {
		slog.Default().Warn("supply: detached contract storage TTL lookup failed",
			"contract_id", contractID, "took_ms", took.Milliseconds(), "err", err)
		return
	}
	slog.Default().Info("supply: detached contract storage TTL lookup completed",
		"contract_id", contractID, "keys", keys, "took_ms", took.Milliseconds())
}

type supplyTTLMemoSet struct {
	at      time.Time
	entries map[[32]byte]supplyTTLEntry
}

func (m *supplyTTLMemo) clock() time.Time {
	if m.now != nil {
		return m.now()
	}
	return time.Now()
}

// get returns the contract's last good map, or nil when absent or older than supplyTTLMemoMaxAge. Callers only read it.
func (m *supplyTTLMemo) get(contractID string) map[[32]byte]supplyTTLEntry {
	m.mu.Lock()
	defer m.mu.Unlock()
	set, ok := m.byContract[contractID]
	if !ok || m.clock().Sub(set.at) >= supplyTTLMemoMaxAge {
		return nil
	}
	return set.entries
}

// store replaces the contract's map after a successful fill, evicting an arbitrary other contract when full. Only a fill that looked
// up every key (full) renews the age, so no verdict is ever more than supplyTTLMemoMaxAge from a full lookup.
func (m *supplyTTLMemo) store(contractID string, entries map[[32]byte]supplyTTLEntry, full bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.byContract == nil {
		m.byContract = make(map[string]supplyTTLMemoSet)
	}
	at := m.clock()
	if old, ok := m.byContract[contractID]; ok {
		if !full {
			at = old.at
		}
	} else if !full {
		return // evicted mid-fill: nothing dates this partial map from a full lookup
	} else if len(m.byContract) >= supplyTTLMemoMaxContracts {
		for k := range m.byContract {
			delete(m.byContract, k)
			break
		}
	}
	m.byContract[contractID] = supplyTTLMemoSet{at: at, entries: entries}
}
