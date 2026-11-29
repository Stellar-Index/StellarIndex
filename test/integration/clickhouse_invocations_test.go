//go:build integration

package integration_test

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	chstore "github.com/Stellar-Index/StellarIndex/internal/storage/clickhouse"
)

// contract_invocations through the real Sink: rows and the census land, a replay collapses on the identity, and the
// watermark advances only over a window whose census is derived and matched.
func TestClickHouseContractInvocations_RoundTripAndWatermark(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	addr := clickhouseAddr(t)
	const (
		base   = uint32(160_900_000)
		callee = "CINVOCATIONCALLEE"
	)
	closeTime := time.Date(2027, 3, 1, 0, 0, 0, 0, time.UTC)
	ledger := func(seq, calls uint32) chstore.LedgerExtract {
		ext := chstore.LedgerExtract{Ledger: chstore.LedgerRow{
			LedgerSeq: seq, CloseTime: closeTime, LedgerHash: "aa", PrevHash: "bb", ProtocolVersion: 21,
			BucketListHash: "cc", TotalCoins: 1, FeePool: 1, BaseFee: 100, BaseReserve: 5_000_000, InvocationCount: calls,
		}}
		if seq == base+2 {
			ext.Ledger.InvocationTruncatedTxs = 1
		}
		for i := range calls {
			ext.Invocations = append(ext.Invocations, chstore.ContractInvocationRow{
				LedgerSeq: seq, CloseTime: closeTime, TxHash: "tx", TxIndex: 0, CallIndex: i, Depth: uint16(i),
				CallPath: []uint16{0, 1}[:i+1], CallerContract: "", CalleeContract: callee, FunctionName: "swap",
				ArgsXDR: "AAAAAQ==", ErrorXDR: []string{"err"}, InSuccessfulTx: 0, MetaVersion: 4,
			})
		}
		return ext
	}
	sink, err := chstore.Open(ctx, addr, 1000)
	if err != nil {
		t.Fatalf("open sink: %v", err)
	}
	t.Cleanup(func() { _ = sink.Close(ctx) })
	// base-100 is a protocol 21 ledger below the window, so the lake's Soroban start sits under base whatever else ran.
	for pass := 0; pass < 2; pass++ { // the second pass is a replay
		for _, ext := range []chstore.LedgerExtract{ledger(base-100, 0), ledger(base, 2), ledger(base+1, 0), ledger(base+2, 1)} {
			if err := sink.Add(ctx, ext); err != nil {
				t.Fatalf("add %d: %v", ext.Ledger.LedgerSeq, err)
			}
		}
		if err := sink.Flush(ctx); err != nil {
			t.Fatalf("flush: %v", err)
		}
	}

	conn := dialClickHouse(t, ctx, "stellar")
	var distinct, finalRows uint64
	if err := conn.QueryRow(ctx, `SELECT toUInt64(uniqExact((ledger_seq, tx_index, op_index, call_index))),
		toUInt64((SELECT count() FROM stellar.contract_invocations FINAL WHERE ledger_seq BETWEEN ? AND ?))
		FROM stellar.contract_invocations WHERE ledger_seq BETWEEN ? AND ?`, base, base+2, base, base+2).Scan(&distinct, &finalRows); err != nil {
		t.Fatalf("count: %v", err)
	}
	if distinct != 3 || finalRows != 3 {
		t.Fatalf("distinct %d, FINAL rows %d after a replay, want 3 and 3", distinct, finalRows)
	}
	var path []uint16
	var errs []string
	var fn string
	if err := conn.QueryRow(ctx, `SELECT call_path, error_xdr, function_name FROM stellar.contract_invocations FINAL
		WHERE callee_contract = ? AND ledger_seq = ? AND call_index = 1`, callee, base).Scan(&path, &errs, &fn); err != nil {
		t.Fatalf("read row: %v", err)
	}
	if !reflect.DeepEqual(path, []uint16{0, 1}) || !reflect.DeepEqual(errs, []string{"err"}) || fn != "swap" {
		t.Fatalf("row = path %v errs %v fn %q", path, errs, fn)
	}

	readWM := func() uint32 {
		t.Helper()
		var wm uint32
		if err := conn.QueryRow(ctx, `SELECT max(thru_ledger) FROM stellar.entry_history_watermark WHERE name = ?`,
			chstore.InvocationsWatermarkName).Scan(&wm); err != nil {
			t.Fatalf("read watermark: %v", err)
		}
		return wm
	}
	seedWM := func(thru uint32) {
		t.Helper()
		if err := conn.Exec(ctx, `INSERT INTO stellar.entry_history_watermark (name, thru_ledger) VALUES (?, ?)`,
			chstore.InvocationsWatermarkName, thru); err != nil {
			t.Fatalf("seed watermark: %v", err)
		}
	}
	if _, err := chstore.AdvanceInvocationsWatermark(ctx, addr, base, base+2); !errors.Is(err, chstore.ErrEntryHistorySkippedPrefix) {
		t.Fatalf("first advance above the Soroban start = %v, want ErrEntryHistorySkippedPrefix", err)
	}
	if wm := readWM(); wm != 0 {
		t.Fatalf("watermark = %d after a refused advance", wm)
	}
	seedWM(base - 1)
	truncated, err := chstore.AdvanceInvocationsWatermark(ctx, addr, base, base+2)
	if err != nil {
		t.Fatalf("advance over a matched window: %v", err)
	}
	if wm := readWM(); wm != base+2 || truncated != 1 {
		t.Fatalf("watermark = %d truncated = %d, want %d and 1 (a labelled truncation advances and is counted)", wm, truncated, base+2)
	}

	// Rows short of the census: refused.
	short := ledger(base+3, 2)
	short.Invocations = short.Invocations[:1]
	if err := sink.Add(ctx, short); err != nil {
		t.Fatal(err)
	}
	if err := sink.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	refused := func(what string, from uint32) {
		t.Helper()
		before := readWM()
		if _, err := chstore.AdvanceInvocationsWatermark(ctx, addr, from, from); !errors.Is(err, chstore.ErrInvocationCensusShortfall) {
			t.Fatalf("advance over %s = %v, want ErrInvocationCensusShortfall", what, err)
		}
		if wm := readWM(); wm != before {
			t.Fatalf("watermark moved %d -> %d over %s", before, wm, what)
		}
	}
	refused("rows short of the census", base+3)

	// A ledger written by a binary that does not count reads NULL: not derived.
	seedWM(base + 9)
	if err := conn.Exec(ctx, `INSERT INTO stellar.ledgers (ledger_seq, close_time, ledger_hash, prev_hash, protocol_version)
		VALUES (?, ?, 'aa', 'bb', 21)`, base+10, closeTime); err != nil {
		t.Fatalf("insert underived ledger: %v", err)
	}
	refused("an underived ledger", base+10)

	// base+20: a successful InvokeContract tx with no diagnostics (the export lacked them). base+30: a re-derive that
	// moved a call to another callee, so FINAL keeps two rows at one identity.
	missing := ledger(base+20, 0)
	missing.Ledger.InvocationMissingTxs = 1
	phantom := ledger(base+30, 1)
	moved := phantom.Invocations[0]
	moved.CalleeContract = "COTHERCALLEE"
	for _, ext := range []chstore.LedgerExtract{missing, phantom, {Ledger: phantom.Ledger, Invocations: []chstore.ContractInvocationRow{moved}}} {
		if err := sink.Add(ctx, ext); err != nil {
			t.Fatal(err)
		}
		if err := sink.Flush(ctx); err != nil {
			t.Fatal(err)
		}
	}
	seedWM(base + 19)
	refused("a missing-diagnostics tx", base+20)
	seedWM(base + 29)
	refused("a call stored under two callees", base+30)
}

// The live sink and ch-backfill apply the schema themselves; a second apply is a no-op.
func TestEnsureContractInvocationsSchema_Idempotent(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	addr := clickhouseAddr(t)
	for i := 0; i < 2; i++ {
		if err := chstore.EnsureContractInvocationsSchema(ctx, addr); err != nil {
			t.Fatalf("apply %d: %v", i+1, err)
		}
	}
	var n uint64
	conn := dialClickHouse(t, ctx, "stellar")
	if err := conn.QueryRow(ctx, `SELECT count() FROM system.columns WHERE database = 'stellar' AND table = 'ledgers'
		AND name IN ('invocation_count', 'invocation_truncated_txs', 'invocation_missing_txs', 'invocation_root_mismatch_txs')`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 4 {
		t.Fatalf("census columns = %d, want 4", n)
	}
}
