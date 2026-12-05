package clickhouse

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
)

// TestTTLKeyHashMatchesCoreDerivation pins stellar-core's LedgerKeyTtl.keyHash: sha256 over the DECODED
// LedgerKey bytes. Hashing the base64 text fails silently: every lookup misses, every entry comes back
// TTLUnknown, and the filter degrades to a no-op that looks like "nothing archived".
func TestTTLKeyHashMatchesCoreDerivation(t *testing.T) {
	raw := []byte{0x00, 0x00, 0x00, 0x06, 0xDE, 0xAD, 0xBE, 0xEF}
	keyXDR := base64.StdEncoding.EncodeToString(raw)

	got, err := TTLKeyHash(keyXDR)
	if err != nil {
		t.Fatalf("TTLKeyHash: %v", err)
	}
	want := sha256.Sum256(raw)
	if got != hex.EncodeToString(want[:]) {
		t.Errorf("TTLKeyHash = %s, want %s (sha256 of the DECODED key)", got, hex.EncodeToString(want[:]))
	}

	// Guard the specific wrong answer: hashing the base64 text.
	overText := sha256.Sum256([]byte(keyXDR))
	if got == hex.EncodeToString(overText[:]) {
		t.Error("TTLKeyHash hashed the base64 TEXT, not the decoded bytes")
	}
}

func TestTTLKeyHashRejectsUndecodableKey(t *testing.T) {
	if _, err := TTLKeyHash("not!valid!base64"); err == nil {
		t.Error("TTLKeyHash accepted an undecodable key; callers rely on the error to leave it TTLUnknown (kept)")
	}
}

// ttlDDLFiles returns the canonical schema and the operator migration artifact carrying the TTL extraction.
// Both must match the Go layout constants; a drifted offset silently corrupts the projection at ingest.
func ttlDDLFiles(t *testing.T) map[string]string {
	t.Helper()
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	root := filepath.Join(filepath.Dir(thisFile), "..", "..", "..")
	out := make(map[string]string, 2)
	for _, rel := range []string{
		filepath.Join("deploy", "clickhouse", "tier1_schema.sql"),
		filepath.Join("deploy", "clickhouse", "ttl_live_until.sql"),
	} {
		raw, err := os.ReadFile(filepath.Join(root, rel))
		if err != nil {
			t.Fatalf("read DDL %s: %v", rel, err)
		}
		out[rel] = string(raw)
	}
	return out
}

// TestTTLLiveUntilDDLIsShapeGuarded: the MV must insert only rows with exact 36/48-byte key/entry lengths, so
// a layout change yields no row rather than a garbage liveUntil that deletes live balances. It must also use
// tryBase64Decode, since a decode throw inside the MV would fail the source INSERT and block ingest.
func TestTTLLiveUntilDDLIsShapeGuarded(t *testing.T) {
	wantExprs := []string{
		// live_until: 4 bytes at decoded offset 40 (0-indexed) = 41
		// (ClickHouse substring is 1-indexed), reversed for big-endian XDR
		// vs little-endian reinterpretAsUInt32.
		fmt.Sprintf("reinterpretAsUInt32(reverse(substring(tryBase64Decode(entry_xdr), %d, 4)))", ttlLiveUntilOffset0+1),
		// key_hash: the sha256(LedgerKey) bytes after the 4-byte type
		// discriminant, 1-indexed.
		fmt.Sprintf("substring(tryBase64Decode(key_xdr), %d, %d)", ttlKeyHashOffset+1, ttlKeyHashLen),
		// The exact-length fail-open guards.
		fmt.Sprintf("length(tryBase64Decode(key_xdr)) = %d", ttlLedgerKeyLen),
		fmt.Sprintf("length(tryBase64Decode(entry_xdr)) = %d", ttlEntryLen),
		// The composite ReplacingMergeTree version (same as
		// ledger_entries_current).
		"bitShiftLeft(toUInt64(ledger_seq), 32) + intra_ledger_seq",
		// Source filter.
		"entry_type = 'ttl'",
	}
	for rel, ddl := range ttlDDLFiles(t) {
		for _, expr := range wantExprs {
			if !strings.Contains(ddl, expr) {
				t.Errorf("%s: missing extraction expression %q", rel, expr)
			}
		}
		// The throwing decode must not appear anywhere in the TTL MV files'
		// executable extraction. tier1_schema.sql legitimately never uses
		// base64Decode; the artifact must not reintroduce it either.
		if rel == "deploy/clickhouse/ttl_live_until.sql" {
			for _, line := range strings.Split(ddl, "\n") {
				if strings.HasPrefix(strings.TrimSpace(line), "--") {
					continue // runbook/verify examples in comments may differ
				}
				if strings.Contains(line, "base64Decode(") && !strings.Contains(line, "tryBase64Decode(") {
					t.Errorf("%s: executable DDL uses throwing base64Decode: %q", rel, line)
				}
			}
		}
	}
}

// TestTTLEntryLayoutConstants documents the wire layout behind the offsets: TTL LedgerKey is 36 bytes
// (type 4 + keyHash 32); TTL LedgerEntry is 48 (lastModified 4, type 4, keyHash 32, liveUntil 4, ext 4).
func TestTTLEntryLayoutConstants(t *testing.T) {
	if ttlLedgerKeyLen != 36 {
		t.Errorf("ttlLedgerKeyLen = %d, want 36", ttlLedgerKeyLen)
	}
	if ttlEntryLen != 48 {
		t.Errorf("ttlEntryLen = %d, want 48", ttlEntryLen)
	}
	if ttlLiveUntilOffset0+4+4 != ttlEntryLen {
		t.Errorf("liveUntil offset %d + 4 + ext 4 != entry length %d", ttlLiveUntilOffset0, ttlEntryLen)
	}
	if ttlKeyHashOffset+ttlKeyHashLen != ttlLedgerKeyLen {
		t.Errorf("key hash offset %d + len %d != key length %d", ttlKeyHashOffset, ttlKeyHashLen, ttlLedgerKeyLen)
	}
}

// TestTTLLivenessQueryIsSlimLookup pins the query shape: a bounded primary-key lookup over the
// slim projection, latest state via argMax(live_until, version), thread/memory guard rails kept,
// and no scan of ledger_entries_current or per-row entry_xdr decode (that design OOM'd).
func TestTTLLivenessQueryIsSlimLookup(t *testing.T) {
	q := ttlLivenessQuery

	for _, want := range []string{
		"FROM stellar.ttl_live_until",
		"argMax(live_until, version)",
		"key_hash IN (SELECT toFixedString(unhex(h), 32) FROM ttl_key_hashes)",
		"GROUP BY key_hash",
		"max_threads = 4",
		"max_memory_usage = 8000000000",
	} {
		if !strings.Contains(q, want) {
			t.Errorf("batch query missing %q:\n%s", want, q)
		}
	}
	// An inlined key list ({hashes:Array(String)}, arrayJoin) makes the server aggregate every row it reads: 6.6 GiB at 20,000 keys.
	for _, banned := range []string{"ledger_entries_current", "entry_xdr", "base64Decode", "arrayJoin", "{hashes"} {
		if strings.Contains(q, banned) {
			t.Errorf("batch query resurrects the deleted scan path (%q):\n%s", banned, q)
		}
	}
}

// The fakes read the hashes from the context, not the table the server receives, so this pins the table itself: the name and
// column the query reads, and every hash in order.
func TestTTLHashesExternalTableCarriesEveryHash(t *testing.T) {
	hashes := make([]string, 0, 3_000)
	for i := range 3_000 {
		h, err := TTLKeyHash(base64.StdEncoding.EncodeToString([]byte(fmt.Sprintf("ext-table-%d", i))))
		if err != nil {
			t.Fatal(err)
		}
		hashes = append(hashes, h)
	}
	tbl, err := ttlHashesExternalTable(hashes)
	if err != nil {
		t.Fatal(err)
	}
	if tbl.Name() != "ttl_key_hashes" || tbl.Structure() != "h String" {
		t.Fatalf("table %q (%s), want ttl_key_hashes (h String)", tbl.Name(), tbl.Structure())
	}
	if !strings.Contains(ttlLivenessQuery, "unhex(h), 32) FROM "+tbl.Name()+")") {
		t.Errorf("query does not read column h of %s:\n%s", tbl.Name(), ttlLivenessQuery)
	}
	block := tbl.Block()
	if len(block.Columns) != 1 || block.Rows() != len(hashes) {
		t.Fatalf("%d column(s) and %d row(s), want 1 and %d", len(block.Columns), block.Rows(), len(hashes))
	}
	zeroTail := 0
	for i, want := range hashes {
		if got := block.Columns[0].Row(i, false); got != want {
			t.Fatalf("row %d = %v, want %s", i, got, want)
		}
		if strings.HasSuffix(want, "00") {
			zeroTail++
		}
	}
	// A hash ending in a zero byte is the case the query's FixedString cast exists for; it must reach the table as all 64 hex
	// characters. The integration suite checks the server matches it.
	if zeroTail == 0 {
		t.Fatal("no fixture hash ends in 0x00; the set no longer covers the padded-key case")
	}
}

// ttlCountingConn serves ttl_live_until lookups from a map and counts the round trips.
type ttlCountingConn struct {
	driver.Conn
	byHash  map[string]uint32
	queries int
	probes  int
}

func (c *ttlCountingConn) QueryRow(context.Context, string, ...any) driver.Row {
	c.probes++
	return scalarRow{v: uint8(1)}
}

func (c *ttlCountingConn) Query(ctx context.Context, _ string, args ...any) (driver.Rows, error) {
	c.queries++
	out := &ttlRows{}
	for _, h := range ttlHashesArg(ctx, args) {
		if lu, ok := c.byHash[h]; ok {
			out.hashes = append(out.hashes, h)
			out.liveUntil = append(out.liveUntil, lu)
		}
	}
	return out, nil
}

// ttlFixture builds n governed keys cycling live, expired, boundary (live_until == asOf) and no-TTL-row,
// plus a stored zero, and returns the keys with the verdict each must get.
func ttlFixture(n int, asOf uint32) (*ttlCountingConn, []string, map[string]TTLLiveness) {
	conn := &ttlCountingConn{byHash: map[string]uint32{}}
	want := map[string]TTLLiveness{}
	keys := make([]string, 0, n)
	for i := range n {
		k := base64.StdEncoding.EncodeToString([]byte(fmt.Sprintf("ttl-fixture-%d", i)))
		keys = append(keys, k)
		h, _ := TTLKeyHash(k)
		switch i % 5 {
		case 0:
			conn.byHash[h], want[k] = asOf+10, TTLLive
		case 1:
			conn.byHash[h], want[k] = asOf-1, TTLArchived
		case 2:
			conn.byHash[h], want[k] = asOf, TTLLive
		case 3:
			want[k] = TTLUnknown
		default:
			conn.byHash[h], want[k] = 0, TTLUnknown
		}
	}
	return conn, keys, want
}

// TestClassifyTTLLivenessOneLookupForAnyKeyCount pins the round-trip count: one existence probe and one
// lookup however many keys, so a 25k-entry contract is not 17 serial reads against one shared deadline.
func TestClassifyTTLLivenessOneLookupForAnyKeyCount(t *testing.T) {
	const asOf = uint32(1_000)
	for _, n := range []int{1, 1_501, 4_000, 25_000} {
		conn, keys, want := ttlFixture(n, asOf)
		keys = append(keys, keys[0], "not!valid!base64") // duplicate and undecodable inputs
		want["not!valid!base64"] = TTLUnknown
		got, err := ClassifyTTLLiveness(context.Background(), conn, keys, asOf)
		if err != nil {
			t.Fatalf("n=%d: %v", n, err)
		}
		if conn.queries != 1 || conn.probes != 1 {
			t.Errorf("n=%d: %d lookups and %d probes, want 1 and 1", n, conn.queries, conn.probes)
		}
		if len(got) != len(want) {
			t.Fatalf("n=%d: %d verdicts, want %d", n, len(got), len(want))
		}
		for k, w := range want {
			if got[k] != w {
				t.Fatalf("n=%d: verdict[%s] = %v, want %v", n, k, got[k], w)
			}
		}
	}
}

// TestTTLMissingTableErrorNamesTheArtifact pins fail-loud behaviour: an unprovisioned deployment gets an
// error naming what to apply, not a silent all-UNKNOWN result that reads as "nothing was archived".
func TestTTLMissingTableErrorNamesTheArtifact(t *testing.T) {
	msg := errTTLLiveUntilTableMissing.Error()
	if !strings.Contains(msg, "deploy/clickhouse/ttl_live_until.sql") {
		t.Errorf("missing-table error does not name the DDL artifact: %q", msg)
	}
	if !strings.Contains(msg, "stellar.ttl_live_until") {
		t.Errorf("missing-table error does not name the table: %q", msg)
	}
}

// TestTTLVerdictAt pins the one liveness rule every TTL reader shares: live
// through live_until inclusive, archived after, and a zero never archives.
func TestTTLVerdictAt(t *testing.T) {
	cases := []struct {
		liveUntil, asOf uint32
		want            TTLLiveness
	}{
		{0, 64_000_000, TTLUnknown},
		{54_400_000, 64_277_149, TTLArchived},
		{64_277_148, 64_277_149, TTLArchived},
		{64_277_149, 64_277_149, TTLLive},
		{70_000_000, 64_277_149, TTLLive},
	}
	for _, tc := range cases {
		if got := TTLVerdictAt(tc.liveUntil, tc.asOf); got != tc.want {
			t.Errorf("TTLVerdictAt(%d, %d) = %d, want %d", tc.liveUntil, tc.asOf, got, tc.want)
		}
	}
}
