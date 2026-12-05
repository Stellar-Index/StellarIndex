package clickhouse

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/ext"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
)

// Soroban archives a contract_data entry once its TTL lapses, but the lake keeps its last value
// forever, so "newest contract_data row" cannot tell live from archived; the pool-state readers
// need that to drop or mark archived state (SAC balances keep archived entries served by policy). The signal is the companion TTL
// entry's `liveUntilLedgerSeq`, extracted at ingest into the slim `stellar.ttl_live_until`
// projection (ReplacingMergeTree(version)). Scanning ledger_entries_current for ttl rows (wide
// entry_xdr) OOMs, so there is no fallback: a missing projection gives
// [errTTLLiveUntilTableMissing].

// ttlKeyHashOffset/Len locate the 32-byte key hash in a decoded TTL LedgerKey: a 4-byte
// LedgerEntryType discriminant (TTL = 9) then sha256 of the governed LedgerKey.
const (
	ttlKeyHashOffset = 4
	ttlKeyHashLen    = 32
	ttlLedgerKeyLen  = ttlKeyHashOffset + ttlKeyHashLen
)

// ttlEntryLen is the decoded size of a TTL LedgerEntry: lastModifiedLedgerSeq (4) | data.type (4) | keyHash (32) | liveUntilLedgerSeq (4)
// | ext.v (4) = 48, so liveUntilLedgerSeq starts at byte 40. The SQL DDL (tier1_schema.sql, ttl_live_until.sql) is guarded on these exact
// lengths so an unrecognised shape is [TTLUnknown] (entry kept), never misread as archived. ttl_liveness_test.go asserts both files.
const (
	ttlEntryLen         = 48
	ttlLiveUntilOffset0 = 40
)

// errTTLLiveUntilTableMissing means the slim projection is not provisioned. Refusing loudly is deliberate: degrading every key to
// TTLUnknown would make the archived-balance filter a silent no-op.
var errTTLLiveUntilTableMissing = errors.New(
	"clickhouse: stellar.ttl_live_until does not exist — apply deploy/clickhouse/ttl_live_until.sql " +
		"(table + materialized view, then its Step-2 windowed backfill) before running TTL-liveness reads; " +
		"there is no scan fallback")

// TTLKeyHash returns the TTL key hash for a base64 LedgerKey: sha256 over the decoded key bytes, as stellar-core derives LedgerKeyTtl.keyHash.
func TTLKeyHash(keyXDR string) (string, error) {
	sum, err := ttlKeyHashRaw(keyXDR)
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(sum[:]), nil
}

func ttlKeyHashRaw(keyXDR string) ([32]byte, error) {
	raw, err := base64.StdEncoding.DecodeString(keyXDR)
	if err != nil {
		return [32]byte{}, fmt.Errorf("clickhouse: TTLKeyHash: decode key_xdr: %w", err)
	}
	return sha256.Sum256(raw), nil
}

// TTLLiveness is the verdict for one entry key.
type TTLLiveness int

const (
	// TTLUnknown: no TTL entry found, or its wire shape was unrecognised. Callers must keep
	// the entry. Classic entries (no TTL) land here.
	TTLUnknown TTLLiveness = iota
	// TTLLive — liveUntilLedgerSeq is at or beyond the reference ledger.
	TTLLive
	// TTLArchived: liveUntilLedgerSeq has lapsed; the entry keeps its last-known value, which
	// no call can change until a restore, and callers must not report it as live.
	TTLArchived
)

// ClassifyTTLLiveness resolves whether each base64 LedgerKey is live as of asOfLedger via a primary-key lookup of stellar.ttl_live_until; keys with no TTL row are TTLUnknown and callers KEEP them (an over-drop understates supply).
func ClassifyTTLLiveness(ctx context.Context, conn driver.Conn, keyXDRs []string, asOfLedger uint32) (map[string]TTLLiveness, error) {
	liveUntil, err := resolveTTLLiveUntil(ctx, conn, keyXDRs)
	if err != nil {
		return nil, err
	}
	out := make(map[string]TTLLiveness, len(keyXDRs))
	for _, k := range keyXDRs {
		out[k] = TTLVerdictAt(liveUntil[k], asOfLedger)
	}
	return out, nil
}

// TTLVerdictAt is the shared liveness rule: live through liveUntilLedgerSeq inclusive, archived after; a zero live_until is UNKNOWN, never a guessed archival.
func TTLVerdictAt(liveUntil, asOfLedger uint32) TTLLiveness {
	switch {
	case liveUntil == 0:
		return TTLUnknown
	case liveUntil < asOfLedger:
		return TTLArchived
	default:
		return TTLLive
	}
}

// resolveTTLLiveUntil returns the latest parsed liveUntilLedgerSeq for each base64 LedgerKey in keyXDRs that has a nonzero TTL row; keys
// with no row, a zero row, or an undecodable key are absent.
func resolveTTLLiveUntil(ctx context.Context, conn driver.Conn, keyXDRs []string) (map[string]uint32, error) {
	if len(keyXDRs) == 0 {
		return map[string]uint32{}, nil
	}
	if err := ensureTTLLiveUntilTable(ctx, conn); err != nil {
		return nil, err
	}
	out, err := ttlLiveUntilBatch(ctx, conn, keyXDRs)
	if err != nil {
		return nil, fmt.Errorf("clickhouse: ClassifyTTLLiveness: %w", err)
	}
	return out, nil
}

// ensureTTLLiveUntilTable probes for the projection and refuses with a deploy-pointing error
// when absent; one metadata query per ClassifyTTLLiveness call.
func ensureTTLLiveUntilTable(ctx context.Context, conn driver.Conn) error {
	var exists uint8
	if err := conn.QueryRow(ctx, "EXISTS TABLE stellar.ttl_live_until").Scan(&exists); err != nil {
		return fmt.Errorf("clickhouse: ClassifyTTLLiveness: probe stellar.ttl_live_until: %w", err)
	}
	if exists == 0 {
		return errTTLLiveUntilTableMissing
	}
	return nil
}

// ttlLivenessQuery is the one lookup for every key. The toFixedString cast is load-bearing: a String set never matches a
// FixedString(32) key whose hash ends in 0x00 (about 1 in 256), which would read as no TTL row. The hashes travel as the
// ttlHashesTable external table, not in the query text: with the list inlined the server aggregates every row of every granule it
// reads before filtering (6.6 GiB for 20,000 keys, over the pin below; 91 MiB from a table), and max_query_size never caps the key
// count. The IN subquery still drives a primary-key (key_hash) read, each granule at most once. argMax(live_until, version) keeps
// the latest TTL state per key (version = (ledger_seq<<32) | intra_ledger_seq), correct over un-merged duplicates without FINAL.
// The SETTINGS pins are guard rails: unpinned max_threads fans a read out far beyond its cost, so a layout shift fails loudly.
const ttlLivenessQuery = `
	SELECT lower(hex(key_hash)) AS key_hash_hex,
	       argMax(live_until, version) AS live_until
	FROM stellar.ttl_live_until
	WHERE key_hash IN (SELECT toFixedString(unhex(h), 32) FROM ttl_key_hashes)
	GROUP BY key_hash
	SETTINGS max_threads = 4,
	         max_memory_usage = 8000000000`

// ttlHashesTable is the external table ttlLivenessQuery names.
const ttlHashesTable = "ttl_key_hashes"

// ttlHashesKey carries the hashes beside the external table, which a test double cannot read back from the driver's context.
type ttlHashesKey struct{}

// ttlHashesExternalTable is hashes as the one-column table ttlLivenessQuery reads.
func ttlHashesExternalTable(hashes []string) (*ext.Table, error) {
	tbl, err := ext.NewTable(ttlHashesTable, ext.Column("h", "String"))
	if err != nil {
		return nil, fmt.Errorf("build %s external table: %w", ttlHashesTable, err)
	}
	for _, h := range hashes {
		if err := tbl.Append(h); err != nil {
			return nil, fmt.Errorf("append %s row: %w", ttlHashesTable, err)
		}
	}
	return tbl, nil
}

// withTTLHashes attaches hashes as the ttlHashesTable external table.
func withTTLHashes(ctx context.Context, hashes []string) (context.Context, error) {
	tbl, err := ttlHashesExternalTable(hashes)
	if err != nil {
		return nil, err
	}
	return clickhouse.Context(context.WithValue(ctx, ttlHashesKey{}, hashes), clickhouse.WithExternalTable(tbl)), nil
}

// ttlLiveUntilBatch returns the newest non-zero live_until in stellar.ttl_live_until per key
// in one query; keys with no row, an undecodable key, or a stored 0 are absent.
func ttlLiveUntilBatch(ctx context.Context, conn driver.Conn, keyXDRs []string) (map[string]uint32, error) {
	// hash -> the key(s) it governs; the same key may appear twice in the input.
	byHash := make(map[string][]string, len(keyXDRs))
	hashes := make([]string, 0, len(keyXDRs))
	for _, k := range keyXDRs {
		h, err := TTLKeyHash(k)
		if err != nil {
			// An undecodable key cannot be proven archived: leave it unresolved (TTLUnknown).
			continue
		}
		if _, seen := byHash[h]; !seen {
			hashes = append(hashes, h)
		}
		byHash[h] = append(byHash[h], k)
	}
	out := make(map[string]uint32, len(keyXDRs))
	if len(hashes) == 0 {
		return out, nil
	}

	qctx, err := withTTLHashes(ctx, hashes)
	if err != nil {
		return nil, err
	}
	rows, err := conn.Query(qctx, ttlLivenessQuery)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var (
			keyHash   string
			liveUntil uint32
		)
		if err := rows.Scan(&keyHash, &liveUntil); err != nil {
			return nil, fmt.Errorf("scan: %w", err)
		}
		// The MV's length guards mean 0 cannot come from misparsing, and a stored 0 still
		// proves nothing: UNKNOWN over a guess.
		if liveUntil == 0 {
			continue
		}
		for _, k := range byHash[strings.ToLower(keyHash)] {
			out[k] = liveUntil
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("stream: %w", err)
	}
	return out, nil
}
