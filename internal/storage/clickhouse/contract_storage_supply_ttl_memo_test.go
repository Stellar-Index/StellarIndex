package clickhouse

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"
)

// memoHarness drives one reader through a sequence of fills against a scripted lake and checks every fill
// against a fresh reader (which has no memo, so it is a full lookup at the same tip).
type memoHarness struct {
	t       *testing.T
	conn    *storageRowsConn
	r       *ExplorerReader
	lines   map[string]string // key -> "key\tentry" fixture line; absent key = removed entry
	ledgers map[string]uint32
	keys    []string
	inst    string
}

func newMemoHarness(t *testing.T) *memoHarness {
	t.Helper()
	h := &memoHarness{t: t, lines: map[string]string{}, ledgers: map[string]uint32{}}
	for _, l := range fixtureLines(caocxwnxStorageTSV) {
		k := strings.Split(l, "\t")[0]
		if isInstanceKeyB64(k) {
			h.inst = l
		}
	}
	for _, b := range foldFixture(t, caocxwnxContractID, caocxwnxStorageTSV).balances {
		h.keys = append(h.keys, b.keyB64)
	}
	for _, l := range fixtureLines(caocxwnxStorageTSV) {
		h.lines[strings.Split(l, "\t")[0]] = l
	}
	for _, k := range h.keys {
		h.ledgers[k] = 1_000
	}
	h.conn = &storageRowsConn{tip: 64_000_000, liveUntil: map[string]uint32{}}
	h.r = newExplorerReader(h.conn)
	return h
}

func (h *memoHarness) script() {
	var lines []string
	for k, l := range h.lines {
		if k == strings.Split(h.inst, "\t")[0] {
			continue
		}
		if led, ok := h.ledgers[k]; ok {
			cols := strings.Split(l, "\t")
			l = cols[0] + "\t" + cols[1] + "\t" + strconv.FormatUint(uint64(led), 10)
		}
		lines = append(lines, l)
	}
	h.conn.rows = &storageRows{lines: append(lines, h.inst)}
}

// fill runs the long-lived reader and a fresh one over the same lake state, requires equal readings, and
// returns the key count the long-lived reader's TTL lookups carried.
func (h *memoHarness) fill() int {
	h.t.Helper()
	h.conn.ttlLookups = nil
	h.script()
	got, err := h.r.ContractStorageSupply(context.Background(), caocxwnxContractID)
	if err != nil {
		h.t.Fatalf("incremental fill: %v", err)
	}
	looked := 0
	for _, n := range h.conn.ttlLookups {
		looked += n
	}
	h.script()
	want, err := newExplorerReader(h.conn).ContractStorageSupply(context.Background(), caocxwnxContractID)
	if err != nil {
		h.t.Fatalf("full fill: %v", err)
	}
	if got.Total.Cmp(want.Total) != 0 || got.BalanceEntries != want.BalanceEntries ||
		got.ArchivedEntries != want.ArchivedEntries || got.AsOfLedger != want.AsOfLedger ||
		(got.ArchivedTotal == nil) != (want.ArchivedTotal == nil) ||
		(got.ArchivedTotal != nil && got.ArchivedTotal.Cmp(want.ArchivedTotal) != 0) {
		h.t.Fatalf("incremental %+v differs from full lookup %+v", got, want)
	}
	return looked
}

func TestSupplyTTLMemoMatchesFullLookupAcrossFills(t *testing.T) {
	h := newMemoHarness(t)
	n := len(h.keys)
	if n < 5 {
		t.Fatalf("fixture has %d balances, want at least 5", n)
	}
	tip := h.conn.tip
	live, expired, noRow := h.keys[1], h.keys[2], h.keys[3]
	for _, k := range h.keys {
		h.conn.liveUntil[k] = tip + 100
	}
	h.conn.liveUntil[expired] = tip - 1
	delete(h.conn.liveUntil, noRow)

	if got := h.fill(); got != n {
		t.Fatalf("first fill looked up %d keys, want all %d", got, n)
	}
	// Steady state: live keys are skipped; the expired key and the key with no TTL row are asked again.
	if got := h.fill(); got != 2 {
		t.Fatalf("steady fill looked up %d keys, want 2", got)
	}
	// Extension of a live key needs no lookup.
	h.conn.liveUntil[live] = tip + 500
	if got := h.fill(); got != 2 {
		t.Fatalf("after extension looked up %d keys, want 2", got)
	}
	// Restore after expiry: the previously expired key is asked again and now reads live.
	h.conn.liveUntil[expired] = tip + 50
	if got := h.fill(); got != 2 {
		t.Fatalf("after restore looked up %d keys, want 2", got)
	}
	if got := h.fill(); got != 1 { // only the no-TTL-row key remains
		t.Fatalf("after restore settled looked up %d keys, want 1", got)
	}
	// Removed entry: nothing to look up for it, readings still match.
	removed := h.keys[0]
	delete(h.lines, removed)
	delete(h.ledgers, removed)
	h.fill()
	// Recreated entry with a LOWER live_until than before: its ledger_seq moved, so it is asked again.
	h.lines[removed] = fixtureLineFor(t, removed)
	h.ledgers[removed] = 2_000
	h.conn.liveUntil[removed] = tip - 10
	if got := h.fill(); got != 2 { // the recreated key plus the no-TTL-row key
		t.Fatalf("recreated entry: looked up %d keys, want 2", got)
	}
	// The tip advances past live_until: every key that is no longer provably live is asked again.
	// Remembered values are tip+100 (three keys, one of them since extended), tip+50 (restored key) and none for the recreated and
	// no-TTL-row keys, so at tip+60 exactly the restored key (now lapsed) and those two are asked again.
	h.conn.tip = tip + 60
	if got := h.fill(); got != 3 {
		t.Fatalf("after tip advance looked up %d keys, want 3", got)
	}
}

func fixtureLineFor(t *testing.T, key string) string {
	t.Helper()
	for _, l := range fixtureLines(caocxwnxStorageTSV) {
		if strings.Split(l, "\t")[0] == key {
			return l
		}
	}
	t.Fatalf("no fixture line for %s", key)
	return ""
}

func TestSupplyTTLMemoFailedFillKeepsLastGoodMap(t *testing.T) {
	h := newMemoHarness(t)
	n := len(h.keys)
	for _, k := range h.keys {
		h.conn.liveUntil[k] = h.conn.tip + 100
	}
	h.fill()

	h.conn.tip += 10
	h.ledgers[h.keys[0]] = 5_000 // forces one lookup
	h.conn.ttlErr = errors.New("deadline")
	h.script()
	if _, err := h.r.ContractStorageSupply(context.Background(), caocxwnxContractID); err == nil {
		t.Fatal("fill succeeded despite a failing TTL lookup")
	}
	h.conn.ttlErr = nil
	if got := h.fill(); got != 1 {
		t.Fatalf("after a failed fill looked up %d keys, want 1 (map must survive the failure, n=%d)", got, n)
	}
}

func TestSupplyTTLMemoExpiresToFullLookup(t *testing.T) {
	h := newMemoHarness(t)
	n := len(h.keys)
	for _, k := range h.keys {
		h.conn.liveUntil[k] = h.conn.tip + 100
	}
	clock := time.Unix(1_000_000, 0)
	h.r.supplyTTL.now = func() time.Time { return clock }
	h.fill()
	if got := h.fill(); got != 0 {
		t.Fatalf("steady fill looked up %d keys, want 0", got)
	}
	clock = clock.Add(supplyTTLMemoMaxAge + time.Second)
	if got := h.fill(); got != n {
		t.Fatalf("aged map looked up %d keys, want a full lookup of %d", got, n)
	}
}

func TestSupplyTTLMemoIsBoundedPerContract(t *testing.T) {
	var m supplyTTLMemo
	for i := range supplyTTLMemoMaxContracts + 10 {
		m.store(strconv.Itoa(i), map[[32]byte]supplyTTLEntry{{1}: {liveUntil: 1}})
	}
	if len(m.byContract) > supplyTTLMemoMaxContracts {
		t.Fatalf("memo holds %d contracts, cap %d", len(m.byContract), supplyTTLMemoMaxContracts)
	}
}
