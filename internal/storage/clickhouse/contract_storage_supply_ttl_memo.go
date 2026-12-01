package clickhouse

import (
	"sync"
	"time"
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
