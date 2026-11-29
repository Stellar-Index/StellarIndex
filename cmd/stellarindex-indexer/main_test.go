package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	io_prom_dto "github.com/prometheus/client_model/go"
	sdkxdr "github.com/stellar/go-stellar-sdk/xdr"

	v1 "github.com/Stellar-Index/StellarIndex/internal/api/v1"
	"github.com/Stellar-Index/StellarIndex/internal/archivecompleteness"
	"github.com/Stellar-Index/StellarIndex/internal/astguard"
	"github.com/Stellar-Index/StellarIndex/internal/canonical"
	"github.com/Stellar-Index/StellarIndex/internal/consumer"
	"github.com/Stellar-Index/StellarIndex/internal/currency"
	"github.com/Stellar-Index/StellarIndex/internal/dispatcher"
	"github.com/Stellar-Index/StellarIndex/internal/hashdb"
	"github.com/Stellar-Index/StellarIndex/internal/obs"
	"github.com/Stellar-Index/StellarIndex/internal/obstest"
	"github.com/Stellar-Index/StellarIndex/internal/pipeline"
	"github.com/Stellar-Index/StellarIndex/internal/storage/clickhouse"
)

func TestProcessAndPersistCursor_ReturnsDispatcherErrorBeforeCursorWrite(t *testing.T) {
	t.Parallel()

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	disp := dispatcher.New()
	events := make(chan consumer.Event)
	defer close(events)

	store := &fakeCursorWriter{}
	marks := pipeline.NewLedgerMarks(41)
	cursor := &durableCursor{
		store: store, marks: marks, logger: logger, written: 41,
		accountObserverActive: true, classicObserverActive: true,
	}
	err := processAndPersistCursor(
		context.Background(),
		disp,
		events,
		nil,
		logger,
		invalidLedgerCloseMeta(42),
		"not-a-real-network-passphrase",
		marks,
		cursor,
	)
	if err == nil {
		t.Fatal("expected dispatcher/build-reader error for invalid ledger meta")
	}
	if store.cursor != 0 || store.account != 0 || store.classic != 0 {
		t.Fatalf("a rejected ledger wrote cursor=%d account=%d classic=%d, want no writes", store.cursor, store.account, store.classic)
	}
}

func TestRecordCursorMetric_UsesSingleLabelCardinality(t *testing.T) {
	t.Parallel()

	// The live cursor gauge has one `source` label; this pins the write path to that cardinality (a mismatch panics).
	recordCursorMetric(123)
}

func TestEmitDiscoveryDropMetricDelta_AddsOnlyNewDrops(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	before := testutil.ToFloat64(obs.DiscoveryDroppedHitsTotal)

	last := emitDiscoveryDropMetricDelta(2, 5, logger)
	if last != 5 {
		t.Fatalf("last = %d, want 5", last)
	}
	mid := testutil.ToFloat64(obs.DiscoveryDroppedHitsTotal)
	if got := mid - before; got != 3 {
		t.Fatalf("counter delta after first emit = %v, want 3", got)
	}

	last = emitDiscoveryDropMetricDelta(last, 5, logger)
	if last != 5 {
		t.Fatalf("last after no-op emit = %d, want 5", last)
	}
	after := testutil.ToFloat64(obs.DiscoveryDroppedHitsTotal)
	if got := after - mid; got != 0 {
		t.Fatalf("counter delta after second emit = %v, want 0", got)
	}
}

// An alerting supply skip names its contract in the log once per process, and the distinct set is capped.
func TestRecordCHLiveSinkUndercount_NamesSkipContractOnce(t *testing.T) {
	orig := supplySkipLogged
	supplySkipLogged = &firstSightings{seen: map[[2]string]struct{}{}, limit: 2}
	t.Cleanup(func() { supplySkipLogged = orig })
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, nil))
	sample := func(c string) clickhouse.LedgerExtract {
		return clickhouse.LedgerExtract{
			Ledger:                clickhouse.LedgerRow{LedgerSeq: 65648178},
			SupplyFlowSkips:       map[string]int{"amount_not_i128": 1},
			SupplyFlowSkipSamples: []clickhouse.SupplySkipSample{{ContractID: c, Reason: "amount_not_i128", TxHash: "f9b5"}},
		}
	}
	for _, c := range []string{"CONE", "CONE", "CTWO", "CTHREE"} {
		recordCHLiveSinkUndercount(sample(c), logger)
	}
	out := buf.String()
	if strings.Count(out, "contract=CONE") != 1 || !strings.Contains(out, "contract=CTWO") || strings.Contains(out, "CTHREE") {
		t.Fatalf("want CONE once, CTWO, and nothing past the cap; got:\n%s", out)
	}
	if !strings.Contains(out, "reason=amount_not_i128") || !strings.Contains(out, "ledger=65648178") || !strings.Contains(out, "tx=f9b5") {
		t.Errorf("line lacks reason/ledger/tx: %s", out)
	}
}

// TestRecordCHLiveSinkUndercount_AddsErrorCountsToMetric: a non-zero LedgerExtract undercount must add its exact count,
// not just a per-ledger flag, to obs.ChLiveSinkReadUndercountTotal rather than appear only as a WARN log.
func TestRecordCHLiveSinkUndercount_AddsErrorCountsToMetric(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	before := map[string]float64{
		"tx_read_errors":         testutil.ToFloat64(obs.ChLiveSinkReadUndercountTotal.WithLabelValues("tx_read_errors")),
		"tx_event_read_errors":   testutil.ToFloat64(obs.ChLiveSinkReadUndercountTotal.WithLabelValues("tx_event_read_errors")),
		"entry_meta_unsupported": testutil.ToFloat64(obs.ChLiveSinkReadUndercountTotal.WithLabelValues("entry_meta_unsupported")),
		"soroban_fee_meta_unsupported": testutil.ToFloat64(
			obs.ChLiveSinkReadUndercountTotal.WithLabelValues("soroban_fee_meta_unsupported")),
		"evicted_keys_unreadable": testutil.ToFloat64(
			obs.ChLiveSinkReadUndercountTotal.WithLabelValues("evicted_keys_unreadable")),
		"entry_changes_unencodable": testutil.ToFloat64(
			obs.ChLiveSinkReadUndercountTotal.WithLabelValues("entry_changes_unencodable")),
		"invocation_events_malformed": testutil.ToFloat64(
			obs.ChLiveSinkReadUndercountTotal.WithLabelValues("invocation_events_malformed")),
	}

	ext := clickhouse.LedgerExtract{
		Ledger:                    clickhouse.LedgerRow{LedgerSeq: 999},
		TxReadErrors:              2,
		TxEventReadErrors:         3,
		EntryMetaUnsupported:      1,
		SorobanFeeMetaUnsupported: 4,
		EvictedKeysUnreadable:     1,
		EntryChangesUnencodable:   5,
		InvocationEventsMalformed: 8,
		SupplyFlowSkips:           map[string]int{"not_token_shaped": 6, "amount_not_i128": 7},
	}
	skipBefore := map[string]float64{}
	for _, r := range []string{"not_token_shaped", "amount_not_i128"} {
		skipBefore[r] = testutil.ToFloat64(obs.SupplyFlowSkippedTotal.WithLabelValues(r))
	}
	recordCHLiveSinkUndercount(ext, logger)

	want := map[string]float64{
		"tx_read_errors":               before["tx_read_errors"] + 2,
		"tx_event_read_errors":         before["tx_event_read_errors"] + 3,
		"entry_meta_unsupported":       before["entry_meta_unsupported"] + 1,
		"soroban_fee_meta_unsupported": before["soroban_fee_meta_unsupported"] + 4,
		"evicted_keys_unreadable":      before["evicted_keys_unreadable"] + 1,
		"entry_changes_unencodable":    before["entry_changes_unencodable"] + 5,
		"invocation_events_malformed":  before["invocation_events_malformed"] + 8,
	}
	for kind, w := range want {
		if got := testutil.ToFloat64(obs.ChLiveSinkReadUndercountTotal.WithLabelValues(kind)); got != w {
			t.Fatalf("kind %s: counter = %v, want %v", kind, got, w)
		}
	}
	// Supply skips go to their own reason-labelled counter, never the undercount one, and are metered on an otherwise clean ledger.
	recordCHLiveSinkUndercount(clickhouse.LedgerExtract{SupplyFlowSkips: map[string]int{"not_token_shaped": 1}}, logger)
	for r, add := range map[string]float64{"not_token_shaped": 7, "amount_not_i128": 7} {
		if got := testutil.ToFloat64(obs.SupplyFlowSkippedTotal.WithLabelValues(r)); got != skipBefore[r]+add {
			t.Errorf("supply skip %s: counter = %v, want %v", r, got, skipBefore[r]+add)
		}
	}
}

// TestRecordLedgerIngestCensusSkip_AddsErrorCountsToMetric pins the
// second consumer: the ledger_ingest_log substrate-gap path must
// feed the metric, not only the log.
func TestRecordLedgerIngestCensusSkip_AddsErrorCountsToMetric(t *testing.T) {
	before := map[string]float64{
		"tx_read_errors_census":       testutil.ToFloat64(obs.ChLiveSinkReadUndercountTotal.WithLabelValues("tx_read_errors_census")),
		"tx_event_read_errors_census": testutil.ToFloat64(obs.ChLiveSinkReadUndercountTotal.WithLabelValues("tx_event_read_errors_census")),
	}

	recordLedgerIngestCensusSkip(dispatcher.Census{TxReadErrors: 4, TxEventReadErrors: 5})

	if got, want := testutil.ToFloat64(obs.ChLiveSinkReadUndercountTotal.WithLabelValues("tx_read_errors_census")), before["tx_read_errors_census"]+4; got != want {
		t.Fatalf("tx_read_errors_census = %v, want %v", got, want)
	}
	if got, want := testutil.ToFloat64(obs.ChLiveSinkReadUndercountTotal.WithLabelValues("tx_event_read_errors_census")), before["tx_event_read_errors_census"]+5; got != want {
		t.Fatalf("tx_event_read_errors_census = %v, want %v", got, want)
	}
}

// TestRecordLedgerIngest_CensusReadErrorsMeterUndercount: two TxProcessing entries matching no envelope are two reader
// errors, so the row is skipped (nil store untouched) and the counter moves by 2.
func TestRecordLedgerIngest_CensusReadErrorsMeterUndercount(t *testing.T) {
	counter := obs.ChLiveSinkReadUndercountTotal.WithLabelValues("tx_read_errors_census")
	before := testutil.ToFloat64(counter)

	lcm := sdkxdr.LedgerCloseMeta{
		V: 1,
		V1: &sdkxdr.LedgerCloseMetaV1{
			LedgerHeader: sdkxdr.LedgerHeaderHistoryEntry{
				Header: sdkxdr.LedgerHeader{LedgerSeq: 777},
			},
			TxSet: sdkxdr.GeneralizedTransactionSet{
				V:       1,
				V1TxSet: &sdkxdr.TransactionSetV1{},
			},
			TxProcessing: make([]sdkxdr.TransactionResultMeta, 2),
		},
	}
	recordLedgerIngest(context.Background(), nil, slog.New(slog.NewTextHandler(io.Discard, nil)), lcm, "Test SDF Network ; September 2015")

	if got := testutil.ToFloat64(counter); got != before+2 {
		t.Fatalf("tx_read_errors_census = %v, want %v", got, before+2)
	}
}

// TestAggregatorPairsFromCatalogue_ReportsSkippedTickers pins that a ticker whose coingecko_id
// canonical.NewCryptoAsset rejects is excluded from the pair set and surfaced (gauge plus warn
// log naming it), not silently dropped.
func TestAggregatorPairsFromCatalogue_ReportsSkippedTickers(t *testing.T) {
	y := `verified_currencies:
  - ticker: BTC
    slug: btc
    name: Bitcoin
    class: crypto
    coingecko_id: bitcoin
    reference_only: true
  - ticker: ZZZFAKE
    slug: zzzfake
    name: Not On The Allow-list
    class: crypto
    coingecko_id: zzzfake-coin
    reference_only: true
`
	cat, err := currency.LoadFromBytes([]byte(y))
	if err != nil {
		t.Fatalf("LoadFromBytes: %v", err)
	}

	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, nil))

	pairs := aggregatorPairsFromCatalogue(cat, logger)

	// BTC is allow-listed: 3 fiat pairs (USD/EUR/GBP). ZZZFAKE must
	// not appear anywhere in the result.
	if len(pairs) != 3 {
		t.Fatalf("pairs = %d, want 3 (BTC only)", len(pairs))
	}
	for _, p := range pairs {
		if p.Base.Code == "ZZZFAKE" {
			t.Fatalf("ZZZFAKE leaked into aggregator pairs: %+v", p)
		}
	}

	if got := testutil.ToFloat64(obs.AggregatorCatalogueTickersSkipped); got != 1 {
		t.Fatalf("AggregatorCatalogueTickersSkipped = %v, want 1", got)
	}

	if !strings.Contains(buf.String(), "ZZZFAKE") {
		t.Fatalf("skip warning missing ticker ZZZFAKE, log = %s", buf.String())
	}
}

// TestMergeAggregatorPairs_SupplementsRatherThanReplaces pins that a catalogue yielding even one
// pair supplements defaultAggregatorPairs() rather than replacing it, so a one-ticker catalogue
// cannot drop every other default ticker from aggregator polling.
func TestMergeAggregatorPairs_SupplementsRatherThanReplaces(t *testing.T) {
	t.Parallel()

	btc, err := canonical.NewCryptoAsset("BTC")
	if err != nil {
		t.Fatalf("NewCryptoAsset(BTC): %v", err)
	}
	usd, err := canonical.NewFiatAsset("USD")
	if err != nil {
		t.Fatalf("NewFiatAsset(USD): %v", err)
	}
	btcUSD, err := canonical.NewPair(btc, usd)
	if err != nil {
		t.Fatalf("NewPair(BTC,USD): %v", err)
	}

	// A catalogue that resolved to exactly one pair (as a catalogue
	// with only one coingecko_id-bearing ticker would).
	catalogue := []canonical.Pair{btcUSD}
	defaults := defaultAggregatorPairs()

	got := mergeAggregatorPairs(catalogue, defaults)

	// XLM/USD is in the hardcoded default set but not in the
	// one-pair catalogue result — it must survive the merge.
	xlm, err := canonical.NewCryptoAsset("XLM")
	if err != nil {
		t.Fatalf("NewCryptoAsset(XLM): %v", err)
	}
	xlmUSD, err := canonical.NewPair(xlm, usd)
	if err != nil {
		t.Fatalf("NewPair(XLM,USD): %v", err)
	}
	var foundXLM bool
	for _, p := range got {
		if p.String() == xlmUSD.String() {
			foundXLM = true
			break
		}
	}
	if !foundXLM {
		t.Fatalf("mergeAggregatorPairs dropped XLM/USD from the hardcoded default set; got %d pairs: %v", len(got), got)
	}

	// No duplicate of the catalogue-supplied BTC/USD pair.
	var btcCount int
	for _, p := range got {
		if p.String() == btcUSD.String() {
			btcCount++
		}
	}
	if btcCount != 1 {
		t.Fatalf("BTC/USD appeared %d times, want exactly 1 (deduped)", btcCount)
	}

	if len(got) != len(defaults) {
		t.Fatalf("merged set = %d pairs, want %d (defaults ∪ catalogue with no new tickers)", len(got), len(defaults))
	}
}

func invalidLedgerCloseMeta(seq uint32) sdkxdr.LedgerCloseMeta {
	component := sdkxdr.TxSetComponent{
		Type: sdkxdr.TxSetComponentTypeTxsetCompTxsMaybeDiscountedFee,
		TxsMaybeDiscountedFee: &sdkxdr.TxSetComponentTxsMaybeDiscountedFee{
			Txs: []sdkxdr.TransactionEnvelope{{}},
		},
	}
	components := []sdkxdr.TxSetComponent{component}
	return sdkxdr.LedgerCloseMeta{
		V: 1,
		V1: &sdkxdr.LedgerCloseMetaV1{
			LedgerHeader: sdkxdr.LedgerHeaderHistoryEntry{
				Header: sdkxdr.LedgerHeader{
					LedgerSeq: sdkxdr.Uint32(seq),
				},
			},
			TxSet: sdkxdr.GeneralizedTransactionSet{
				V: 1,
				V1TxSet: &sdkxdr.TransactionSetV1{
					Phases: []sdkxdr.TransactionPhase{{
						V:            0,
						V0Components: &components,
					}},
				},
			},
		},
	}
}

// validLedgerCloseMeta returns a minimal LCM that survives MarshalBinary, as recordHashdb requires: an empty tx-set
// phase list encodes, whereas a zero-value envelope with an unset union discriminant panics in EncodeTo.
func validLedgerCloseMeta(seq uint32) sdkxdr.LedgerCloseMeta {
	return sdkxdr.LedgerCloseMeta{
		V: 1,
		V1: &sdkxdr.LedgerCloseMetaV1{
			LedgerHeader: sdkxdr.LedgerHeaderHistoryEntry{
				Header: sdkxdr.LedgerHeader{
					LedgerSeq: sdkxdr.Uint32(seq),
				},
			},
			TxSet: sdkxdr.GeneralizedTransactionSet{
				V: 1,
				V1TxSet: &sdkxdr.TransactionSetV1{
					Phases: []sdkxdr.TransactionPhase{},
				},
			},
		},
	}
}

// TestRecordHashdb_OK confirms the happy path: both ok-outcome append metrics advance and lastAppended becomes the
// ledger sequence, which the periodic verify sweep's window computation depends on.
func TestRecordHashdb_OK(t *testing.T) {
	t.Parallel()

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	path := filepath.Join(t.TempDir(), "drift.db")
	db, err := hashdb.Create(path, 500)
	if err != nil {
		t.Fatalf("hashdb.Create: %v", err)
	}
	defer func() { _ = db.Close() }()

	before := testutil.ToFloat64(obs.HashdbAppendTotal.WithLabelValues("ok"))
	beforeDur := obstest.HistogramSampleCount(t, obs.HashdbAppendDurationSeconds, "outcome", "ok")

	var lastAppended atomic.Uint32
	lcm := validLedgerCloseMeta(500)
	recordHashdb(db, lcm, logger, &lastAppended)

	after := testutil.ToFloat64(obs.HashdbAppendTotal.WithLabelValues("ok"))
	if after-before != 1 {
		t.Errorf("HashdbAppendTotal{ok} delta = %v, want 1", after-before)
	}
	afterDur := obstest.HistogramSampleCount(t, obs.HashdbAppendDurationSeconds, "outcome", "ok")
	if afterDur <= beforeDur {
		t.Errorf("HashdbAppendDurationSeconds{ok} sample count did not advance (before=%d after=%d)", beforeDur, afterDur)
	}
	if got := lastAppended.Load(); got != 500 {
		t.Errorf("lastAppended = %d, want 500", got)
	}

	raw, err := lcm.MarshalBinary()
	if err != nil {
		t.Fatalf("MarshalBinary: %v", err)
	}
	got, err := db.Get(500)
	if err != nil {
		t.Fatalf("Get(500) after recordHashdb: %v", err)
	}
	if want := hashdb.Hash(raw); got != want {
		t.Error("hashdb.Get(500) does not match hashdb.Hash(the ledger's marshaled bytes) — recordHashdb hashed the wrong thing")
	}
}

// TestRecordHashdb_AppendErrorIsFailureTolerant pins that a hashdb write failure is logged and counted but never stalls
// ingest: an out-of-range Append bumps the error outcome and leaves lastAppended untouched.
func TestRecordHashdb_AppendErrorIsFailureTolerant(t *testing.T) {
	t.Parallel()

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	path := filepath.Join(t.TempDir(), "drift.db")
	db, err := hashdb.Create(path, 1000)
	if err != nil {
		t.Fatalf("hashdb.Create: %v", err)
	}
	defer func() { _ = db.Close() }()

	before := testutil.ToFloat64(obs.HashdbAppendTotal.WithLabelValues("error"))
	beforeDur := obstest.HistogramSampleCount(t, obs.HashdbAppendDurationSeconds, "outcome", "error")

	var lastAppended atomic.Uint32
	// Ledger 500 is below the hashdb startLedger, so Append returns ErrOutOfRange; the call must neither panic nor
	// block.
	recordHashdb(db, validLedgerCloseMeta(500), logger, &lastAppended)

	after := testutil.ToFloat64(obs.HashdbAppendTotal.WithLabelValues("error"))
	if after-before != 1 {
		t.Errorf("HashdbAppendTotal{error} delta = %v, want 1", after-before)
	}
	afterDur := obstest.HistogramSampleCount(t, obs.HashdbAppendDurationSeconds, "outcome", "error")
	if afterDur <= beforeDur {
		t.Errorf("HashdbAppendDurationSeconds{error} sample count did not advance (before=%d after=%d)", beforeDur, afterDur)
	}
	if got := lastAppended.Load(); got != 0 {
		t.Errorf("lastAppended = %d, want 0 (untouched — the append failed, nothing was durably recorded)", got)
	}
}

// validLedgerCloseMetaWithBaseFee is validLedgerCloseMeta with a non-zero BaseFee, so two calls
// for the same seq encode to different hashes, simulating a re-ingested ledger whose upstream
// bytes changed.
func validLedgerCloseMetaWithBaseFee(seq uint32, baseFee uint32) sdkxdr.LedgerCloseMeta {
	lcm := validLedgerCloseMeta(seq)
	lcm.V1.LedgerHeader.Header.BaseFee = sdkxdr.Uint32(baseFee)
	return lcm
}

// TestRecordHashdb_ReingestSameBytesDoesNotDoubleAppend pins that re-ingesting a recorded ledger
// with identical bytes goes through Verify, not a blind Append: lastAppended advances and the
// stored record is untouched.
func TestRecordHashdb_ReingestSameBytesDoesNotDoubleAppend(t *testing.T) {
	// Not t.Parallel(): asserts an exact delta on the process-global HashdbAppendTotal, which other parallel append
	// tests also move.
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	path := filepath.Join(t.TempDir(), "drift.db")
	db, err := hashdb.Create(path, 500)
	if err != nil {
		t.Fatalf("hashdb.Create: %v", err)
	}
	defer func() { _ = db.Close() }()

	var lastAppended atomic.Uint32
	lcm := validLedgerCloseMeta(500)
	recordHashdb(db, lcm, logger, &lastAppended)
	recordHashdb(db, lcm, logger, &lastAppended)

	if got := lastAppended.Load(); got != 500 {
		t.Errorf("lastAppended = %d, want 500", got)
	}
	raw, err := lcm.MarshalBinary()
	if err != nil {
		t.Fatalf("MarshalBinary: %v", err)
	}
	got, err := db.Get(500)
	if err != nil {
		t.Fatalf("Get(500): %v", err)
	}
	if want := hashdb.Hash(raw); got != want {
		t.Error("hashdb.Get(500) does not match the ledger's hash after a same-bytes re-ingest")
	}
}

// TestRecordHashdb_DriftOnReingestDoesNotOverwrite pins that recordHashdb never appends blindly: re-ingesting a ledger
// with different bytes must keep the first hash on disk, bump HashdbDriftTotal and not advance lastAppended.
func TestRecordHashdb_DriftOnReingestDoesNotOverwrite(t *testing.T) {
	// Not t.Parallel(): see TestRecordHashdb_ReingestSameBytesDoesNotDoubleAppend.
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	path := filepath.Join(t.TempDir(), "drift.db")
	db, err := hashdb.Create(path, 500)
	if err != nil {
		t.Fatalf("hashdb.Create: %v", err)
	}
	defer func() { _ = db.Close() }()

	driftBefore := testutil.ToFloat64(obs.HashdbDriftTotal)

	var lastAppended atomic.Uint32
	first := validLedgerCloseMetaWithBaseFee(500, 100)
	recordHashdb(db, first, logger, &lastAppended)
	if got := lastAppended.Load(); got != 500 {
		t.Fatalf("lastAppended after first append = %d, want 500", got)
	}
	firstRaw, err := first.MarshalBinary()
	if err != nil {
		t.Fatalf("MarshalBinary(first): %v", err)
	}
	wantHash := hashdb.Hash(firstRaw)

	// Reset lastAppended so we can tell whether the SECOND (drifting)
	// call advances it — it must not.
	lastAppended.Store(0)

	second := validLedgerCloseMetaWithBaseFee(500, 999) // different bytes, same seq
	recordHashdb(db, second, logger, &lastAppended)

	if got := lastAppended.Load(); got != 0 {
		t.Errorf("lastAppended after drifting re-ingest = %d, want 0 (unchanged — the drifting write must not be treated as durably recorded)", got)
	}

	got, err := db.Get(500)
	if err != nil {
		t.Fatalf("Get(500) after drifting re-ingest: %v", err)
	}
	if got != wantHash {
		t.Error("hashdb.Get(500) changed after a drifting re-ingest — Append overwrote the original recorded hash instead of refusing")
	}

	driftAfter := testutil.ToFloat64(obs.HashdbDriftTotal)
	if driftAfter-driftBefore != 1 {
		t.Errorf("HashdbDriftTotal delta = %v, want 1", driftAfter-driftBefore)
	}
}

// TestOpenOrCreateHashDB_CreatesWhenMissing covers first-ever-run:
// an operator flipping cfg.HashDB.Enabled=true on a region with no
// existing hashdb file shouldn't need a separate bootstrap step.
func TestOpenOrCreateHashDB_CreatesWhenMissing(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "does-not-exist-yet.db")
	db, err := openOrCreateHashDB(path, 42)
	if err != nil {
		t.Fatalf("openOrCreateHashDB: %v", err)
	}
	defer func() { _ = db.Close() }()

	if got := db.StartLedger(); got != 42 {
		t.Errorf("StartLedger() = %d, want 42", got)
	}
}

// TestOpenOrCreateHashDB_OpensExisting pins that a restart opens the existing file and the
// original startLedger wins: a restart passes the current resolved `from`, which drifts, and must
// never re-stamp the file's coverage floor.
func TestOpenOrCreateHashDB_OpensExisting(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "drift.db")
	created, err := hashdb.Create(path, 42)
	if err != nil {
		t.Fatalf("hashdb.Create: %v", err)
	}
	if err := created.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	db, err := openOrCreateHashDB(path, 99999) // different startLedger — must be ignored
	if err != nil {
		t.Fatalf("openOrCreateHashDB: %v", err)
	}
	defer func() { _ = db.Close() }()

	if got := db.StartLedger(); got != 42 {
		t.Errorf("StartLedger() = %d, want 42 (the original Create value, not the openOrCreateHashDB call's startLedger arg)", got)
	}
}

// TestOpenOrCreateHashDB_RecreatesTruncatedFile pins that a file shorter than the 16-byte header
// (a Create whose header never reached disk) is recreated rather than crash-looping the daemon.
// A headerless file holds no records, so nothing is lost.
func TestOpenOrCreateHashDB_RecreatesTruncatedFile(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		size int
	}{
		{"zero-byte", 0},
		{"partial-header", 8},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			path := filepath.Join(t.TempDir(), "torn.db")
			if err := os.WriteFile(path, make([]byte, tc.size), 0o600); err != nil {
				t.Fatalf("WriteFile: %v", err)
			}

			db, err := openOrCreateHashDB(path, 42)
			if err != nil {
				t.Fatalf("openOrCreateHashDB on %d-byte file: %v", tc.size, err)
			}
			defer func() { _ = db.Close() }()

			if got := db.StartLedger(); got != 42 {
				t.Errorf("StartLedger() = %d, want 42 (fresh Create)", got)
			}
		})
	}
}

// TestOpenOrCreateHashDB_BadMagicFailsClosed confirms a file with a full header but foreign magic is not silently
// recreated, since it might be a real baseline or evidence.
func TestOpenOrCreateHashDB_BadMagicFailsClosed(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "foreign.db")
	if err := os.WriteFile(path, []byte("not-a-hashdb-file-at-all"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	if _, err := openOrCreateHashDB(path, 42); !errors.Is(err, hashdb.ErrBadMagic) {
		t.Fatalf("openOrCreateHashDB = %v, want ErrBadMagic (fail-closed)", err)
	}
}

// TestHashDBSweepComplete_AllMissingIsNotComplete: a window with no hashdb record for any ledger must not report a clean
// sweep, since nothing was compared (Verified==0).
func TestHashDBSweepComplete_AllMissingIsNotComplete(t *testing.T) {
	t.Parallel()

	const from, to = uint32(100), uint32(104) // 5-ledger window

	allMissing := archivecompleteness.HashDBVerifyResult{
		From: from, To: to,
		Missing: 5, // every ledger in [from,to] came back "no record"
	}
	observed := allMissing.Verified + allMissing.Drifted + allMissing.Missing + allMissing.OutOfRange
	if got := hashDBSweepComplete(allMissing, observed, from, to); got {
		t.Fatalf("hashDBSweepComplete(all-Missing window) = true, want false — Verified==0 means nothing was actually checked against a baseline")
	}

	// Sanity: a window with at least one real comparison and full
	// coverage is still reported complete.
	mostlyVerified := archivecompleteness.HashDBVerifyResult{
		From: from, To: to,
		Verified: 4,
		Missing:  1,
	}
	observed = mostlyVerified.Verified + mostlyVerified.Drifted + mostlyVerified.Missing + mostlyVerified.OutOfRange
	if got := hashDBSweepComplete(mostlyVerified, observed, from, to); !got {
		t.Fatalf("hashDBSweepComplete(4 verified, 1 missing, full coverage) = false, want true")
	}
}

// TestRecordHashdb_DurationExcludesMarshal guards that HashdbAppendDurationSeconds times only the single WriteAt, not
// marshaling. Structural, not a wall-clock ratio: a slow marshal hook sleeps long and the metric must stay far below it.
func TestRecordHashdb_DurationExcludesMarshal(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	path := filepath.Join(t.TempDir(), "drift.db")
	db, err := hashdb.Create(path, 9000)
	if err != nil {
		t.Fatalf("hashdb.Create: %v", err)
	}
	defer func() { _ = db.Close() }()

	// Fake clock that only the marshal hook advances: the write path sees no time pass, so the
	// recorded duration is exactly 0 unless the timer wrongly spans the marshal.
	const injectedMarshalDelay = 200 * time.Millisecond
	fakeNow := time.Unix(1_700_000_000, 0)
	origNow, origMarshal := hashdbNow, marshalLedgerCloseMeta
	t.Cleanup(func() { hashdbNow, marshalLedgerCloseMeta = origNow, origMarshal })
	hashdbNow = func() time.Time { return fakeNow }
	marshalLedgerCloseMeta = func(lcm sdkxdr.LedgerCloseMeta) ([]byte, error) {
		fakeNow = fakeNow.Add(injectedMarshalDelay)
		return lcm.MarshalBinary()
	}

	lcm := bloatedLedgerCloseMeta(9000, 1)

	beforeSum := histogramSampleSum(t, obs.HashdbAppendDurationSeconds, "outcome", "ok")
	beforeCount := obstest.HistogramSampleCount(t, obs.HashdbAppendDurationSeconds, "outcome", "ok")

	var lastAppended atomic.Uint32
	recordHashdb(db, lcm, logger, &lastAppended)

	observed := histogramSampleSum(t, obs.HashdbAppendDurationSeconds, "outcome", "ok") - beforeSum
	if got := obstest.HistogramSampleCount(t, obs.HashdbAppendDurationSeconds, "outcome", "ok") - beforeCount; got != 1 {
		t.Fatalf("HashdbAppendDurationSeconds{ok} sample count advanced by %d, want 1", got)
	}
	if observed != 0 {
		t.Errorf("HashdbAppendDurationSeconds{ok} observed=%.6fs, want exactly 0 — timer includes the %.3fs LedgerCloseMeta marshal, not just the hashdb write",
			observed, injectedMarshalDelay.Seconds())
	}
}

// bloatedLedgerCloseMeta returns a valid XDR-encodable LCM shaped like validLedgerCloseMeta.
// Its marshal cost is irrelevant; see TestRecordHashdb_DurationExcludesMarshal.
func bloatedLedgerCloseMeta(seq uint32, phases int) sdkxdr.LedgerCloseMeta {
	components := []sdkxdr.TxSetComponent{}
	ps := make([]sdkxdr.TransactionPhase, phases)
	for i := range ps {
		ps[i] = sdkxdr.TransactionPhase{V: 0, V0Components: &components}
	}
	return sdkxdr.LedgerCloseMeta{
		V: 1,
		V1: &sdkxdr.LedgerCloseMetaV1{
			LedgerHeader: sdkxdr.LedgerHeaderHistoryEntry{
				Header: sdkxdr.LedgerHeader{LedgerSeq: sdkxdr.Uint32(seq)},
			},
			TxSet: sdkxdr.GeneralizedTransactionSet{
				V:       1,
				V1TxSet: &sdkxdr.TransactionSetV1{Phases: ps},
			},
		},
	}
}

// histogramSampleSum is the sibling of obstest.HistogramSampleCount,
// needed here to compare the recorded DURATION (not merely that a
// sample landed) against a wall-clock baseline.
func histogramSampleSum(t *testing.T, vec *prometheus.HistogramVec, labelKey, labelValue string) float64 {
	t.Helper()
	ch := make(chan prometheus.Metric, 16)
	go func() {
		vec.Collect(ch)
		close(ch)
	}()
	var total float64
	for m := range ch {
		var dto io_prom_dto.Metric
		if err := m.Write(&dto); err != nil {
			t.Fatalf("histogramSampleSum: Write: %v", err)
		}
		for _, l := range dto.GetLabel() {
			if l.GetName() == labelKey && l.GetValue() == labelValue {
				total += dto.GetHistogram().GetSampleSum()
			}
		}
	}
	return total
}

// TestRunHoldsInstanceLock is a source-level tripwire: run() must take the Postgres instance lock before starting any
// goroutine and surface a lost lock in its exit error, or a second indexer could race the cursors and double-write.
func TestRunHoldsInstanceLock(t *testing.T) {
	astguard.RunHoldsInstanceLock(t, "main.go", "IndexerInstanceLockName")
}

type fakeSchemaReader struct{ version uint }

func (f fakeSchemaReader) SchemaMigrationVersion(context.Context) (uint, bool, error) {
	return f.version, false, nil
}

// TestMetricsMuxReadyzGatesOnSchemaHead pins that the deploy gate
// probes the indexer's /readyz, which must 503 when the applied schema is
// behind the binary, while /healthz stays a constant liveness 200.
func TestMetricsMuxReadyzGatesOnSchemaHead(t *testing.T) {
	cases := []struct {
		name    string
		applied uint
		want    int
	}{
		{"schema behind binary", v1.ExpectedSchemaVersion - 1, http.StatusServiceUnavailable},
		{"schema at binary head", v1.ExpectedSchemaVersion, http.StatusOK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mux := newMetricsMux(fakeSchemaReader{version: tc.applied})

			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
			if rec.Code != tc.want {
				t.Fatalf("/readyz = %d, want %d (body %q)", rec.Code, tc.want, rec.Body.String())
			}
			if tc.want != http.StatusOK && !strings.Contains(rec.Body.String(), "schema") {
				t.Fatalf("/readyz body %q does not name the failed schema check", rec.Body.String())
			}

			rec = httptest.NewRecorder()
			mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
			if rec.Code != http.StatusOK {
				t.Fatalf("/healthz = %d, want 200 regardless of schema", rec.Code)
			}
		})
	}
}

// The package doc must not claim blanket panic isolation: the dispatcher-to-Timescale sink goroutine is deliberately
// unguarded, and a stale claim would send an on-call responder looking for a recover() that does not exist.
func TestPackageDocDoesNotOverclaimPanicIsolation(t *testing.T) {
	data, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}
	src := string(data)
	pkgIdx := strings.Index(src, "\npackage main")
	if pkgIdx < 0 {
		t.Fatal("could not locate \"package main\" in main.go")
	}
	doc := src[:pkgIdx]

	if strings.Contains(doc, "with panic isolation") {
		t.Fatalf("package doc claims the sink goroutine drains events "+
			"\"with panic isolation\", but it is deliberately unguarded "+
			"(see the CRASH comment at its go func() literal): %q", doc)
	}
	if !strings.Contains(doc, "unguarded") {
		t.Fatalf("package doc should describe the sink goroutine's deliberate "+
			"crash-on-panic behavior (\"unguarded\"), got: %q", doc)
	}
}
