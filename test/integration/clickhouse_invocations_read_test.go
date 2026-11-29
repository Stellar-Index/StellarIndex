//go:build integration

package integration_test

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/api/v1/explorer"
	chstore "github.com/Stellar-Index/StellarIndex/internal/storage/clickhouse"
)

// The invocations read routes against real ClickHouse: a callee's calls page newest first through next_cursor with an
// un-merged duplicate part served once, a truncated trace maps unreturned calls to unknown_truncated, the tx route's
// coverage follows the watermark and census, and a missing table answers 200 with not_loaded rather than 500.
func TestClickHouseInvocationsRead(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	addr := clickhouseAddr(t)
	conn := dialClickHouse(t, ctx, "stellar")

	// The watermark row is shared by every test in the package (one ClickHouse); start and end without one.
	clearWM := func() {
		if err := conn.Exec(context.Background(), `ALTER TABLE stellar.entry_history_watermark DELETE WHERE name = ?
			SETTINGS mutations_sync = 2`, chstore.InvocationsWatermarkName); err != nil {
			t.Errorf("clear invocations watermark: %v", err)
		}
	}
	clearWM()
	t.Cleanup(clearWM)
	setWM := func(thru uint32) {
		t.Helper()
		clearWM()
		if err := conn.Exec(ctx, `INSERT INTO stellar.entry_history_watermark (name, thru_ledger) VALUES (?, ?)`,
			chstore.InvocationsWatermarkName, thru); err != nil {
			t.Fatalf("seed watermark: %v", err)
		}
	}

	// Pin parts un-merged so the duplicate genuinely coexists at read time.
	if err := conn.Exec(ctx, "SYSTEM STOP MERGES stellar.contract_invocations"); err != nil {
		t.Fatalf("SYSTEM STOP MERGES: %v", err)
	}
	t.Cleanup(func() { _ = conn.Exec(context.Background(), "SYSTEM START MERGES stellar.contract_invocations") })

	const base = uint32(161_500_000)
	callee := mustContractStrkey(t, 0x71)
	caller := mustContractStrkey(t, 0x72)
	closeTime := time.Date(2027, 4, 1, 0, 0, 0, 0, time.UTC)
	hash := func(i int) string { return strings.Repeat(strconv.Itoa(i%10), 64) }

	// Five txs in five ledgers, each a top-level call into callee plus one sub-call from callee into caller. The last tx
	// (base+4) is a truncated trace: its sub-call never returned.
	var exts []chstore.LedgerExtract
	for i := 0; i < 5; i++ {
		seq := base + uint32(i)
		truncated := uint8(0)
		if i == 4 {
			truncated = 1
		}
		row := func(callIdx uint32, depth uint16, from, to, fn string, ok uint8) chstore.ContractInvocationRow {
			return chstore.ContractInvocationRow{
				LedgerSeq: seq, CloseTime: closeTime, TxHash: hash(i), TxIndex: 2, OpIndex: 0, CallIndex: callIdx, Depth: depth,
				CallPath: []uint16{0, 0}[:depth+1], CallerContract: from, CalleeContract: to, FunctionName: fn,
				ArgsXDR: "AAAAAQ==", Success: ok, InSuccessfulTx: 1, MetaVersion: 4, TraceTruncated: truncated,
			}
		}
		sub := row(1, 1, callee, caller, "balance", 1-truncated)
		exts = append(exts, chstore.LedgerExtract{
			Ledger: chstore.LedgerRow{
				LedgerSeq: seq, CloseTime: closeTime, LedgerHash: "aa", PrevHash: "bb", ProtocolVersion: 22,
				TxCount: 1, OpCount: 1, InvocationCount: 2, InvocationTruncatedTxs: uint32(truncated),
			},
			Txs: []chstore.TransactionRow{{
				LedgerSeq: seq, CloseTime: closeTime, TxHash: hash(i), TxIndex: 2,
				SourceAccount: "GSRC", OperationCount: 1, Successful: 1,
			}},
			Invocations: []chstore.ContractInvocationRow{row(0, 0, "", callee, "swap", 1), sub},
		})
	}
	sink, err := chstore.Open(ctx, addr, 1000)
	if err != nil {
		t.Fatalf("open sink: %v", err)
	}
	t.Cleanup(func() { _ = sink.Close(ctx) })
	for pass := 0; pass < 2; pass++ { // the second pass writes every call row again as its own part
		for _, ext := range exts {
			if err := sink.Add(ctx, ext); err != nil {
				t.Fatalf("add: %v", err)
			}
		}
		if err := sink.Flush(ctx); err != nil {
			t.Fatalf("flush: %v", err)
		}
	}
	var raw uint64
	if err := conn.QueryRow(ctx, `SELECT count() FROM stellar.contract_invocations WHERE callee_contract = ?`, callee).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if raw != 10 {
		t.Fatalf("raw rows for callee = %d, want 10 (5 calls written twice, merges stopped)", raw)
	}

	er, err := chstore.NewExplorerReader(ctx, addr)
	if err != nil {
		t.Fatalf("explorer reader: %v", err)
	}
	t.Cleanup(func() { _ = er.Close() })
	h, last := invocationsHandler(t, er)

	getContract := func(query string) explorer.ContractInvocationsView {
		t.Helper()
		r := httptest.NewRequest(http.MethodGet, "/v1/contracts/"+callee+"/invocations?"+query, nil)
		r.SetPathValue("contract_id", callee)
		h.ContractInvocations(httptest.NewRecorder(), r)
		v, ok := (*last).(explorer.ContractInvocationsView)
		if !ok {
			t.Fatalf("contract route served %T", *last)
		}
		return v
	}

	// Pagination: limit 2 over five calls, newest first, each served once though every row exists twice.
	var ledgers []uint32
	cursor := ""
	for page := 0; page < 5; page++ {
		v := getContract("limit=2&cursor=" + cursor)
		for _, c := range v.Invocations {
			if c.Contract != callee || c.Function != "swap" || c.Caller != "" {
				t.Fatalf("row %+v is not a top-level call into the callee", c)
			}
			ledgers = append(ledgers, c.Ledger)
		}
		if v.Coverage.History != "not_loaded" || v.Coverage.ProvenThroughLedger != nil {
			t.Fatalf("coverage with no watermark = %+v, want not_loaded", v.Coverage)
		}
		if cursor = v.NextCursor; cursor == "" {
			break
		}
	}
	want := []uint32{base + 4, base + 3, base + 2, base + 1, base}
	if len(ledgers) != len(want) {
		t.Fatalf("paged ledgers = %v, want %v (each call once)", ledgers, want)
	}
	for i := range want {
		if ledgers[i] != want[i] {
			t.Fatalf("paged ledgers = %v, want %v", ledgers, want)
		}
	}

	// The function filter on the sub-call's callee, and the truncated outcome mapping.
	r := httptest.NewRequest(http.MethodGet, "/v1/contracts/"+caller+"/invocations?function=balance", nil)
	r.SetPathValue("contract_id", caller)
	h.ContractInvocations(httptest.NewRecorder(), r)
	subs := (*last).(explorer.ContractInvocationsView).Invocations
	if len(subs) != 5 || subs[0].Outcome != "unknown_truncated" || subs[0].Success || subs[1].Outcome != "succeeded" {
		t.Fatalf("sub-calls = %+v, want 5 with the truncated one unknown_truncated", subs)
	}

	getTx := func(i int) explorer.TxInvocationsView {
		t.Helper()
		r := httptest.NewRequest(http.MethodGet, "/v1/tx/"+hash(i)+"/invocations", nil)
		r.SetPathValue("hash", hash(i))
		h.TxInvocations(httptest.NewRecorder(), r)
		v, ok := (*last).(explorer.TxInvocationsView)
		if !ok {
			t.Fatalf("tx route served %T", *last)
		}
		return v
	}

	// Below the watermark: proven, pre-order, deduplicated; the truncated tx says so and maps its sub-call to unknown.
	setWM(base + 4)
	tx := getTx(4)
	if tx.Coverage.State != "proven" || tx.Coverage.TraceTruncated == nil || !*tx.Coverage.TraceTruncated ||
		tx.Coverage.ProvenThroughLedger == nil || *tx.Coverage.ProvenThroughLedger != base+4 {
		t.Fatalf("truncated tx coverage = %+v", tx.Coverage)
	}
	if len(tx.Invocations) != 2 || tx.Invocations[0].Depth != 0 || tx.Invocations[1].Depth != 1 ||
		tx.Invocations[1].Outcome != "unknown_truncated" || tx.Invocations[0].Outcome != "succeeded" {
		t.Fatalf("truncated tx calls = %+v", tx.Invocations)
	}

	// Above the watermark: rows and a census, derived but unproven.
	setWM(base + 2)
	if tx := getTx(3); tx.Coverage.State != "derived_unproven" || len(tx.Invocations) != 2 || *tx.Coverage.TraceTruncated {
		t.Fatalf("above-watermark tx = %+v", tx.Coverage)
	}
	if tx := getTx(1); tx.Coverage.State != "proven" {
		t.Fatalf("below-watermark tx = %+v", tx.Coverage)
	}

	// A tx in a ledger with no census and no rows: not_derived, never "no calls".
	if err := sink.Add(ctx, chstore.LedgerExtract{
		Ledger: chstore.LedgerRow{LedgerSeq: base + 10, CloseTime: closeTime, LedgerHash: "aa", PrevHash: "bb", ProtocolVersion: 22, TxCount: 1},
		Txs:    []chstore.TransactionRow{{LedgerSeq: base + 10, CloseTime: closeTime, TxHash: hash(7), TxIndex: 0, SourceAccount: "GSRC", Successful: 1}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := sink.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	// The sink's own row carries a census; a later version from a non-counting binary reads NULL.
	if err := conn.Exec(ctx, `INSERT INTO stellar.ledgers (ledger_seq, close_time, ledger_hash, prev_hash, protocol_version, ingested_at)
		VALUES (?, ?, 'aa', 'bb', 22, ?)`, base+10, closeTime, time.Now().Add(time.Hour)); err != nil {
		t.Fatalf("insert underived ledger row: %v", err)
	}
	if census, err := er.LedgerInvocationCensus(ctx, base+10); err != nil || census != nil {
		t.Fatalf("census of an underived ledger = %v, %v; want NULL", census, err)
	}
	if tx := getTx(7); tx.Coverage.State != "not_derived" || len(tx.Invocations) != 0 {
		t.Fatalf("underived tx = %+v", tx.Coverage)
	}

	// Above the watermark, a derived ledger with no calls: derived_unproven with an empty list when no tx lacked
	// diagnostics (hash 8), not_derived when one did (hash 9).
	for _, c := range []struct {
		seq     uint32
		h       int
		missing uint32
	}{{base + 11, 8, 0}, {base + 12, 9, 1}} {
		if err := sink.Add(ctx, chstore.LedgerExtract{
			Ledger: chstore.LedgerRow{
				LedgerSeq: c.seq, CloseTime: closeTime, LedgerHash: "aa", PrevHash: "bb", ProtocolVersion: 22,
				TxCount: 1, InvocationMissingTxs: c.missing,
			},
			Txs: []chstore.TransactionRow{{LedgerSeq: c.seq, CloseTime: closeTime, TxHash: hash(c.h), SourceAccount: "GSRC", Successful: 1}},
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := sink.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if tx := getTx(8); tx.Coverage.State != "derived_unproven" || len(tx.Invocations) != 0 {
		t.Fatalf("derived ledger, no calls, no tx missing diagnostics = %+v", tx.Coverage)
	}
	if tx := getTx(9); tx.Coverage.State != "not_derived" {
		t.Fatalf("derived ledger with a tx missing diagnostics = %+v", tx.Coverage)
	}

	// An empty table for a contract, and a host without the table: 200 with coverage, not 500.
	empty := mustContractStrkey(t, 0x73)
	r = httptest.NewRequest(http.MethodGet, "/v1/contracts/"+empty+"/invocations", nil)
	r.SetPathValue("contract_id", empty)
	h.ContractInvocations(httptest.NewRecorder(), r)
	if v := (*last).(explorer.ContractInvocationsView); len(v.Invocations) != 0 || v.Coverage.History != "proven_through" {
		t.Fatalf("contract with no calls = %+v", v)
	}
	if err := conn.Exec(ctx, `RENAME TABLE stellar.contract_invocations TO stellar.contract_invocations_hidden`); err != nil {
		t.Fatalf("hide table: %v", err)
	}
	restored := false
	restore := func() {
		if !restored {
			restored = true
			if err := conn.Exec(context.Background(), `RENAME TABLE stellar.contract_invocations_hidden TO stellar.contract_invocations`); err != nil {
				t.Errorf("restore table: %v", err)
			}
		}
	}
	t.Cleanup(restore)
	clearWM()
	if v := getContract("limit=2"); len(v.Invocations) != 0 || v.Coverage.History != "not_loaded" {
		t.Fatalf("absent table = %+v", v)
	}
	if tx := getTx(1); tx.Coverage.State != "not_derived" || len(tx.Invocations) != 0 {
		t.Fatalf("absent table tx = %+v", tx.Coverage)
	}
	restore()
}

// invocationsHandler is an explorer Handler over the real reader that records the last body served; a problem fails the test.
func invocationsHandler(t *testing.T, er *chstore.ExplorerReader) (*explorer.Handler, *any) {
	var last any
	capture := func(w http.ResponseWriter, data any) {
		last = data
		w.WriteHeader(http.StatusOK)
	}
	return &explorer.Handler{
		Reader: er,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		ParseLimit: func(_ http.ResponseWriter, r *http.Request, def, _ int) (int, bool) {
			n, err := strconv.Atoi(r.URL.Query().Get("limit"))
			if err != nil {
				return def, true
			}
			return n, true
		},
		LakeWatermark: func(context.Context) (uint32, bool, bool) { return 0, false, false },
		ClientAborted: func(*http.Request, error) bool { return false },
		WriteProblem: func(w http.ResponseWriter, _ *http.Request, _, title string, status int, detail string) {
			t.Errorf("problem %d %s: %s", status, title, detail)
			last = nil
			w.WriteHeader(status)
		},
		WriteJSON:   func(w http.ResponseWriter, data any, _ bool) { capture(w, data) },
		WriteJSONAt: func(w http.ResponseWriter, data any, _, _ bool, _ time.Time) { capture(w, data) },
	}, &last
}
