//go:build integration

package integration_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	chstore "github.com/Stellar-Index/StellarIndex/internal/storage/clickhouse"
)

const invocationsSeedColumns = `callee_contract, ledger_seq, close_time, tx_hash, tx_index, op_index, call_index, depth, call_path,
	caller_contract, function_name, args_xdr, return_xdr, error_xdr, unattributed_error_xdr, success, in_successful_tx,
	meta_version, trace_truncated, root_return_verified`

// dropInvocationsPartition clears one 1M-ledger partition before and after a test that owns it.
func dropInvocationsPartition(t *testing.T, ctx context.Context, conn driver.Conn, partition int) {
	t.Helper()
	drop := func(ctx context.Context) {
		if err := conn.Exec(ctx, fmt.Sprintf(
			`ALTER TABLE stellar.contract_invocations DROP PARTITION %d`, partition)); err != nil {
			t.Errorf("drop partition %d: %v", partition, err)
		}
	}
	drop(ctx)
	// The test's context is cancelled by the time cleanup runs.
	t.Cleanup(func() { drop(context.WithoutCancel(ctx)) })
}

// The tx route's read on a callee-first table: 400k calls spread over 2,000 callees and one partition, the worst shape
// for that key (every granule spans the whole ledger range). Through the by_tx projection the shipped statement reads
// one or two granules; with projections off the same statement reads most of the partition, so the bound is not vacuous.
func TestClickHouseTxInvocationsPruneByProjection(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	addr := clickhouseAddr(t)
	conn := dialClickHouse(t, ctx, "stellar")
	dropInvocationsPartition(t, ctx, conn, 171)

	if err := conn.Exec(ctx, `INSERT INTO stellar.contract_invocations (`+invocationsSeedColumns+`)
		SELECT concat('CPRUNE', toString(number % 2000)), toUInt32(171000000 + cityHash64(number) % 1000000),
			toDateTime('2027-05-01 00:00:00', 'UTC'), lower(hex(cityHash64(number, 7))), toUInt32(number % 50), 0, 0, 0, [0],
			'', 'swap', 'AAAAAQ==', '', [], [], 1, 1, 4, 0, 0
		FROM numbers(400000)`); err != nil {
		t.Fatalf("seed: %v", err)
	}
	const (
		ledger  = uint32(171_123_456)
		txIndex = uint32(7)
	)
	txHash := strings.Repeat("e", 64)
	// One tx calling three contracts, written twice so the projection read must collapse a duplicate part too.
	for pass := 0; pass < 2; pass++ {
		if err := conn.Exec(ctx, `INSERT INTO stellar.contract_invocations (`+invocationsSeedColumns+`) VALUES
			('CROUTER', ?, now(), ?, ?, 0, 0, 0, [0], '', 'swap', 'AAAAAQ==', '', [], [], 1, 1, 4, 0, 1),
			('CPAIR', ?, now(), ?, ?, 0, 1, 1, [0, 0], 'CROUTER', 'swap', 'AAAAAQ==', '', [], [], 1, 1, 4, 0, 0),
			('CTOKEN', ?, now(), ?, ?, 0, 2, 2, [0, 0, 0], 'CPAIR', 'transfer', 'AAAAAQ==', '', [], [], 1, 1, 4, 0, 0)`,
			ledger, txHash, txIndex, ledger, txHash, txIndex, ledger, txHash, txIndex); err != nil {
			t.Fatalf("insert tx calls: %v", err)
		}
	}

	er, err := chstore.NewExplorerReader(ctx, addr)
	if err != nil {
		t.Fatalf("explorer reader: %v", err)
	}
	t.Cleanup(func() { _ = er.Close() })
	var calls []chstore.ContractInvocation
	shipped, readRows := captureShippedQuery(t, ctx, conn, "tx invocations", func(qctx context.Context) error {
		var rerr error
		calls, rerr = er.TxInvocations(qctx, ledger, txIndex, txHash)
		return rerr
	})
	if len(calls) != 3 || calls[0].CalleeContract != "CROUTER" || calls[2].FunctionName != "transfer" {
		t.Fatalf("tx calls = %+v, want the three calls once each in pre-order", calls)
	}

	plan := explainIndexes(t, ctx, conn, "tx invocations shipped", shipped)
	read, total, ok := projectionGranules(plan, "by_tx")
	if !ok {
		t.Fatalf("the shipped tx read does not use the by_tx projection:\n%s", strings.Join(plan, "\n"))
	}
	unpruned := explainIndexes(t, ctx, conn, "tx invocations without projections",
		strings.TrimRight(shipped, "; \n")+`, optimize_use_projections = 0`)
	baseRead, baseTotal, ok := granulesFor(unpruned, "contract_invocations")
	if !ok {
		t.Fatalf("no granule line for the main-table read:\n%s", strings.Join(unpruned, "\n"))
	}
	t.Logf("granules: by_tx %d/%d, main table without projections %d/%d; shipped read_rows %d", read, total, baseRead, baseTotal, readRows)
	if total < 40 || baseTotal < 40 {
		t.Fatalf("fixture spans %d/%d granules; it must span enough for the bound to mean anything", total, baseTotal)
	}
	if baseRead*2 < baseTotal {
		t.Fatalf("without the projection the read prunes to %d/%d granules: the fixture no longer defeats the callee-first key, "+
			"so the bound below is vacuous", baseRead, baseTotal)
	}
	// At most one granule per part (the tx's calls sit in the seed part's range and the two parts written for it).
	var parts64 int64
	if err := conn.QueryRow(ctx, `SELECT toInt64(count()) FROM system.parts
		WHERE database = 'stellar' AND table = 'contract_invocations' AND partition = '171' AND active`).Scan(&parts64); err != nil {
		t.Fatal(err)
	}
	parts := int(parts64)
	if read > parts || read*10 > total {
		t.Fatalf("the shipped tx read touches %d/%d by_tx granules over %d parts, want at most one per part", read, total, parts)
	}
}

// A host whose contract_invocations predates by_tx gets it at sink open: the old-shape table (no projection, default
// deduplicate_merge_projection_mode) is swapped in, EnsureContractInvocationsSchema runs twice, and the projection exists.
func TestEnsureContractInvocationsSchema_AddsProjectionToOldTable(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	addr := clickhouseAddr(t)
	conn := dialClickHouse(t, ctx, "stellar")
	if err := conn.Exec(ctx, `RENAME TABLE stellar.contract_invocations TO stellar.contract_invocations_current`); err != nil {
		t.Fatalf("set aside the table: %v", err)
	}
	t.Cleanup(func() {
		bg := context.Background()
		_ = conn.Exec(bg, `DROP TABLE IF EXISTS stellar.contract_invocations SYNC`)
		if err := conn.Exec(bg, `RENAME TABLE stellar.contract_invocations_current TO stellar.contract_invocations`); err != nil {
			t.Errorf("restore table: %v", err)
		}
	})
	// The table as first shipped, before by_tx.
	if err := conn.Exec(ctx, `CREATE TABLE stellar.contract_invocations (
		callee_contract String, ledger_seq UInt32, close_time DateTime('UTC'), tx_hash String, tx_index UInt32,
		op_index UInt32, call_index UInt32, depth UInt16, call_path Array(UInt16), caller_contract String,
		function_name String, args_xdr String CODEC(ZSTD(3)), return_xdr String CODEC(ZSTD(3)),
		error_xdr Array(String) CODEC(ZSTD(3)), unattributed_error_xdr Array(String) CODEC(ZSTD(3)), success UInt8,
		in_successful_tx UInt8, meta_version UInt8, trace_truncated UInt8, root_return_verified UInt8,
		ingested_at DateTime DEFAULT now())
		ENGINE = ReplacingMergeTree(ingested_at) PARTITION BY intDiv(ledger_seq, 1000000)
		ORDER BY (callee_contract, ledger_seq, tx_index, op_index, call_index)`); err != nil {
		t.Fatalf("create old-shape table: %v", err)
	}
	projections := func() uint64 {
		t.Helper()
		var n uint64
		if err := conn.QueryRow(ctx, `SELECT count() FROM system.projections
			WHERE database = 'stellar' AND table = 'contract_invocations' AND name = 'by_tx'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if n := projections(); n != 0 {
		t.Fatalf("old-shape table has %d by_tx projection(s), want 0", n)
	}
	for i := 0; i < 2; i++ {
		if err := chstore.EnsureContractInvocationsSchema(ctx, addr); err != nil {
			t.Fatalf("ensure %d on an old-shape table: %v", i+1, err)
		}
	}
	if n := projections(); n != 1 {
		t.Fatalf("by_tx projections after ensure = %d, want 1", n)
	}
}

// projectionGranules reads the final Granules line under a projection's ReadFromMergeTree node.
func projectionGranules(plan []string, projection string) (read, total int, ok bool) {
	in := false
	for _, l := range plan {
		body := strings.TrimSpace(l)
		if strings.HasPrefix(body, "ReadFromMergeTree") {
			in = strings.Contains(body, "("+projection+")")
			continue
		}
		var r, tot int
		if in {
			if _, err := fmt.Sscanf(body, "Granules: %d/%d", &r, &tot); err == nil {
				read, total, ok = r, tot, true
			}
		}
	}
	return read, total, ok
}

// A duplicate storm on the contract route: with merges stopped, one callee holds 150 copies each of its two newest calls.
// A limit-2 page must still serve two distinct calls (the first round's over-fetch is all copies of one call, so the
// keyset continuation fills it) and page on to the older two; a callee whose copies outlast four rounds is an error,
// never a short page.
func TestClickHouseContractInvocationsDuplicateStorm(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	addr := clickhouseAddr(t)
	conn := dialClickHouse(t, ctx, "stellar")
	if err := conn.Exec(ctx, "SYSTEM STOP MERGES stellar.contract_invocations"); err != nil {
		t.Fatalf("SYSTEM STOP MERGES: %v", err)
	}
	t.Cleanup(func() { _ = conn.Exec(context.Background(), "SYSTEM START MERGES stellar.contract_invocations") })
	dropInvocationsPartition(t, ctx, conn, 172)

	// optimize_on_insert = 0 keeps every copy in the inserted part rather than collapsing them at write.
	seed := func(callee string, ledger uint32, copies int) {
		t.Helper()
		if err := conn.Exec(ctx, fmt.Sprintf(`INSERT INTO stellar.contract_invocations (%s) SETTINGS optimize_on_insert = 0
			SELECT ?, ?, now(), ?, 0, 0, 0, 0, [0], '', 'swap', 'AAAAAQ==', '', [], [], 1, 1, 4, 0, 0 FROM numbers(%d)`,
			invocationsSeedColumns, copies), callee, ledger, strings.Repeat("d", 64)); err != nil {
			t.Fatalf("seed %s@%d: %v", callee, ledger, err)
		}
	}
	const base = uint32(172_000_000)
	seed("CSTORM", base+9, 150)
	seed("CSTORM", base+8, 150)
	seed("CSTORM", base+7, 1)
	seed("CSTORM", base+6, 1)
	for l := uint32(0); l < 5; l++ {
		seed("CSTORMDEEP", base+20+l, 200)
	}
	var raw uint64
	if err := conn.QueryRow(ctx, `SELECT count() FROM stellar.contract_invocations WHERE callee_contract = 'CSTORM'`).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if raw != 302 {
		t.Fatalf("CSTORM holds %d rows, want 302 (copies kept un-merged)", raw)
	}

	er, err := chstore.NewExplorerReader(ctx, addr)
	if err != nil {
		t.Fatalf("explorer reader: %v", err)
	}
	t.Cleanup(func() { _ = er.Close() })
	ledgersOf := func(cs []chstore.ContractInvocation) []uint32 {
		out := make([]uint32, len(cs))
		for i, c := range cs {
			out[i] = c.LedgerSeq
		}
		return out
	}
	page1, err := er.ContractInvocations(ctx, "CSTORM", "", 2, chstore.InvocationsCursor{})
	if err != nil {
		t.Fatalf("page 1: %v", err)
	}
	if got := ledgersOf(page1); len(got) != 2 || got[0] != base+9 || got[1] != base+8 {
		t.Fatalf("page 1 ledgers = %v, want [%d %d]: each call once though its copies fill the over-fetch", got, base+9, base+8)
	}
	last := page1[1]
	page2, err := er.ContractInvocations(ctx, "CSTORM", "", 2, chstore.InvocationsCursor{
		Ledger: last.LedgerSeq, TxIndex: last.TxIndex, OpIndex: last.OpIndex, CallIndex: last.CallIndex,
	})
	if err != nil {
		t.Fatalf("page 2: %v", err)
	}
	if got := ledgersOf(page2); len(got) != 2 || got[0] != base+7 || got[1] != base+6 {
		t.Fatalf("page 2 ledgers = %v, want [%d %d]", got, base+7, base+6)
	}

	if _, err := er.ContractInvocations(ctx, "CSTORMDEEP", "", 5, chstore.InvocationsCursor{}); !errors.Is(err, chstore.ErrInvocationsDuplicateStorm) {
		t.Fatalf("five calls x 200 copies at limit 5 = %v, want ErrInvocationsDuplicateStorm after four rounds", err)
	}
	deep, err := er.ContractInvocations(ctx, "CSTORMDEEP", "", 3, chstore.InvocationsCursor{})
	if err != nil || len(deep) != 3 || deep[0].LedgerSeq != base+24 || deep[2].LedgerSeq != base+22 {
		t.Fatalf("limit 3 over 200-copy calls = %v, %v; want the newest three within four rounds", ledgersOf(deep), err)
	}
}
