// Copyright (c) 2026 Stellar Index contributors.
// SPDX-License-Identifier: Apache-2.0

package chops

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	sdkxdr "github.com/stellar/go-stellar-sdk/xdr"

	"github.com/Stellar-Index/StellarIndex/internal/config"
	"github.com/Stellar-Index/StellarIndex/internal/ledgerstream"
	"github.com/Stellar-Index/StellarIndex/internal/ops/opsutil"
	"github.com/Stellar-Index/StellarIndex/internal/storage/clickhouse"
)

// testBackfillConfig is the r1-shaped storage block: both buckets named,
// seam unset (r1's live value — see configs/ansible/inventory/r1.yml).
func testBackfillConfig(seam uint32) config.Config {
	var cfg config.Config
	cfg.Storage.S3BucketArchive = "galexie-archive"
	cfg.Storage.S3BucketLive = "galexie-live"
	cfg.Ingestion.LiveSeamLedger = seam
	return cfg
}

// Without ingestion.live_seam_ledger the live bucket floor is unknowable; defaulting to the lagging archive would break
// ch-live-catchup.sh (no -bucket). backfillCoverage closes the wrong-bucket defect by hard-failing a historic range on
// live.
func TestBackfillBucket_NoSeamKeepsTheLiveDefault(t *testing.T) {
	cfg := testBackfillConfig(0) // r1: no seam configured

	got, err := backfillBucket(cfg, "", 2, 1_000_000)
	if err != nil {
		t.Fatalf("backfillBucket([2,1000000]) errored: %v", err)
	}
	if got != cfg.Storage.S3BucketLive {
		t.Fatalf("backfillBucket = %q, want %q — ch-live-catchup.sh passes no -bucket and must "+
			"keep reading the live tail", got, cfg.Storage.S3BucketLive)
	}
	// ...and the historic range that lands there must not be able to pass.
	if backfillCoverage(2, 1_000_000, 0, got, false) == nil {
		t.Fatal("a historic range resolved to the live bucket streamed zero ledgers and still " +
			"reported success — the wrong-bucket defect is not closed")
	}
}

// TestBackfillBucket_ExplicitOverrideAlwaysWins — every runbook that matters
// passes -bucket (scripts/ops/ch-full-backfill.sh sets BUCKET=galexie-archive);
// resolution must never second-guess it.
func TestBackfillBucket_ExplicitOverrideAlwaysWins(t *testing.T) {
	cfg := testBackfillConfig(60_000_000)
	for _, tc := range []struct{ from, to uint32 }{
		{2, 1_000_000},           // below the seam
		{61_000_000, 62_000_000}, // above it
		{59_000_000, 61_000_000}, // straddling it
	} {
		got, err := backfillBucket(cfg, "some-other-bucket", tc.from, tc.to)
		if err != nil {
			t.Fatalf("[%d,%d]: override errored: %v", tc.from, tc.to, err)
		}
		if got != "some-other-bucket" {
			t.Errorf("[%d,%d]: override = %q, want %q", tc.from, tc.to, got, "some-other-bucket")
		}
	}
}

// TestBackfillBucket_SeamAware: with ingestion.live_seam_ledger set, the range picks the bucket; a range spanning the
// seam is an error. One walk reads one bucket, so either choice would silently drop the ledgers on the other side.
func TestBackfillBucket_SeamAware(t *testing.T) {
	const seam = uint32(60_000_000)
	cfg := testBackfillConfig(seam)

	if got, err := backfillBucket(cfg, "", 2, seam-1); err != nil || got != "galexie-archive" {
		t.Errorf("below the seam = (%q, %v), want (galexie-archive, nil)", got, err)
	}
	if got, err := backfillBucket(cfg, "", seam, seam+1000); err != nil || got != "galexie-live" {
		t.Errorf("at/above the seam = (%q, %v), want (galexie-live, nil)", got, err)
	}
	got, err := backfillBucket(cfg, "", seam-1, seam+1)
	if err == nil {
		t.Fatalf("a range straddling the seam resolved to %q instead of erroring — "+
			"one of the two sides would be silently skipped", got)
	}
	if !strings.Contains(err.Error(), "straddle") || !strings.Contains(err.Error(), "60000000") {
		t.Errorf("straddle error must name the seam, got: %v", err)
	}
}

// TestBackfillCoverage_ZeroLedgersIsAHardError: ch-backfill must not exit 0 after streaming
// ZERO ledgers of a nonzero request. ch-full-backfill.sh banks the window in its resume state
// only on exit 0, so a vacuous success removes the window from the backfill permanently.
func TestBackfillCoverage_ZeroLedgersIsAHardError(t *testing.T) {
	err := backfillCoverage(2, 1_000_000, 0, "galexie-live", false)
	if err == nil {
		t.Fatal("backfillCoverage(streamed=0) returned nil — ch-backfill would exit 0 having " +
			"written nothing, and ch-full-backfill.sh would bank [2,1000000] as DONE")
	}
	for _, want := range []string{"ZERO", "1000000", "galexie-live"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error must name %q so the operator sees which bucket was read; got: %v", want, err)
		}
	}
}

// TestBackfillCoverage_PartialWalkIsAHardError: the contract is "[from,to] is now in
// ClickHouse". A short count means missing objects or failed per-ledger extraction
// (chBackfillChunk logs and skips those), so the window must not be banked.
func TestBackfillCoverage_PartialWalkIsAHardError(t *testing.T) {
	err := backfillCoverage(1_000_000, 1_000_999, 900, "galexie-archive", false)
	if err == nil {
		t.Fatal("backfillCoverage(streamed=900, want=1000) returned nil — a 100-ledger hole " +
			"would be recorded as a completed window")
	}
	if !strings.Contains(err.Error(), "900 of 1000") || !strings.Contains(err.Error(), "100 ledgers are missing") {
		t.Errorf("error must state the shortfall exactly, got: %v", err)
	}
}

// TestBackfillCoverage_InterruptedRunIsNotADoneWindow — a SIGINT'd walk
// currently unwinds through `errors.Is(walkErr, context.Canceled)` and
// returns nil. A partially-walked window is not a done window.
func TestBackfillCoverage_InterruptedRunIsNotADoneWindow(t *testing.T) {
	err := backfillCoverage(1_000_000, 1_000_999, 1000, "galexie-archive", true)
	if err == nil {
		t.Fatal("an interrupted run reported success — Ctrl-C would bank the window")
	}
	if !strings.Contains(err.Error(), "INTERRUPTED") {
		t.Errorf("error must say it was interrupted, got: %v", err)
	}
}

// TestBackfillCoverage_FullWalkPasses — the fix must not turn a genuinely
// complete window into a failure.
func TestBackfillCoverage_FullWalkPasses(t *testing.T) {
	if err := backfillCoverage(1_000_000, 1_000_999, 1000, "galexie-archive", false); err != nil {
		t.Fatalf("a complete walk must pass, got: %v", err)
	}
	if err := backfillCoverage(5, 5, 1, "galexie-archive", false); err != nil {
		t.Fatalf("a single-ledger walk must pass, got: %v", err)
	}
}

// TestChangesOnlyExtract_KeepsCommitMarkerAndChangesOnly fills every slice
// field of LedgerExtract by reflection, so a table added later is covered:
// -changes-only must write it nowhere.
func TestChangesOnlyExtract_KeepsCommitMarkerAndChangesOnly(t *testing.T) {
	var in clickhouse.LedgerExtract
	v := reflect.ValueOf(&in).Elem()
	for i := 0; i < v.NumField(); i++ {
		if f := v.Field(i); f.Kind() == reflect.Slice {
			f.Set(reflect.MakeSlice(f.Type(), 1, 1))
		}
	}
	in.Ledger.LedgerSeq = 58_762_517
	in.Changes[0].LedgerSeq = 58_762_517

	out := changesOnlyExtract(in)

	if out.Ledger != in.Ledger {
		t.Fatalf("ledgers row changed: got %+v, want %+v — it is the commit marker and must be written", out.Ledger, in.Ledger)
	}
	if !reflect.DeepEqual(out.Changes, in.Changes) {
		t.Fatalf("Changes = %+v, want %+v", out.Changes, in.Changes)
	}
	ov := reflect.ValueOf(out)
	for i := 0; i < ov.NumField(); i++ {
		name := ov.Type().Field(i).Name
		if f := ov.Field(i); f.Kind() == reflect.Slice && name != "Changes" && f.Len() != 0 {
			t.Errorf("%s kept %d row(s); -changes-only must drop every table but ledgers and ledger_entry_changes", name, f.Len())
		}
	}
	if len(in.Txs) != 1 {
		t.Error("changesOnlyExtract mutated its input")
	}
}

// Every int counter on LedgerExtract is an undercount the ledger is written despite; a run that hit any must not exit 0,
// so a counter added later fails here until extractLoss.record names it.
func TestExtractLoss_EveryUndercountFailsTheRun(t *testing.T) {
	typ := reflect.TypeOf(clickhouse.LedgerExtract{})
	counters := 0
	for i := 0; i < typ.NumField(); i++ {
		if typ.Field(i).Type.Kind() != reflect.Int {
			continue
		}
		counters++
		var ext clickhouse.LedgerExtract
		reflect.ValueOf(&ext).Elem().Field(i).SetInt(2)
		var loss extractLoss
		if !loss.record(ext, scopeAll) {
			t.Errorf("%s=2 not recorded as a read undercount", typ.Field(i).Name)
		}
		err := loss.err()
		if err == nil || !strings.Contains(err.Error(), "=2") || !strings.Contains(err.Error(), "1 ledger(s)") {
			t.Errorf("%s=2: err = %v, want a run failure naming the count", typ.Field(i).Name, err)
		}
	}
	if counters < 6 {
		t.Fatalf("found %d int counters on LedgerExtract, want >= 6 — the reflection no longer sees them", counters)
	}

	var clean extractLoss
	if clean.record(clickhouse.LedgerExtract{}, scopeAll) || clean.err() != nil {
		t.Error("a clean extract failed the run")
	}
	var changes extractLoss
	if changes.record(clickhouse.LedgerExtract{TxEventReadErrors: 1, SorobanFeeMetaUnsupported: 1, InvocationEventsMalformed: 1}, scopeChanges) || changes.err() != nil {
		t.Error("-changes-only failed on event or call undercounts it never writes")
	}
	var unreadTx extractLoss
	if !unreadTx.record(clickhouse.LedgerExtract{TxReadErrors: 1}, scopeChanges) || unreadTx.err() == nil {
		t.Error("-changes-only passed a ledger with an unreadable tx, whose entry changes were never walked")
	}
	if !changes.record(clickhouse.LedgerExtract{EntryMetaUnsupported: 1}, scopeChanges) || changes.err() == nil {
		t.Error("-changes-only passed a ledger whose entry changes were skipped")
	}
}

func TestExtractLoss_InvocationsOnlyScope(t *testing.T) {
	var other extractLoss
	if other.record(clickhouse.LedgerExtract{EntryMetaUnsupported: 1, TxEventReadErrors: 1, EvictedKeysUnreadable: 1}, scopeInvocations) || other.err() != nil {
		t.Error("-invocations-only failed on undercounts of tables it never writes")
	}
	for _, ext := range []clickhouse.LedgerExtract{{InvocationEventsMalformed: 1}, {TxReadErrors: 1}} {
		var loss extractLoss
		if !loss.record(ext, scopeInvocations) || loss.err() == nil {
			t.Errorf("-invocations-only passed %+v, whose calls are short", ext)
		}
	}
}

func TestInvocationsOnlyExtract_KeepsCommitMarkerAndCallsOnly(t *testing.T) {
	var in clickhouse.LedgerExtract
	v := reflect.ValueOf(&in).Elem()
	for i := 0; i < v.NumField(); i++ {
		if f := v.Field(i); f.Kind() == reflect.Slice {
			f.Set(reflect.MakeSlice(f.Type(), 1, 1))
		}
	}
	in.Ledger = clickhouse.LedgerRow{LedgerSeq: 60_000_000, InvocationCount: 3}
	out := scopeInvocations.trim(in)
	if out.Ledger != in.Ledger || !reflect.DeepEqual(out.Invocations, in.Invocations) {
		t.Fatalf("trim lost the ledgers row or the calls: %+v", out)
	}
	ov := reflect.ValueOf(out)
	for i := 0; i < ov.NumField(); i++ {
		name := ov.Type().Field(i).Name
		if f := ov.Field(i); f.Kind() == reflect.Slice && name != "Invocations" && f.Len() != 0 {
			t.Errorf("%s kept %d row(s); -invocations-only must drop every table but ledgers and contract_invocations", name, f.Len())
		}
	}
	if got := scopeAll.trim(in); !reflect.DeepEqual(got, in) {
		t.Error("a full backfill dropped rows")
	}
	if _, err := backfillScopeOf(true, true); err == nil {
		t.Error("-changes-only with -invocations-only was accepted")
	}
}

func TestAdvanceInvocationsAfterWalk(t *testing.T) {
	orig := advanceInvocationsWatermark
	t.Cleanup(func() { advanceInvocationsWatermark = orig })
	var calls [][2]uint32
	result := error(nil)
	advanceInvocationsWatermark = func(_ context.Context, _ string, from, thru uint32) (uint64, error) {
		calls = append(calls, [2]uint32{from, thru})
		return 0, result
	}
	rangePlan := backfillPlan{lo: 50_457_424, hi: 50_957_423}
	ctx := context.Background()

	if err := advanceInvocationsAfterWalk(ctx, "x", scopeChanges, rangePlan); err != nil || len(calls) != 0 {
		t.Fatalf("-changes-only touched the watermark: %v %v", err, calls)
	}
	if err := advanceInvocationsAfterWalk(ctx, "x", scopeInvocations, backfillPlan{lo: 1, hi: 2, keep: map[uint32]struct{}{1: {}}}); err != nil || len(calls) != 0 {
		t.Fatalf("a -ledgers run touched the watermark: %v %v", err, calls)
	}
	for _, scope := range []backfillScope{scopeInvocations, scopeAll} {
		calls = nil
		if err := advanceInvocationsAfterWalk(ctx, "x", scope, rangePlan); err != nil || len(calls) != 1 || calls[0] != [2]uint32{50_457_424, 50_957_423} {
			t.Fatalf("scope %d: err %v calls %v", scope, err, calls)
		}
	}
	result = fmt.Errorf("wrap: %w", clickhouse.ErrEntryHistorySkippedPrefix)
	if err := advanceInvocationsAfterWalk(ctx, "x", scopeInvocations, rangePlan); err != nil {
		t.Fatalf("a refused advance failed the run: %v", err)
	}
	result = errors.New("dial tcp: refused")
	if err := advanceInvocationsAfterWalk(ctx, "x", scopeInvocations, rangePlan); err == nil {
		t.Fatal("a lake error passed")
	}
}

// -invocations-only must not write a commit marker for a ledger whose other tables were never derived.
func TestRequireDerivedLedgers(t *testing.T) {
	orig := invocationsLedgersHeld
	t.Cleanup(func() { invocationsLedgersHeld = orig })
	held := map[uint32]time.Time{10: {}, 11: {}, 12: {}}
	invocationsLedgersHeld = func(_ context.Context, _ string, seqs []uint32) (map[uint32]time.Time, error) {
		out := map[uint32]time.Time{}
		for _, s := range seqs {
			if v, ok := held[s]; ok {
				out[s] = v
			}
		}
		return out, nil
	}
	ctx := context.Background()
	if err := requireDerivedLedgers(ctx, "x", scopeInvocations, backfillPlan{lo: 10, hi: 12}, false); err != nil {
		t.Fatalf("all held: %v", err)
	}
	gap := backfillPlan{lo: 10, hi: 13}
	if err := requireDerivedLedgers(ctx, "x", scopeInvocations, gap, false); err == nil || !strings.Contains(err.Error(), "first 13") {
		t.Fatalf("ledger 13 has no row: err = %v", err)
	}
	if err := requireDerivedLedgers(ctx, "x", scopeInvocations, backfillPlan{lo: 10, hi: 20, keep: map[uint32]struct{}{10: {}, 12: {}}}, false); err != nil {
		t.Fatalf("targeted plan over held ledgers: %v", err)
	}
	if requireDerivedLedgers(ctx, "x", scopeAll, gap, false) != nil || requireDerivedLedgers(ctx, "x", scopeInvocations, gap, true) != nil {
		t.Fatal("only an -invocations-only write is guarded")
	}
}

// Any contract can emit a mint/burn/clawback topic, so a skipped supply body (an NFT's u32 mint, or a token-shaped map whose amount is
// not an i128) is reported in the summary and never fails the run.
func TestExtractLoss_SupplySkipsNeverFailTheRun(t *testing.T) {
	var loss extractLoss
	if loss.record(clickhouse.LedgerExtract{SupplyFlowSkips: map[string]int{clickhouse.SupplySkipNotTokenShaped: 1}}, scopeAll) {
		t.Error("a not-token-shaped supply body was recorded as a read undercount")
	}
	if loss.record(clickhouse.LedgerExtract{SupplyFlowSkips: map[string]int{clickhouse.SupplySkipAmountNotI128: 2}}, scopeAll) {
		t.Error("a token-shaped amount decode failure was recorded as a read undercount")
	}
	if err := loss.err(); err != nil || loss.ledgers != 0 || len(loss.kinds) != 0 {
		t.Fatalf("err = %v, ledgers = %d, kinds = %v; want a clean run", err, loss.ledgers, loss.kinds)
	}
	want := "amount_not_i128=2 not_token_shaped=1"
	if got := loss.supplySkipSummary(); !strings.HasSuffix(got, want) {
		t.Errorf("summary = %q, want it to end %q", got, want)
	}
	var clean extractLoss
	if got := clean.supplySkipSummary(); got != "" {
		t.Errorf("clean run summary = %q, want empty", got)
	}
}

// TestWindowedCHBackfills_RefuseImplicitFullRun: every windowed ClickHouse backfill refuses a bare invocation (no
// -from/-to/-full) rather than starting the whole ledger-2..tip history outside run-heavy-job.sh. The refusal fires
// before any connection, so no live lake is needed.
func TestWindowedCHBackfills_RefuseImplicitFullRun(t *testing.T) {
	cases := []struct {
		name string
		run  func(args []string) error
	}{
		{"ch-contract-ledgers-backfill", chContractLedgersBackfill},
		{"ch-instance-backfill", chInstanceBackfill},
		{"ch-txindex-backfill", func(args []string) error {
			_, err := parseTxIndexBackfillFlags(args)
			return err
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.run([]string{"-write"})
			if err == nil {
				t.Fatalf("%s: bare invocation (no -from/-to/-full) was accepted — it must refuse the implicit full-history backfill", tc.name)
			}
			if !strings.Contains(err.Error(), "full-history") {
				t.Fatalf("%s: refusal error should explain the full-history footgun, got: %v", tc.name, err)
			}
		})
	}
}

// TestChParticipantBackfill_FailureIsNotReportedDone: a failed backfill must not print the "done - wrote N rows" line,
// or the operator would take it for a finished run. A closed ClickHouse port fails it at once; the bound resolves from a
// stub.
func TestChParticipantBackfill_FailureIsNotReportedDone(t *testing.T) {
	stubLakeContiguousThrough(t, 10)
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	orig := os.Stderr
	os.Stderr = w
	runErr := chParticipantBackfill([]string{"-ch-addr", "127.0.0.1:1", "-from", "2", "-to", "10"})
	os.Stderr = orig
	_ = w.Close()
	out, _ := io.ReadAll(r)

	if runErr == nil {
		t.Fatal("expected an error against an unreachable ClickHouse")
	}
	if strings.Contains(string(out), "done —") {
		t.Errorf("failed run printed the completion line:\n%s", out)
	}
	if !strings.Contains(string(out), "FAILED") {
		t.Errorf("failed run must say it FAILED:\n%s", out)
	}
}

// TestChops_RequireAStatedMode: a run naming neither -write nor -dry-run refuses before loading config,
// otherwise a write-by-default caller (the ch-live-catchup.sh timer, a completeness timer) would preview
// and exit 0 silently. Either mode must parse and reach config load.
func TestChops_RequireAStatedMode(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "absent.toml")
	cases := []struct {
		name string
		run  func(args []string) error
		base []string
		past string // substring the post-gate error carries once the mode is accepted
	}{
		{"ch-backfill", chBackfill, []string{"-config", cfgPath, "-from", "2", "-to", "3"}, "absent.toml"},
		// -changes-only is not a mode: alone it must still refuse
		{"ch-backfill -changes-only", chBackfill, []string{"-config", cfgPath, "-from", "2", "-to", "3", "-changes-only"}, "absent.toml"},
		{"compute-completeness", computeCompleteness, []string{"-config", cfgPath, "-ch", "-pass"}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.run(tc.base); !errors.Is(err, opsutil.ErrWriteModeUnstated) {
				t.Fatalf("no mode flag: err = %v, want opsutil.ErrWriteModeUnstated", err)
			}
			for _, mode := range []string{"-write", "-dry-run"} {
				err := tc.run(append(append([]string{}, tc.base...), mode))
				if err == nil || errors.Is(err, opsutil.ErrWriteModeUnstated) || !strings.Contains(err.Error(), tc.past) {
					t.Errorf("%s: err = %v, want the mode accepted and the run to reach config load", mode, err)
				}
			}
		})
	}
}

// Skips a backfill records must reach the heartbeat so the ops-job rule covers it; every reason is present at 0 from the first sample.
func TestBackfillProgress_SupplySkipsReachHeartbeat(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ops_job_ch_backfill.prom")
	prog := newBackfillProgress(path)
	read := func() string {
		raw, err := os.ReadFile(path) //nolint:gosec // test-controlled temp path
		if err != nil {
			t.Fatalf("heartbeat textfile not written: %v", err)
		}
		return string(raw)
	}
	series := func(reason string) string {
		return `stellarindex_ops_job_skipped_total{ops_job="ch-backfill",reason="` + reason + `"} `
	}
	first := read()
	for _, reason := range clickhouse.SupplySkipReasons {
		if got := gaugeValue(t, first, series(reason)); got != "0" {
			t.Errorf("first heartbeat skipped_total{reason=%s} = %s, want 0", reason, got)
		}
	}

	prog.record(0, 100, map[string]int{clickhouse.SupplySkipAmountNotI128: 2})
	prog.record(1, 101, map[string]int{clickhouse.SupplySkipAmountNotI128: 1, clickhouse.SupplySkipNotTokenShaped: 4})
	prog.markOK()
	prog.stop()

	body := read()
	for reason, want := range map[string]string{"amount_not_i128": "3", "not_token_shaped": "4", "body_unparseable": "0"} {
		if got := gaugeValue(t, body, series(reason)); got != want {
			t.Errorf("skipped_total{reason=%s} = %s, want %s", reason, got, want)
		}
	}
}

// A re-derive over a trimmed archive range must read through to the cold tier; the live tail never does.
func TestBackfillStreamConfig_ArchiveReadsThroughToCold(t *testing.T) {
	cfg := testBackfillConfig(0)
	cfg.Storage.S3ColdEndpoint = "https://s3.us-east-2.amazonaws.com"
	cfg.Storage.S3ColdRegion = "us-east-2"
	cfg.Storage.S3ColdBucketArchive = "aws-public-blockchain/v1.1/stellar/ledgers/pubnet"

	archive := backfillStreamConfig(cfg, cfg.Storage.S3BucketArchive, 3)
	if archive.ColdDataStore.Type == "" || archive.ColdDataStoreFactory == nil {
		t.Fatalf("archive walk has no cold tier: %+v", archive.ColdDataStore)
	}
	if got := archive.ColdDataStore.Params["destination_bucket_path"]; got != cfg.Storage.S3ColdBucketArchive {
		t.Errorf("cold bucket = %q, want %q", got, cfg.Storage.S3ColdBucketArchive)
	}
	if live := backfillStreamConfig(cfg, cfg.Storage.S3BucketLive, 3); live.ColdDataStore.Type != "" {
		t.Errorf("live walk got a cold tier: %+v", live.ColdDataStore)
	}
}

// ch-gate certifies ranges the trimmer may already have moved to cold storage, so its walk reads through as ch-backfill's does.
func TestGateStreamConfig_ArchiveReadsThroughToCold(t *testing.T) {
	cfg := testBackfillConfig(0)
	cfg.Storage.S3ColdEndpoint = "https://s3.us-east-2.amazonaws.com"
	cfg.Storage.S3ColdRegion = "us-east-2"
	cfg.Storage.S3ColdBucketArchive = "aws-public-blockchain/v1.1/stellar/ledgers/pubnet"

	archive := gateStreamConfig(cfg, cfg.Storage.S3BucketArchive)
	if archive.ColdDataStore.Type == "" || archive.ColdDataStoreFactory == nil {
		t.Fatalf("gate archive walk has no cold tier: %+v", archive.ColdDataStore)
	}
	if got := archive.ColdDataStore.Params["destination_bucket_path"]; got != cfg.Storage.S3ColdBucketArchive {
		t.Errorf("cold bucket = %q, want %q", got, cfg.Storage.S3ColdBucketArchive)
	}
	if live := gateStreamConfig(cfg, cfg.Storage.S3BucketLive); live.ColdDataStore.Type != "" {
		t.Errorf("gate live walk got a cold tier: %+v", live.ColdDataStore)
	}
}

// unextractableLCM is a ledger whose tx set holds an envelope of no known type: the SDK reader constructor cannot hash
// it, so clickhouse.ExtractLedger returns an error for the whole ledger.
func unextractableLCM(seq uint32) sdkxdr.LedgerCloseMeta {
	lcm := targetedLCM(seq, false)
	lcm.V0.TxSet.Txs = []sdkxdr.TransactionEnvelope{{Type: sdkxdr.EnvelopeType(99)}}
	return lcm
}

// An extract failure must end the run non-zero, name the ledger, and leave nothing past it written or counted, in every
// scope; the ledgers before it are written but the run is not certified (markOK never runs).
func TestRunBackfillWalk_ExtractFailureStopsAtTheLedger(t *testing.T) {
	const lo, bad, hi = 10, 12, 14
	for name, scope := range map[string]backfillScope{"all": scopeAll, "changes-only": scopeChanges, "invocations-only": scopeInvocations} {
		t.Run(name, func(t *testing.T) {
			if _, err := clickhouse.ExtractLedger(unextractableLCM(bad), "test"); err == nil {
				t.Fatal("fixture: ExtractLedger accepted the unextractable ledger; pick a shape the pinned SDK rejects")
			}
			lake := &fakeGalexie{}
			stream := func(_ context.Context, _ ledgerstream.Config, from, to uint32, cb func(sdkxdr.LedgerCloseMeta) error) error {
				for s := from; s <= to; s++ {
					lcm := targetedLCM(s, false)
					if s == bad {
						lcm = unextractableLCM(s)
					}
					if err := cb(lcm); err != nil {
						return err
					}
				}
				return nil
			}
			plan, err := resolveBackfillPlan(lo, hi, "", 1)
			if err != nil {
				t.Fatal(err)
			}
			prog := newBackfillProgress(filepath.Join(t.TempDir(), "hb.prom"))
			var recorded []uint32
			w := backfillWorker{
				stream: stream, openSink: func(context.Context) (extractSink, error) { return lake, nil },
				passphrase: "test", scope: scope, plan: plan, loss: &extractLoss{},
				logProgress: func(i int, seq uint32, skips map[string]int) {
					recorded = append(recorded, seq)
					prog.record(i, seq, skips)
				},
			}
			werr := runBackfillWalk(context.Background(), w, assignRanges(plan.ranges, 1), "bucket", prog, false)
			if werr == nil {
				t.Fatal("run with an unextractable ledger returned success")
			}
			if !strings.Contains(werr.Error(), fmt.Sprintf("extract ledger %d", bad)) {
				t.Errorf("error does not name ledger %d: %v", bad, werr)
			}
			var written []uint32
			for _, e := range lake.written {
				written = append(written, e.Ledger.LedgerSeq)
			}
			if want := []uint32{10, 11}; !reflect.DeepEqual(written, want) || !reflect.DeepEqual(recorded, want) {
				t.Errorf("written %v, recorded %v; want both %v (nothing at or past ledger %d)", written, recorded, want, bad)
			}
			if prog.ok {
				t.Error("progress marked OK: the heartbeat would report a successful run")
			}
		})
	}
}
