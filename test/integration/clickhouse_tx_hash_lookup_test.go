//go:build integration

package integration_test

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	chstore "github.com/Stellar-Index/StellarIndex/internal/storage/clickhouse"
)

// Batches larger than one query's chunk, over 440k indexed hashes: both batch readers answer exactly what the base table holds, and
// read by primary key. A lookup that ignores the key gives the same answer here and reads every row in production.
func TestClickHouseTxHashLookupBatchesByPrimaryKey(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	addr := clickhouseAddr(t)
	conn := dialClickHouse(t, ctx, "stellar")
	clean := func(ctx context.Context) {
		for _, q := range []string{`ALTER TABLE stellar.transactions DROP PARTITION 172`, `TRUNCATE TABLE stellar.tx_hash_lookup`, `TRUNCATE TABLE stellar.tx_hash_lookup_coverage`} {
			if err := conn.Exec(ctx, q); err != nil {
				t.Errorf("%s: %v", q, err)
			}
		}
	}
	clean(ctx)
	t.Cleanup(func() { clean(context.WithoutCancel(ctx)) })

	if err := conn.Exec(ctx, `INSERT INTO stellar.transactions (ledger_seq, close_time, tx_hash, tx_index, source_account, inner_tx_hash)
		SELECT toUInt32(172000000 + intDiv(number, 200)), toDateTime('2027-06-01 00:00:00', 'UTC'), lower(hex(SHA256(toString(number)))),
			toUInt32(number % 200), 'GTXLOOKUP', if(number % 10 = 0, lower(hex(SHA256(concat('inner', toString(number))))), '')
		FROM numbers(400000)`); err != nil {
		t.Fatalf("seed: %v", err)
	}

	// Every 400th transaction by both its hashes: 1,000 outer and 1,000 inner.
	rows, err := conn.Query(ctx, `SELECT h, ledger_seq, tx_index FROM stellar.transactions
		ARRAY JOIN [tx_hash, inner_tx_hash] AS h WHERE ledger_seq >= 172000000 AND ledger_seq < 173000000 AND h != ''
			AND ((ledger_seq - 172000000) * 200 + tx_index) % 400 = 0`)
	if err != nil {
		t.Fatalf("read base rows: %v", err)
	}
	defer func() { _ = rows.Close() }()
	wantIndex, wantLedger := map[string]uint32{}, map[string][]chstore.TxLedgerIndex{}
	batch := []string{strings.Repeat("0", 64)}
	for rows.Next() {
		var h string
		var at chstore.TxLedgerIndex
		if err := rows.Scan(&h, &at.Ledger, &at.TxIndex); err != nil {
			t.Fatal(err)
		}
		wantIndex[h], wantLedger[h] = at.TxIndex, []chstore.TxLedgerIndex{at}
		batch = append(batch, h)
	}
	if err := rows.Err(); err != nil || len(wantIndex) != 2_000 {
		t.Fatalf("base rows = %d (err %v), want 2000", len(wantIndex), err)
	}

	r, err := chstore.NewTxIndexReader(ctx, addr)
	if err != nil {
		t.Fatalf("reader: %v", err)
	}
	t.Cleanup(func() { _ = r.Close() })
	if got, err := r.TxIndexes(ctx, batch); err != nil || !reflect.DeepEqual(got, wantIndex) {
		t.Fatalf("TxIndexes: %d hashes (err %v), want the base table's %d", len(got), err, len(wantIndex))
	}
	if got, err := r.TxLedgerIndexes(ctx, batch); err != nil || !reflect.DeepEqual(got, wantLedger) {
		t.Fatalf("TxLedgerIndexes: %d hashes (err %v), want the base table's %d", len(got), err, len(wantLedger))
	}

	var total uint64
	if err := conn.QueryRow(ctx, `SELECT sum(rows) FROM system.parts WHERE database = 'stellar' AND table = 'tx_hash_lookup' AND active`).Scan(&total); err != nil {
		t.Fatal(err)
	}
	if ok, err := r.Covered(ctx); err != nil || ok {
		t.Fatalf("Covered before any full fill = %v (err %v), want false", ok, err)
	}
	if err := chstore.MarkTxHashIndexCovered(ctx, addr, 2, 172_002_000); err != nil {
		t.Fatal(err)
	}
	if ok, err := r.Covered(ctx); err != nil || !ok {
		t.Fatalf("Covered after the marker = %v (err %v), want true", ok, err)
	}
	er, err := chstore.NewExplorerReader(ctx, addr)
	if err != nil {
		t.Fatalf("explorer reader: %v", err)
	}
	t.Cleanup(func() { _ = er.Close() })
	// The first call settles the availability probes. The measured one asks for another hash: the server remembers which granules hold
	// no match for a condition, so a repeat reads nothing however the lookup is written.
	absent := strings.Repeat("8", 64)
	if _, found, err := er.TransactionByHash(ctx, strings.Repeat("7", 64)); err != nil || found {
		t.Fatalf("absent hash: found=%v err=%v", found, err)
	}
	for name, read := range map[string]func(context.Context) error{
		"TransactionByHash": func(ctx context.Context) error { _, _, err := er.TransactionByHash(ctx, absent); return err },
		"TxIndexes":         func(ctx context.Context) error { _, err := r.TxIndexes(ctx, batch[:3]); return err },
		"TxLedgerIndexes":   func(ctx context.Context) error { _, err := r.TxLedgerIndexes(ctx, batch[:3]); return err },
	} {
		_, readRows := captureShippedQuery(t, ctx, conn, name, read)
		t.Logf("%s read %d of %d rows", name, readRows, total)
		if total < 400_000 || readRows == 0 || uint64(readRows)*4 > total {
			t.Errorf("%s read %d of %d rows, want a primary-key read", name, readRows, total)
		}
	}
}

// The marker decision needs both feeding views, and must notice either one being dropped or recreated.
func TestClickHouseTxHashLookupViews(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	addr := clickhouseAddr(t)
	conn := dialClickHouse(t, ctx, "stellar")
	read := func() chstore.TxHashLookupViews {
		t.Helper()
		v, err := chstore.ReadTxHashLookupViews(ctx, addr)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	before := read()
	if !before.Complete || before.Age < 0 {
		t.Fatalf("shipped schema: %+v, want both views", before)
	}
	if again := read(); again.Identity != before.Identity {
		t.Fatalf("identity moved with no change: %q then %q", before.Identity, again.Identity)
	}
	const create = `CREATE MATERIALIZED VIEW IF NOT EXISTS stellar.tx_hash_lookup_inner_mv TO stellar.tx_hash_lookup AS
		SELECT unhex(inner_tx_hash) AS tx_hash, ledger_seq, tx_index FROM stellar.transactions WHERE inner_tx_hash != ''`
	t.Cleanup(func() {
		if err := conn.Exec(context.WithoutCancel(ctx), create); err != nil {
			t.Errorf("restore the view: %v", err)
		}
	})
	if err := conn.Exec(ctx, `DROP VIEW stellar.tx_hash_lookup_inner_mv SYNC`); err != nil {
		t.Fatal(err)
	}
	if v := read(); v.Complete {
		t.Fatalf("one view dropped: %+v, want incomplete", v)
	}
	if err := conn.Exec(ctx, create); err != nil {
		t.Fatal(err)
	}
	if v := read(); !v.Complete || v.Identity == before.Identity || v.Age > time.Minute {
		t.Fatalf("view recreated: %+v, want complete, young and a new identity (was %q)", v, before.Identity)
	}
}
