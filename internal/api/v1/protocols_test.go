package v1_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	v1 "github.com/Stellar-Index/StellarIndex/internal/api/v1"
	"github.com/Stellar-Index/StellarIndex/internal/canonical"
	"github.com/Stellar-Index/StellarIndex/internal/sources/aquarius"
	"github.com/Stellar-Index/StellarIndex/internal/storage/clickhouse"
	"github.com/Stellar-Index/StellarIndex/internal/storage/timescale"
)

// stubProtocolActivityReader is a fake lake-analytics reader for the
// per-protocol page enrichment test.
type stubProtocolActivityReader struct {
	tip       uint32
	breakdown []clickhouse.ProtocolEventTypeCount
	daily     []clickhouse.ProtocolDailyPoint
	contracts []clickhouse.ProtocolContractActivity
	// breakdownErr fails the breakdown read while the other reads answer.
	breakdownErr error
}

func (s *stubProtocolActivityReader) LakeTipLedger(context.Context) (uint32, error) {
	return s.tip, nil
}

func (s *stubProtocolActivityReader) ProtocolEventBreakdown(context.Context, []string, uint32) ([]clickhouse.ProtocolEventTypeCount, error) {
	return s.breakdown, s.breakdownErr
}

func (s *stubProtocolActivityReader) ProtocolDailyActivity(context.Context, []string, uint32) ([]clickhouse.ProtocolDailyPoint, error) {
	return s.daily, nil
}

func (s *stubProtocolActivityReader) ProtocolContractActivity(context.Context, []string, uint32) ([]clickhouse.ProtocolContractActivity, error) {
	return s.contracts, nil
}

type stubProtocolContractsReader struct {
	bySource      map[string][]timescale.ProtocolContract
	projBySource  map[string][]string
	contractIndex map[string]string
	err           error
}

func (s *stubProtocolContractsReader) ListProtocolContracts(_ context.Context, source string) ([]timescale.ProtocolContract, error) {
	return s.bySource[source], s.err
}

func (s *stubProtocolContractsReader) ListSourceContractsFromProjection(_ context.Context, source string) ([]string, error) {
	return s.projBySource[source], nil
}

func (s *stubProtocolContractsReader) ProtocolContractIndex(_ context.Context) (map[string]string, error) {
	return s.contractIndex, s.err
}

type stubProtocolStatsReader struct {
	counts map[string]int64
	err    error
}

func (s *stubProtocolStatsReader) CountRecentEventsBySource(context.Context) (map[string]int64, error) {
	return s.counts, s.err
}

type stubSoroswapPairsReader struct {
	pairs []timescale.SoroswapPair
	err   error
}

func (s *stubSoroswapPairsReader) LoadSoroswapPairRegistry(context.Context) ([]timescale.SoroswapPair, error) {
	return s.pairs, s.err
}

func protocolsTestServer(t *testing.T) *testServer {
	t.Helper()
	srv := v1.New(v1.Options{
		ProtocolContracts: &stubProtocolContractsReader{bySource: map[string][]timescale.ProtocolContract{
			"blend": {
				{Source: "blend", ContractID: "CPOOL1", FactoryID: "CFACTORY1", FirstLedger: 51_500_000},
				{Source: "blend", ContractID: "CPOOL2", FactoryID: "CFACTORY2", FirstLedger: 60_000_123},
			},
		}},
		ProtocolStats: &stubProtocolStatsReader{counts: map[string]int64{
			"blend":          1234,
			"blend_backstop": 42, // folds into blend's events_24h (ExtraEventSources)
			"soroswap":       567,
			"sdex":           89_000,
			"binance":        999_999, // off-protocol key — must be ignored
		}},
		SoroswapPairs: &stubSoroswapPairsReader{pairs: []timescale.SoroswapPair{
			{PairStrkey: "CPAIR1", Token0Strkey: "CTOK0", Token1Strkey: "CTOK1"},
			{PairStrkey: "CPAIR2", Token0Strkey: "CTOK2", Token1Strkey: "CTOK3"},
			{PairStrkey: "CPAIR3", Token0Strkey: "CTOK4", Token1Strkey: "CTOK5"},
		}},
		CompletenessReader: &stubCompletenessReader{snaps: []timescale.CompletenessSnapshot{
			{Source: "blend", Complete: true, Watermark: 62_999_000},
			{Source: "blend_backstop", Complete: true, Watermark: 63_000_000},
			{Source: "blend_emitter", Complete: true, Watermark: 63_000_000},
			{Source: "soroswap", Complete: false, Watermark: 60_000_000},
		}},
	})
	return httpTestServer(t, srv)
}

// The blend row folds Backstop and Emitter events and contracts, so its verdict must fold theirs too:
// one incomplete or missing sub-source makes the row incomplete, at the lowest watermark.
func TestHandleProtocolsList_CompletenessFoldsExtraEventSources(t *testing.T) {
	cases := []struct {
		name  string
		snaps []timescale.CompletenessSnapshot
		want  v1.ProtocolCompletenessView
	}{
		{"backstop incomplete", []timescale.CompletenessSnapshot{
			{Source: "blend", Complete: true, Watermark: 62_999_000, ProjectionVerifiedFrom: 50_000_000},
			{Source: "blend_backstop", Complete: false, Watermark: 62_000_000, ProjectionVerifiedFrom: 55_000_000},
			{Source: "blend_emitter", Complete: true, Watermark: 63_000_000},
		}, v1.ProtocolCompletenessView{Complete: false, WatermarkLedger: 62_000_000, ProjectionVerifiedFrom: 55_000_000}},
		{"emitter has no snapshot", []timescale.CompletenessSnapshot{
			{Source: "blend", Complete: true, Watermark: 62_999_000},
			{Source: "blend_backstop", Complete: true, Watermark: 63_000_000},
		}, v1.ProtocolCompletenessView{Complete: false, WatermarkLedger: 62_999_000}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ts := httpTestServer(t, v1.New(v1.Options{CompletenessReader: &stubCompletenessReader{snaps: tc.snaps}}))
			resp := mustGet(t, ts.URL+"/v1/protocols")
			var env struct {
				Data v1.ProtocolsView `json:"data"`
			}
			if err := json.NewDecoder(resp.Body).Decode(&env); err != nil {
				t.Fatalf("decode: %v", err)
			}
			_ = resp.Body.Close()
			got := protocolRow(t, env.Data.Protocols, "blend").Completeness
			if got == nil || *got != tc.want {
				t.Errorf("blend completeness = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func protocolRow(t *testing.T, rows []v1.ProtocolView, name string) v1.ProtocolView {
	t.Helper()
	for _, row := range rows {
		if row.Name == name {
			return row
		}
	}
	t.Fatalf("protocol %q not in directory", name)
	return v1.ProtocolView{}
}

// Directory happy path: every registry entry serves, with contract
// counts, 24h events and verdict summaries joined per source.
func TestHandleProtocolsList_Happy(t *testing.T) {
	ts := protocolsTestServer(t)

	resp := mustGet(t, ts.URL+"/v1/protocols")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if cc := resp.Header.Get("Cache-Control"); cc != "public, max-age=60" {
		t.Errorf("Cache-Control = %q, want public, max-age=60", cc)
	}

	var env struct {
		Data v1.ProtocolsView `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&env); err != nil {
		t.Fatalf("decode: %v", err)
	}
	d := env.Data
	if d.TotalProtocols != 21 || len(d.Protocols) != 21 {
		t.Fatalf("total = %d (len %d), want 21", d.TotalProtocols, len(d.Protocols))
	}

	blend := protocolRow(t, d.Protocols, "blend")
	if blend.Category != "lending" || blend.GenesisLedger != 51_499_546 {
		t.Errorf("blend identity wrong: %+v", blend)
	}
	if len(blend.Factories) == 0 {
		t.Errorf("blend.Factories empty, want the pool-factory set")
	}
	// Roster = 2 pools + 3 folded-in Backstop module contracts (V1, V2, v2.1) + 1 folded-in Emitter contract; events_24h =
	// blend (1234) + blend_backstop (42); the mock has no blend_emitter entry, so it contributes 0.
	if blend.ContractCount != 6 || events24hOrNeg(blend.Events24h) != 1276 {
		t.Errorf("blend joins wrong: count=%d events=%d", blend.ContractCount, events24hOrNeg(blend.Events24h))
	}
	if blend.Completeness == nil || !blend.Completeness.Complete || blend.Completeness.WatermarkLedger != 62_999_000 {
		t.Errorf("blend completeness summary wrong: %+v", blend.Completeness)
	}

	// soroswap's contract count comes from soroswap_pairs, not
	// protocol_contracts, and its failing verdict surfaces as-is.
	soroswap := protocolRow(t, d.Protocols, "soroswap")
	if soroswap.ContractCount != 3 || events24hOrNeg(soroswap.Events24h) != 567 {
		t.Errorf("soroswap joins wrong: count=%d events=%d", soroswap.ContractCount, events24hOrNeg(soroswap.Events24h))
	}
	if soroswap.Completeness == nil || soroswap.Completeness.Complete {
		t.Errorf("soroswap completeness summary wrong: %+v", soroswap.Completeness)
	}

	// A source with no snapshot, no registry, no events: zeros, no
	// completeness block, factories present-but-empty (never null).
	band := protocolRow(t, d.Protocols, "band")
	if band.ContractCount != 0 || events24hOrNeg(band.Events24h) != 0 || band.Completeness != nil {
		t.Errorf("band should be all-zero/absent: %+v", band)
	}
	if band.Factories == nil {
		t.Errorf("band.Factories = nil, want []")
	}
}

// TestHandleProtocolsList_CompletenessCarriesProjectionFloor pins the served-tier floor onto the directory row too.
// /v1/protocols republishes `complete` beside `genesis_ledger`, which reads as "complete from genesis" unless the served
// tier's real floor travels with it. sdex is the live case: genesis far below the floor.
func TestHandleProtocolsList_CompletenessCarriesProjectionFloor(t *testing.T) {
	srv := v1.New(v1.Options{
		CompletenessReader: &stubCompletenessReader{snaps: []timescale.CompletenessSnapshot{
			{Source: "sdex", Genesis: 2, Complete: true, Watermark: 64_249_915, ProjectionVerifiedFrom: 61_609_957},
		}},
	})
	ts := httpTestServer(t, srv)

	resp := mustGet(t, ts.URL+"/v1/protocols")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	var env struct {
		Data struct {
			Protocols []map[string]any `json:"protocols"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&env); err != nil {
		t.Fatalf("decode: %v", err)
	}
	var row map[string]any
	for _, p := range env.Data.Protocols {
		if p["name"] == "sdex" {
			row = p
		}
	}
	if row == nil {
		t.Fatal("sdex not in directory")
	}
	c, _ := row["completeness"].(map[string]any)
	if c == nil {
		t.Fatalf("sdex has no completeness summary: %v", row)
	}
	got, ok := c["projection_verified_from"]
	if !ok {
		t.Fatalf("completeness summary has no projection_verified_from — complete=%v printed under "+
			"genesis_ledger=%v reads as a claim back to 2015; summary=%v", c["complete"], row["genesis_ledger"], c)
	}
	if n, isNum := got.(float64); !isNum || uint32(n) != 61_609_957 {
		t.Fatalf("projection_verified_from = %v, want 61609957", got)
	}
}

// TestHandleProtocolDetail_AquariusEventKindsMatchDecoder is the registry-decoder lockstep check: the published
// event_kinds must contain every EventKind() the aquarius event types emit, so no kind goes unpublished.
func TestHandleProtocolDetail_AquariusEventKindsMatchDecoder(t *testing.T) {
	ts := protocolsTestServer(t)

	resp := mustGet(t, ts.URL+"/v1/protocols/aquarius")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	var env struct {
		Data v1.ProtocolDetailView `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&env); err != nil {
		t.Fatalf("decode: %v", err)
	}

	published := map[string]bool{}
	for _, k := range env.Data.EventKinds {
		published[k] = true
	}

	// Real decoder-output values, not string duplicates, so a renamed
	// EventKind() breaks this test too.
	decoderKinds := []string{
		aquarius.TradeEvent{}.EventKind(),
		aquarius.ReservesEvent{}.EventKind(),
		aquarius.ReservesEvent{Kind: aquarius.EventReservesSync}.EventKind(),
		aquarius.LiquidityEvent{}.EventKind(),
		aquarius.RewardsEvent{}.EventKind(),
		aquarius.AdminEvent{}.EventKind(),
		aquarius.FeeEvent{}.EventKind(),
		aquarius.KillEvent{}.EventKind(),
	}
	for _, k := range decoderKinds {
		if !published[k] {
			t.Errorf("aquarius consumer emits EventKind %q but /v1/protocols/aquarius event_kinds omits it: %v", k, env.Data.EventKinds)
		}
	}
}

// Detail for a protocol_contracts-gated source: instances carry
// factory + first_ledger; event kinds + verification page surface.
func TestHandleProtocolDetail_Blend(t *testing.T) {
	ts := protocolsTestServer(t)

	resp := mustGet(t, ts.URL+"/v1/protocols/blend")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	var env struct {
		Data v1.ProtocolDetailView `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&env); err != nil {
		t.Fatalf("decode: %v", err)
	}
	d := env.Data
	// 2 pool instances + 3 folded-in Backstop module contracts (V1, V2, v2.1) + 1
	// folded-in Emitter module contract.
	if d.Name != "blend" || d.ContractCount != 6 || len(d.Contracts) != 6 {
		t.Fatalf("blend detail identity/contracts wrong: %+v", d)
	}
	c0 := d.Contracts[0]
	if c0.ContractID != "CPOOL1" || c0.FactoryID != "CFACTORY1" || c0.FirstLedger != 51_500_000 {
		t.Errorf("blend contract row wrong: %+v", c0)
	}
	if c0.Token0 != "" || c0.Token1 != "" {
		t.Errorf("blend contract row should have no token fields: %+v", c0)
	}
	// The Backstop + Emitter contracts fold in tagged Kind="module".
	var modules int
	for _, c := range d.Contracts {
		if c.Kind == "module" {
			modules++
		}
	}
	if modules != 4 {
		t.Errorf("blend roster should carry 4 module (3 Backstops + Emitter) contracts, got %d: %+v", modules, d.Contracts)
	}
	// 6 pool/auction event kinds + the folded-in blend_backstop.event +
	// the 3 folded-in blend_emitter.* kinds.
	if len(d.EventKinds) != 10 {
		t.Errorf("blend event_kinds = %v, want 10 kinds", d.EventKinds)
	}
	if d.VerificationPage != "docs/protocols/blend.md" {
		t.Errorf("verification_page = %q", d.VerificationPage)
	}
}

// Detail for soroswap: contracts are the pair registry in the unified
// shape (pair strkey + token identities, no factory column).
func TestHandleProtocolDetail_Soroswap(t *testing.T) {
	ts := protocolsTestServer(t)

	resp := mustGet(t, ts.URL+"/v1/protocols/soroswap")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	var env struct {
		Data v1.ProtocolDetailView `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&env); err != nil {
		t.Fatalf("decode: %v", err)
	}
	d := env.Data
	if len(d.Contracts) != 3 || d.ContractCount != 3 {
		t.Fatalf("soroswap contracts = %d/%d, want 3/3", len(d.Contracts), d.ContractCount)
	}
	c0 := d.Contracts[0]
	if c0.ContractID != "CPAIR1" || c0.Token0 != "CTOK0" || c0.Token1 != "CTOK1" {
		t.Errorf("soroswap pair row wrong: %+v", c0)
	}
	if c0.FactoryID != "" || c0.FirstLedger != 0 {
		t.Errorf("soroswap pair row should have no factory/first_ledger: %+v", c0)
	}
	if d.VerificationPage != "docs/protocols/soroswap.md" {
		t.Errorf("verification_page = %q", d.VerificationPage)
	}
}

// The verification page must reach the wire both for a protocol whose page is named after it and for one documented on
// another protocol's page; both previously served verification_page: null.
func TestHandleProtocolDetail_VerificationPage(t *testing.T) {
	ts := protocolsTestServer(t)

	for _, tc := range []struct{ name, want string }{
		{"sdex", "docs/protocols/sdex.md"},
		{"reflector-cex", "docs/protocols/reflector.md"},
		{"soroswap-router", "docs/protocols/soroswap.md"},
	} {
		resp := mustGet(t, ts.URL+"/v1/protocols/"+tc.name)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s: status = %d, want 200", tc.name, resp.StatusCode)
		}
		var env struct {
			Data v1.ProtocolDetailView `json:"data"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&env); err != nil {
			t.Fatalf("%s: decode: %v", tc.name, err)
		}
		if env.Data.VerificationPage != tc.want {
			t.Errorf("%s: verification_page = %q, want %q", tc.name, env.Data.VerificationPage, tc.want)
		}
	}
}

// Unknown protocol name → 404 problem.
func TestHandleProtocolDetail_Unknown404(t *testing.T) {
	ts := protocolsTestServer(t)
	resp := mustGet(t, ts.URL+"/v1/protocols/dogeswap")
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", resp.StatusCode)
	}
}

// Nil readers: the static registry still serves the full directory
// (and detail) with zero counts, empty contract lists and no
// completeness blocks — never a 5xx.
func TestHandleProtocols_NilReaderDegradation(t *testing.T) {
	srv := v1.New(v1.Options{})
	ts := httpTestServer(t, srv)

	resp := mustGet(t, ts.URL+"/v1/protocols")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("directory status = %d, want 200", resp.StatusCode)
	}
	var env struct {
		Data v1.ProtocolsView `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&env); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if env.Data.TotalProtocols != 21 {
		t.Fatalf("total = %d, want 21", env.Data.TotalProtocols)
	}
	for _, p := range env.Data.Protocols {
		// blend carries statically-known Backstop + Emitter module contracts (ExtraContracts);
		// like Factories they are registry constants, not DB reads, so they survive nil readers.
		// Its dynamic joins (events, completeness) are absent: an unread count is not a zero.
		wantContracts := 0
		if p.Name == "blend" {
			wantContracts = 4 // backstops V1, V2, v2.1 + the Emitter
		} else if p.Name == "blnt" {
			wantContracts = 6
		}
		if p.ContractCount != wantContracts || p.Events24h != nil || p.Completeness != nil {
			t.Errorf("%s should degrade to zero contracts and absent joins: %+v", p.Name, p)
		}
	}

	resp = mustGet(t, ts.URL+"/v1/protocols/soroswap")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("detail status = %d, want 200", resp.StatusCode)
	}
	var denv struct {
		Data v1.ProtocolDetailView `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&denv); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if denv.Data.Contracts == nil || len(denv.Data.Contracts) != 0 {
		t.Errorf("nil-reader detail contracts = %v, want []", denv.Data.Contracts)
	}
	if len(denv.Data.EventKinds) == 0 {
		t.Errorf("event_kinds should still serve from the static registry")
	}
}

// TestHandleProtocolDetail_LakeAnalytics verifies the per-protocol page
// enrichment: event-type breakdown, daily activity series, and per-contract
// event counts merged onto the roster.
func TestHandleProtocolDetail_LakeAnalytics(t *testing.T) {
	srv := v1.New(v1.Options{
		ProtocolContracts: &stubProtocolContractsReader{bySource: map[string][]timescale.ProtocolContract{
			"blend": {
				{Source: "blend", ContractID: "CPOOL1", FactoryID: "CFAC", FirstLedger: 51_500_000},
				{Source: "blend", ContractID: "CPOOL2", FactoryID: "CFAC", FirstLedger: 60_000_123},
			},
		}},
		ProtocolActivity: &stubProtocolActivityReader{
			tip: 63_000_000,
			// The reader counts the nameless events itself; the handler serves its rows as they are.
			breakdown: []clickhouse.ProtocolEventTypeCount{
				{EventType: "supply", Count: 600},
				{EventType: clickhouse.UntypedEventType, Count: 300},
				{EventType: "borrow", Count: 100},
			},
			daily: []clickhouse.ProtocolDailyPoint{
				{Date: "2026-06-13", Events: 400},
				{Date: "2026-06-14", Events: 600},
			},
			contracts: []clickhouse.ProtocolContractActivity{
				{ContractID: "CPOOL1", Events: 700, LastSeen: time.Date(2026, 6, 14, 0, 0, 0, 0, time.UTC)},
				{ContractID: "CPOOL2", Events: 300, LastSeen: time.Date(2026, 6, 13, 0, 0, 0, 0, time.UTC)},
			},
		},
	})
	ts := httpTestServer(t, srv)

	resp := mustGet(t, ts.URL+"/v1/protocols/blend")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	var body struct {
		Data v1.ProtocolDetailView `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	d := body.Data

	if len(d.EventBreakdown) != 3 || d.EventBreakdown[0].EventType != "supply" || d.EventBreakdown[0].Count != 600 {
		t.Errorf("event_breakdown = %+v", d.EventBreakdown)
	}
	if u := d.EventBreakdown[1]; u.EventType != "untyped" || u.Count != 300 {
		t.Errorf("untyped row = %+v, want the reader's {untyped 300}", u)
	}
	// EventsTotal is the unfiltered series sum (not the typed-breakdown sum).
	if d.EventsTotal != 1000 {
		t.Errorf("events_total = %d, want 1000", d.EventsTotal)
	}
	if len(d.ActivitySeries) != 2 || d.ActivitySeries[1].Events != 600 {
		t.Errorf("activity_series = %+v", d.ActivitySeries)
	}
	if d.ActivityWindowDays != 90 {
		t.Errorf("activity_window_days = %d, want 90", d.ActivityWindowDays)
	}
	// Per-contract activity merged onto the roster.
	var p1 v1.ProtocolContractView
	for _, c := range d.Contracts {
		if c.ContractID == "CPOOL1" {
			p1 = c
		}
	}
	if p1.Events != 700 {
		t.Errorf("CPOOL1 events = %d, want 700", p1.Events)
	}
	if p1.Kind != "instance" {
		t.Errorf("CPOOL1 kind = %q, want instance", p1.Kind)
	}
	if p1.LastSeen == "" {
		t.Errorf("CPOOL1 last_seen should be set")
	}
}

// TestHandleProtocolDetail_ProjectionFallback: when the protocol_contracts registry is empty for a source, the roster
// falls back to projected-table contracts, so defindex/phoenix/comet/cctp/rozo are not starved of a contract set.
func TestHandleProtocolDetail_ProjectionFallback(t *testing.T) {
	srv := v1.New(v1.Options{
		ProtocolContracts: &stubProtocolContractsReader{
			bySource:     map[string][]timescale.ProtocolContract{}, // registry empty for defindex
			projBySource: map[string][]string{"defindex": {"CVAULT1", "CVAULT2", "CVAULT3"}},
		},
	})
	ts := httpTestServer(t, srv)
	resp := mustGet(t, ts.URL+"/v1/protocols/defindex")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	var body struct {
		Data v1.ProtocolDetailView `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body.Data.ContractCount != 3 || len(body.Data.Contracts) != 3 {
		t.Fatalf("defindex fallback roster = %d contracts, want 3", len(body.Data.Contracts))
	}
	if body.Data.Contracts[0].ContractID != "CVAULT1" {
		t.Errorf("contract[0] = %q, want CVAULT1", body.Data.Contracts[0].ContractID)
	}
}

// stubProtocolBespokeReader is a fake bespoke-block builder recording call count and windowDays, so TTL-cache tests can
// assert one build per (protocol, window) slot with the requested window.
type stubProtocolBespokeReader struct {
	blocks  map[string]*timescale.BespokeBlock
	calls   int
	windows []int
}

func (s *stubProtocolBespokeReader) BuildProtocolBespoke(_ context.Context, source, _ string, windowDays int) (*timescale.BespokeBlock, error) {
	s.calls++
	s.windows = append(s.windows, windowDays)
	return s.blocks[source], nil
}

// TestHandleProtocolDetail_AquariusRewardsBespoke verifies aquariusRewardsBlocks reaches the wire unmodified through the
// generic ProtocolBespoke shapes, and a cache hit serves the same content. Bespoke is populated inside the cached
// build() closure before the entry is written, so a hit never serves a partial block.
func TestHandleProtocolDetail_AquariusRewardsBespoke(t *testing.T) {
	bespoke := &stubProtocolBespokeReader{blocks: map[string]*timescale.BespokeBlock{
		"aquarius": {
			Category: "dex",
			KPIs: []timescale.BespokeKPI{
				{Label: "Rewards-gauge events (lifetime)", Value: "676977", Hint: "sum of all 12 rewards-gauge event kinds, all-time"},
				{Label: "Reward claims (30d)", Value: "412"},
				{Label: "Reward volume (30d)", Value: "9000000", Unit: "token-units"},
				{Label: "Distinct claimants (30d)", Value: "88"},
				{Label: "Governance events (lifetime)", Value: "1781"},
			},
			Tables: []timescale.BespokeTable{
				{Title: "Rewards events by kind (lifetime)", Columns: []string{"Kind", "Events", "Amount (token-units)"}, Rows: [][]string{{"claim_reward", "263673", "9000000"}}},
				{Title: "Recent governance events", Columns: []string{"When", "Kind", "Contract", "Admin", "Target", "Ledger"}, Rows: [][]string{{"2026-07-10 12:00", "apply_upgrade", "CBQD...", "GA5Z...", "d0d1...", "63500000"}}},
			},
			Series: []timescale.BespokeSeries{
				{Name: "Daily reward claims", Unit: "claims", Points: []timescale.BespokeSeriesPt{{Date: "2026-07-09", Value: "12"}}},
			},
			Notes: []string{"Rewards-gauge + governance figures are from the v0.12 full-history backfill"},
		},
	}}
	srv := v1.New(v1.Options{ProtocolBespoke: bespoke})
	ts := httpTestServer(t, srv)

	resp := mustGet(t, ts.URL+"/v1/protocols/aquarius")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	var env struct {
		Data v1.ProtocolDetailView `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&env); err != nil {
		t.Fatalf("decode: %v", err)
	}
	d := env.Data
	if d.Bespoke == nil {
		t.Fatal("bespoke block absent")
	}

	var gotLifetime, gotClaims, gotVolume, gotClaimants, gotGov bool
	for _, k := range d.Bespoke.KPIs {
		switch k.Label {
		case "Rewards-gauge events (lifetime)":
			gotLifetime = k.Value == "676977"
		case "Reward claims (30d)":
			gotClaims = k.Value == "412"
		case "Reward volume (30d)":
			gotVolume = k.Value == "9000000" && k.Unit == "token-units"
		case "Distinct claimants (30d)":
			gotClaimants = k.Value == "88"
		case "Governance events (lifetime)":
			gotGov = k.Value == "1781"
		}
	}
	if !gotLifetime || !gotClaims || !gotVolume || !gotClaimants || !gotGov {
		t.Errorf("aquarius rewards KPIs missing/wrong: %+v", d.Bespoke.KPIs)
	}

	var hasKindTable, hasGovTable, hasSeries bool
	for _, tb := range d.Bespoke.Tables {
		if tb.Title == "Rewards events by kind (lifetime)" {
			hasKindTable = true
		}
		if tb.Title == "Recent governance events" {
			hasGovTable = true
		}
	}
	for _, s := range d.Bespoke.Series {
		if s.Name == "Daily reward claims" {
			hasSeries = true
		}
	}
	if !hasKindTable || !hasGovTable || !hasSeries {
		t.Errorf("aquarius rewards tables/series missing: tables=%+v series=%+v", d.Bespoke.Tables, d.Bespoke.Series)
	}

	// Cache-safety: an immediate second request must hit the 60s TTL cache
	// (build() runs at most once) and still serve the SAME bespoke content.
	resp2 := mustGet(t, ts.URL+"/v1/protocols/aquarius")
	var env2 struct {
		Data v1.ProtocolDetailView `json:"data"`
	}
	if err := json.NewDecoder(resp2.Body).Decode(&env2); err != nil {
		t.Fatalf("decode (2nd): %v", err)
	}
	if env2.Data.Bespoke == nil || len(env2.Data.Bespoke.KPIs) != len(d.Bespoke.KPIs) {
		t.Errorf("2nd request bespoke content diverged from 1st: %+v vs %+v", env2.Data.Bespoke, d.Bespoke)
	}
	if bespoke.calls != 1 {
		t.Errorf("BuildProtocolBespoke called %d times, want 1 (TTL cache should collapse the 2nd request)", bespoke.calls)
	}
}

// ?days= is whitelist-validated: anything outside {1, 7, 30, 90} is a 400
// problem+json (no-store, per the error-caching contract) — never a silent
// clamp to the default, and never a cache write.
func TestHandleProtocolDetail_InvalidDays400(t *testing.T) {
	bespoke := &stubProtocolBespokeReader{}
	srv := v1.New(v1.Options{ProtocolBespoke: bespoke})
	ts := httpTestServer(t, srv)

	for _, days := range []string{"13", "0", "-1", "365", "abc", "1.5"} {
		resp := mustGet(t, ts.URL+"/v1/protocols/cctp?days="+days)
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("days=%s status = %d, want 400", days, resp.StatusCode)
		}
		if ct := resp.Header.Get("Content-Type"); ct != "application/problem+json" {
			t.Errorf("days=%s Content-Type = %q, want application/problem+json", days, ct)
		}
		if cc := resp.Header.Get("Cache-Control"); cc != "no-store" {
			t.Errorf("days=%s Cache-Control = %q, want no-store", days, cc)
		}
	}
	if bespoke.calls != 0 {
		t.Errorf("BuildProtocolBespoke called %d times on invalid days, want 0", bespoke.calls)
	}
}

// The detail TTL cache keys on (protocol, window), so ?days=1 is never served the cached 90d view.
// A repeat of the same window hits the cache; the no-param default shares a slot with explicit days=90.
func TestHandleProtocolDetail_CacheKeyIncludesWindow(t *testing.T) {
	bespoke := &stubProtocolBespokeReader{}
	srv := v1.New(v1.Options{ProtocolBespoke: bespoke})
	ts := httpTestServer(t, srv)

	get := func(q string) {
		t.Helper()
		resp := mustGet(t, ts.URL+"/v1/protocols/cctp"+q)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s status = %d, want 200", q, resp.StatusCode)
		}
	}

	get("")         // default → builds the 90d view
	get("?days=90") // explicit 90 → same cache slot as the default, NO rebuild
	if bespoke.calls != 1 {
		t.Fatalf("default + explicit days=90 built %d times, want 1 (shared slot)", bespoke.calls)
	}

	get("?days=1") // new window → its own slot, rebuilds
	get("?days=1") // repeat → cache hit
	get("?days=7") // another window → rebuilds again
	if bespoke.calls != 3 {
		t.Errorf("BuildProtocolBespoke called %d times, want 3 (one per distinct window)", bespoke.calls)
	}
	if len(bespoke.windows) != 3 || bespoke.windows[0] != 90 || bespoke.windows[1] != 1 || bespoke.windows[2] != 7 {
		t.Errorf("bespoke windows = %v, want [90 1 7]", bespoke.windows)
	}
}

// ─── DEX TVL join ────────────────────────────────────────────────────

type stubTVLAquariusReader struct {
	pools      []timescale.AquariusPoolReserve
	registered []string
}

func (s stubTVLAquariusReader) LatestAquariusReserves(context.Context, int) ([]timescale.AquariusPoolReserve, error) {
	return s.pools, nil
}

func (s stubTVLAquariusReader) ListProtocolContracts(_ context.Context, source string) ([]timescale.ProtocolContract, error) {
	out := make([]timescale.ProtocolContract, 0, len(s.registered))
	for _, id := range s.registered {
		out = append(out, timescale.ProtocolContract{Source: source, ContractID: id})
	}
	return out, nil
}

type stubTVLPricerT struct{}

func (stubTVLPricerT) USDPriceAt(_ context.Context, asset canonical.Asset, _ time.Time) (string, bool, error) {
	if asset.String() == "native" {
		return "0.25", true, nil
	}
	return "", false, nil
}

// TVL: a wired + refreshed snapshot cache joins the additive `tvl`
// object onto the protocol's directory row and detail view; protocols
// without a snapshot entry omit the field entirely.
func TestHandleProtocols_TVLJoin(t *testing.T) {
	cache := v1.NewDEXTVLCache(v1.DEXTVLSources{
		AquariusReserves: stubTVLAquariusReader{pools: []timescale.AquariusPoolReserve{{
			ContractID: "CBQDHNBFBZYE4MECPHNQCLM7F5FRZ4R7HZWQZXAK7NZYYUR3ILWSKDMV",
			ObservedAt: time.Now(),
			Legs: []timescale.AquariusReserveLeg{
				// 40 XLM-SAC raw units at the 1e7 anchor scale × $0.25 = $10.
				{TokenIndex: 0, Token: canonical.XLMSacContractID, Reserve: canonical.NewAmount(big.NewInt(400_000_000))},
			},
		}}},
		Pricer: stubTVLPricerT{},
	})
	if err := cache.Refresh(context.Background()); err != nil {
		t.Fatalf("cache refresh: %v", err)
	}
	srv := v1.New(v1.Options{DEXTVL: cache})
	ts := httpTestServer(t, srv)

	resp := mustGet(t, ts.URL+"/v1/protocols")
	var env struct {
		Data v1.ProtocolsView `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&env); err != nil {
		t.Fatalf("decode: %v", err)
	}
	aq := protocolRow(t, env.Data.Protocols, "aquarius")
	if aq.TVL == nil {
		t.Fatal("aquarius row should carry tvl")
	}
	if aq.TVL.TVLUSD != "10.00" || aq.TVL.PoolsTotal != 1 || aq.TVL.PoolsPriced != 1 {
		t.Errorf("aquarius tvl = %+v, want 10.00 over 1/1 pools", aq.TVL)
	}
	if aq.TVL.AsOf == "" || aq.TVL.Basis == "" {
		t.Error("tvl.as_of and tvl.basis must be populated")
	}
	// Protocols without an absolute reserve source omit the field —
	// absence is the honest signal, never a fabricated zero.
	if row := protocolRow(t, env.Data.Protocols, "phoenix"); row.TVL != nil {
		t.Errorf("phoenix should have no tvl, got %+v", row.TVL)
	}

	detail := mustGet(t, ts.URL+"/v1/protocols/aquarius")
	var denv struct {
		Data v1.ProtocolDetailView `json:"data"`
	}
	if err := json.NewDecoder(detail.Body).Decode(&denv); err != nil {
		t.Fatalf("decode detail: %v", err)
	}
	if denv.Data.TVL == nil || denv.Data.TVL.TVLUSD != "10.00" {
		t.Errorf("detail tvl = %+v, want 10.00", denv.Data.TVL)
	}
}

// TestHandleProtocols_AquariusQuietPoolIsLowerBound pins that an Aquarius pool with no snapshot in the window is counted
// unpriced and named unavailable_state, making tvl_total a lower bound, while the read pool's figure is unchanged.
func TestHandleProtocols_AquariusQuietPoolIsLowerBound(t *testing.T) {
	const quietPool = "CAB6MICC2WKRT372U3FRPKGGVB5R3FDJSMWSLPF2UJNJPYMBZ76RQVYE"
	readPool := timescale.AquariusPoolReserve{
		ContractID: "CBQDHNBFBZYE4MECPHNQCLM7F5FRZ4R7HZWQZXAK7NZYYUR3ILWSKDMV",
		ObservedAt: time.Now(),
		Legs: []timescale.AquariusReserveLeg{
			{TokenIndex: 0, Token: canonical.XLMSacContractID, Reserve: canonical.NewAmount(big.NewInt(400_000_000))},
		},
	}
	for _, tc := range []struct {
		name                    string
		registered              []string
		wantTotal, wantUnpriced int
		wantNamed               bool
	}{
		{name: "all pools read", registered: []string{readPool.ContractID}, wantTotal: 1, wantUnpriced: 0},
		{name: "one pool quiet", registered: []string{readPool.ContractID, quietPool}, wantTotal: 2, wantUnpriced: 1, wantNamed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cache := v1.NewDEXTVLCache(v1.DEXTVLSources{
				AquariusReserves: stubTVLAquariusReader{pools: []timescale.AquariusPoolReserve{readPool}, registered: tc.registered},
				Pricer:           stubTVLPricerT{},
			})
			if err := cache.Refresh(context.Background()); err != nil {
				t.Fatalf("cache refresh: %v", err)
			}
			ts := httpTestServer(t, v1.New(v1.Options{DEXTVL: cache}))

			var env struct {
				Data v1.ProtocolsView `json:"data"`
			}
			if err := json.NewDecoder(mustGet(t, ts.URL+"/v1/protocols").Body).Decode(&env); err != nil {
				t.Fatalf("decode: %v", err)
			}
			aq := protocolRow(t, env.Data.Protocols, "aquarius")
			if aq.TVL == nil || aq.TVL.TVLUSD != "10.00" || aq.TVL.PoolsPriced != 1 ||
				aq.TVL.PoolsTotal != tc.wantTotal || aq.TVL.UnpricedPools != tc.wantUnpriced {
				t.Fatalf("aquarius tvl = %+v, want 10.00 with %d pools, 1 priced, %d unpriced",
					aq.TVL, tc.wantTotal, tc.wantUnpriced)
			}
			// Unwired venues set lower_bound here regardless, so the aquarius-owned term is unpriced_pools; lower_bound from
			// aquarius alone is pinned by TestDEXTVLCache_AquariusRegisteredPoolMissedByWindowReadIsUnavailable.
			total := env.Data.TVLTotal
			if total == nil || total.TVLUSD != "10.00" || total.UnpricedPools != tc.wantUnpriced {
				t.Fatalf("tvl_total = %+v, want 10.00 with %d unpriced pools", total, tc.wantUnpriced)
			}

			var denv struct {
				Data v1.ProtocolTVLDetailView `json:"data"`
			}
			if err := json.NewDecoder(mustGet(t, ts.URL+"/v1/protocols/aquarius/tvl").Body).Decode(&denv); err != nil {
				t.Fatalf("decode tvl detail: %v", err)
			}
			named := false
			for _, p := range denv.Data.Pools {
				if p.Pool == quietPool {
					named = p.Excluded == v1.DEXTVLPoolUnavailable && p.TVLUSD == "0.00" && !p.Priced
				}
			}
			if named != tc.wantNamed {
				t.Errorf("quiet pool named unavailable_state = %v, want %v (pools %+v)", named, tc.wantNamed, denv.Data.Pools)
			}
		})
	}
}

// TestHandleProtocolsList_TVLJoinIsAtomicAcrossRefresh pins that per-protocol tvl and tvl_total come from the SAME DEX TVL
// cache refresh cycle; separate Snapshot()/Total() reads let a concurrent Refresh() pair figures from different cycles.
// A toggling reader makes aquarius $10 or $20, so a mismatch shows as tvl_total disagreeing with the aquarius row.
func TestHandleProtocolsList_TVLJoinIsAtomicAcrossRefresh(t *testing.T) {
	reader := &togglingAquariusReader{}
	cache := v1.NewDEXTVLCache(v1.DEXTVLSources{
		AquariusReserves: reader,
		Pricer:           stubTVLPricerT{},
	})
	if err := cache.Refresh(context.Background()); err != nil {
		t.Fatalf("seed refresh: %v", err)
	}
	srv := v1.New(v1.Options{DEXTVL: cache})
	ts := httpTestServer(t, srv)

	const iterations = 400
	var wg sync.WaitGroup
	stop := make(chan struct{})

	// Hammer Refresh() concurrently so the cache alternates generation
	// as fast as possible while the reader loop below is mid-request.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				_ = cache.Refresh(context.Background())
			}
		}
	}()

	var mismatches int
	for i := 0; i < iterations; i++ {
		resp := mustGet(t, ts.URL+"/v1/protocols")
		var env struct {
			Data v1.ProtocolsView `json:"data"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&env); err != nil {
			t.Fatalf("decode: %v", err)
		}
		resp.Body.Close()
		if env.Data.TVLTotal == nil {
			continue
		}
		aq := protocolRow(t, env.Data.Protocols, "aquarius")
		included := false
		for _, name := range env.Data.TVLTotal.Protocols {
			if name == "aquarius" {
				included = true
			}
		}
		if !included || aq.TVL == nil {
			continue
		}
		// aquarius is the only protocol the toggling reader feeds, so the reconciled total must
		// equal that row's own figure exactly; any disagreement means the response paired rows
		// from different refresh cycles.
		if aq.TVL.TVLUSD != env.Data.TVLTotal.TVLUSD {
			mismatches++
		}
	}

	close(stop)
	wg.Wait()

	if mismatches > 0 {
		t.Errorf("tvl_total.tvl_usd disagreed with the aquarius row it names in %d/%d requests — "+
			"protocols[].tvl and tvl_total were read from different refresh cycles",
			mismatches, iterations)
	}
}

// stubProtocolPoolTokensReader is a fake PoolTokens map for the roster
// pair-enrichment test.
type stubProtocolPoolTokensReader struct {
	bySource map[string]map[string][]string
	err      error
}

func (s *stubProtocolPoolTokensReader) PoolTokens(_ context.Context, source string) (map[string][]string, error) {
	return s.bySource[source], s.err
}

func testSAC(t *testing.T, assetID string) string {
	t.Helper()
	var a canonical.Asset
	var err error
	if assetID == "native" {
		a = canonical.NativeAsset()
	} else {
		a, err = canonical.ParseAsset(assetID)
		if err != nil {
			t.Fatalf("ParseAsset(%s): %v", assetID, err)
		}
	}
	sac, err := a.SacContractID()
	if err != nil {
		t.Fatalf("SacContractID(%s): %v", assetID, err)
	}
	return sac
}

func decodeProtocolDetail(t *testing.T, url string) v1.ProtocolDetailView {
	t.Helper()
	resp := mustGet(t, url)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	var env struct {
		Data v1.ProtocolDetailView `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&env); err != nil {
		t.Fatalf("decode: %v", err)
	}
	return env.Data
}

func findContract(t *testing.T, view v1.ProtocolDetailView, id string) v1.ProtocolContractView {
	t.Helper()
	for _, c := range view.Contracts {
		if c.ContractID == id {
			return c
		}
	}
	t.Fatalf("contract %q not in roster", id)
	return v1.ProtocolContractView{}
}

// The roster renders a human pair ("XLM/USDC") for pool contracts of every pool-based protocol (soroswap, comet, aquarius,
// incl. a 3-token stableswap). A pool whose tokens don't resolve stays present, without a pair.
func TestHandleProtocolDetail_HumanPairs(t *testing.T) {
	xlmSAC := testSAC(t, "native")
	usdcSAC := testSAC(t, "USDC-GA5ZSEJYB37JRC5AVCIA5MOP4RHTM335X2KGX3IHOJAPP5RE34K4KZVN")
	const unresolvable = "CUNKNOWNTOKEN00000000000000000000000000000000000000000ZZ"

	srv := v1.New(v1.Options{
		VerifiedCurrencies: newTestCatalogue(t),
		SoroswapPairs: &stubSoroswapPairsReader{pairs: []timescale.SoroswapPair{
			{PairStrkey: "CPAIRUSDC", Token0Strkey: xlmSAC, Token1Strkey: usdcSAC},
		}},
		ProtocolContracts: &stubProtocolContractsReader{projBySource: map[string][]string{
			// comet + aquarius rosters come from the projected-table fallback.
			"comet":    {"CCOMET1", "CCOMETNOTOK"},
			"aquarius": {"CAQUA1"},
		}},
		ProtocolPoolTokens: &stubProtocolPoolTokensReader{bySource: map[string]map[string][]string{
			"comet": {
				"CCOMET1": {xlmSAC, usdcSAC},
				// CCOMETNOTOK intentionally absent → no pair, but the row renders.
			},
			"aquarius": {
				// 3-token stableswap, one leg an unresolvable Soroban-native token.
				"CAQUA1": {xlmSAC, usdcSAC, unresolvable},
			},
		}},
	})
	ts := httpTestServer(t, srv)

	// ── soroswap: token0/token1 → "XLM/USDC" ──
	sw := decodeProtocolDetail(t, ts.URL+"/v1/protocols/soroswap")
	pair := findContract(t, sw, "CPAIRUSDC")
	if pair.Pair != "XLM/USDC" {
		t.Errorf("soroswap pair = %q, want XLM/USDC", pair.Pair)
	}
	if len(pair.TokenSymbols) != 2 || pair.TokenSymbols[0] != "XLM" || pair.TokenSymbols[1] != "USDC" {
		t.Errorf("soroswap token_symbols = %v, want [XLM USDC]", pair.TokenSymbols)
	}
	// The raw contracts are retained alongside the human labels.
	if len(pair.Tokens) != 2 || pair.Tokens[0] != xlmSAC || pair.Tokens[1] != usdcSAC {
		t.Errorf("soroswap tokens = %v, want the raw SAC pair", pair.Tokens)
	}
	if pair.Token0 != xlmSAC || pair.Token1 != usdcSAC {
		t.Errorf("soroswap token0/token1 dropped: %q %q", pair.Token0, pair.Token1)
	}

	// ── comet: PoolTokens map → "XLM/USDC"; a token-less pool stays bare ──
	cm := decodeProtocolDetail(t, ts.URL+"/v1/protocols/comet")
	if got := findContract(t, cm, "CCOMET1").Pair; got != "XLM/USDC" {
		t.Errorf("comet pair = %q, want XLM/USDC", got)
	}
	bare := findContract(t, cm, "CCOMETNOTOK")
	if bare.Pair != "" || len(bare.TokenSymbols) != 0 {
		t.Errorf("token-less comet pool carried a pair: %+v", bare)
	}

	// ── aquarius: 3-token stableswap, unresolvable leg → truncated symbol ──
	aq := decodeProtocolDetail(t, ts.URL+"/v1/protocols/aquarius")
	pool := findContract(t, aq, "CAQUA1")
	wantPair := "XLM/USDC/" + shortTokenLabel(unresolvable)
	if pool.Pair != wantPair {
		t.Errorf("aquarius pair = %q, want %q", pool.Pair, wantPair)
	}
	if len(pool.Tokens) != 3 {
		t.Errorf("aquarius tokens = %v, want 3 raw contracts", pool.Tokens)
	}
}

// shortTokenLabel mirrors the server's truncContract fallback for the
// assertion above (first 4 + ellipsis + last 4).
func shortTokenLabel(c string) string {
	if len(c) <= 8 {
		return c
	}
	return c[:4] + "…" + c[len(c)-4:]
}

// rosterProjectionCap mirrors the LIMIT 5000 every enumerating roster query
// carries (timescale.ListSourceContractsFromProjection). A protocol with more
// contracts than this can never have its count derived from an enumeration.
const rosterProjectionCap = 5000

// countingContractsReader is a contracts reader that also answers count-without-enumeration, like timescale.Store:
// `projection` is what enumeration returns (already capped) and `counts` is the source's true total.
type countingContractsReader struct {
	projection map[string][]string
	counts     map[string]int64
	countErr   error
}

func (r *countingContractsReader) ListProtocolContracts(context.Context, string) ([]timescale.ProtocolContract, error) {
	return nil, nil
}

func (r *countingContractsReader) ListSourceContractsFromProjection(_ context.Context, source string) ([]string, error) {
	return r.projection[source], nil
}

func (r *countingContractsReader) ProtocolContractIndex(context.Context) (map[string]string, error) {
	return nil, nil
}

func (r *countingContractsReader) CountSourceContracts(_ context.Context, source string) (int64, bool, error) {
	if r.countErr != nil {
		return 0, false, r.countErr
	}
	n, ok := r.counts[source]
	return n, ok, nil
}

// directoryContractCount returns one protocol's contract_count from
// GET /v1/protocols, plus the directory's coverage_note. found=false when the
// source was omitted from the directory.
func directoryContractCount(t *testing.T, base, name string) (count int, note string, found bool) {
	t.Helper()
	resp := mustGet(t, base+"/v1/protocols")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/protocols status = %d, want 200", resp.StatusCode)
	}
	var env struct {
		Data v1.ProtocolsView `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&env); err != nil {
		t.Fatalf("decode directory: %v", err)
	}
	for _, row := range env.Data.Protocols {
		if row.Name == name {
			return row.ContractCount, env.Data.CoverageNote, true
		}
	}
	return 0, env.Data.CoverageNote, false
}

// protocolDetail fetches GET /v1/protocols/{name}.
func protocolDetail(t *testing.T, base, name string) v1.ProtocolDetailView {
	t.Helper()
	resp := mustGet(t, base+"/v1/protocols/"+name)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/protocols/%s status = %d, want 200", name, resp.StatusCode)
	}
	var env struct {
		Data v1.ProtocolDetailView `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&env); err != nil {
		t.Fatalf("decode %s detail: %v", name, err)
	}
	return env.Data
}

// TestProtocolContractCount_TrueTotalNotZeroNotCap covers sorocredit, which deploys one child contract per position
// (116,124 on r1), beyond the roster's LIMIT 5000. An absent projection publishes 0 and a capped one 5,000, so the
// directory row and detail view must both publish the counted true total.
func TestProtocolContractCount_TrueTotalNotZeroNotCap(t *testing.T) {
	const trueCount = 116_124

	// Truncated enumeration: what a projection roster for sorocredit COULD
	// return, capped exactly as the served-tier query caps it.
	capped := make([]string, 0, rosterProjectionCap)
	for i := 0; i < rosterProjectionCap; i++ {
		capped = append(capped, fmt.Sprintf("CCHILD%05d", i))
	}

	cases := []struct {
		name       string
		projection map[string][]string
	}{
		// Production shape: sorocredit has no enumerating roster path at all,
		// so the roster is empty and the count is the only honest number.
		{name: "no enumeration path", projection: nil},
		// And when an enumeration exists it must not win: its cap is a wrong
		// number, not a smaller-but-true one.
		{name: "enumeration truncated at the cap", projection: map[string][]string{"sorocredit": capped}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reader := &countingContractsReader{
				projection: tc.projection,
				counts:     map[string]int64{"sorocredit": trueCount},
			}
			ts := httpTestServer(t, v1.New(v1.Options{ProtocolContracts: reader}))

			count, note, found := directoryContractCount(t, ts.URL, "sorocredit")
			if !found {
				t.Fatalf("sorocredit omitted from the directory (coverage_note=%q), want a row", note)
			}
			if count != trueCount {
				t.Errorf("directory contract_count = %d, want %d (0 = never counted, %d = the enumeration cap)",
					count, trueCount, rosterProjectionCap)
			}

			d := protocolDetail(t, ts.URL, "sorocredit")
			if d.ContractCount != trueCount {
				t.Errorf("detail contract_count = %d, want %d", d.ContractCount, trueCount)
			}
			if len(d.Contracts) > rosterProjectionCap {
				t.Errorf("detail contracts = %d entries, want at most the %d cap", len(d.Contracts), rosterProjectionCap)
			}
		})
	}
}

// TestProtocolContractCount_UncountedSourceKeepsRoster pins the untouched
// half: a source the counter has no count for (ok=false) still reports the
// length of its enumerated roster.
func TestProtocolContractCount_UncountedSourceKeepsRoster(t *testing.T) {
	reader := &countingContractsReader{
		projection: map[string][]string{"defindex": {"CVAULT1", "CVAULT2", "CVAULT3"}},
		counts:     map[string]int64{"sorocredit": 116_124},
	}
	ts := httpTestServer(t, v1.New(v1.Options{ProtocolContracts: reader}))

	count, note, found := directoryContractCount(t, ts.URL, "defindex")
	if !found {
		t.Fatalf("defindex omitted from the directory (coverage_note=%q), want a row", note)
	}
	if count != 3 {
		t.Errorf("defindex contract_count = %d, want 3 (its roster length)", count)
	}
	if d := protocolDetail(t, ts.URL, "defindex"); d.ContractCount != 3 || len(d.Contracts) != 3 {
		t.Errorf("defindex detail count=%d contracts=%d, want 3/3", d.ContractCount, len(d.Contracts))
	}
}

// TestProtocolContractCount_FailedCountOmitsNotZeros: an unreadable count omits the source and names it in
// coverage_note, never a fabricated contract_count: 0, matching the failed-roster-read contract.
func TestProtocolContractCount_FailedCountOmitsNotZeros(t *testing.T) {
	reader := &countingContractsReader{countErr: errors.New("served-tier count failed")}
	ts := httpTestServer(t, v1.New(v1.Options{ProtocolContracts: reader}))

	count, note, found := directoryContractCount(t, ts.URL, "sorocredit")
	if found {
		t.Fatalf("sorocredit published contract_count = %d after a failed count, want the source omitted", count)
	}
	if !strings.Contains(note, "sorocredit") {
		t.Errorf("coverage_note = %q, want it to name the omitted sorocredit", note)
	}
}

// rosterCacheStubReader counts ListProtocolContracts calls per source and
// can be made to fail for a chosen source — the two behaviours the
// roster-cache tests need (served-from-cache, and fail-omits-not-zeros).
type rosterCacheStubReader struct {
	mu        sync.Mutex
	bySource  map[string][]timescale.ProtocolContract
	proj      map[string][]string
	errFor    map[string]bool // sources whose registry read returns an error
	listCalls map[string]int  // per-source ListProtocolContracts call count
}

func (r *rosterCacheStubReader) ListProtocolContracts(_ context.Context, source string) ([]timescale.ProtocolContract, error) {
	r.mu.Lock()
	if r.listCalls == nil {
		r.listCalls = map[string]int{}
	}
	r.listCalls[source]++
	fail := r.errFor[source]
	rows := r.bySource[source]
	r.mu.Unlock()
	if fail {
		return nil, errors.New("served-tier roster read failed")
	}
	return rows, nil
}

func (r *rosterCacheStubReader) ListSourceContractsFromProjection(_ context.Context, source string) ([]string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.proj[source], nil
}

func (r *rosterCacheStubReader) ProtocolContractIndex(_ context.Context) (map[string]string, error) {
	return nil, nil
}

func (r *rosterCacheStubReader) callCount(source string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.listCalls[source]
}

// TestProtocolsList_RosterServedFromCache: a second /v1/protocols request must NOT re-scan the served tier for a roster;
// the count comes from the per-server SWR cache. Inline protocolRoster would read once per request.
func TestProtocolsList_RosterServedFromCache(t *testing.T) {
	reader := &rosterCacheStubReader{
		bySource: map[string][]timescale.ProtocolContract{
			"blend": {
				{Source: "blend", ContractID: "CPOOL1", FactoryID: "CFACTORY1", FirstLedger: 51_500_000},
				{Source: "blend", ContractID: "CPOOL2", FactoryID: "CFACTORY2", FirstLedger: 60_000_123},
			},
		},
	}
	ts := httpTestServer(t, v1.New(v1.Options{ProtocolContracts: reader}))

	for i := 0; i < 2; i++ {
		resp := mustGet(t, ts.URL+"/v1/protocols")
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("request %d: status = %d, want 200", i+1, resp.StatusCode)
		}
		// Confirm the count is actually served (2 pools folded with blend's
		// module extras) so the test is not passing on an omitted source.
		var env struct {
			Data struct {
				Protocols []struct {
					Name          string `json:"name"`
					ContractCount int    `json:"contract_count"`
				} `json:"protocols"`
			} `json:"data"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&env); err != nil {
			t.Fatalf("request %d: decode: %v", i+1, err)
		}
		blendCount, found := 0, false
		for _, p := range env.Data.Protocols {
			if p.Name == "blend" {
				blendCount, found = p.ContractCount, true
			}
		}
		if !found || blendCount < 2 {
			t.Fatalf("request %d: blend contract_count = %d (found=%v), want the real roster count", i+1, blendCount, found)
		}
	}

	if got := reader.callCount("blend"); got != 1 {
		t.Fatalf("blend registry read ran %d times across two requests, want 1 (roster must be served from cache, not re-scanned)", got)
	}
}

// TestProtocolsList_RosterFailureOmitsNotZeros: when a roster read fails with no last-good count, the source is omitted
// and named in coverage_note, never serialised with a fabricated contract_count: 0.
func TestProtocolsList_RosterFailureOmitsNotZeros(t *testing.T) {
	reader := &rosterCacheStubReader{
		bySource: map[string][]timescale.ProtocolContract{
			"blend": {
				{Source: "blend", ContractID: "CPOOL1", FactoryID: "CFACTORY1", FirstLedger: 51_500_000},
			},
		},
		errFor: map[string]bool{"blend": true},
	}
	ts := httpTestServer(t, v1.New(v1.Options{ProtocolContracts: reader}))

	resp := mustGet(t, ts.URL+"/v1/protocols")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	// Decode the raw JSON (not v1.ProtocolsView) so the test compiles against
	// the older wire shape too — the redness proof must not depend on the
	// new coverage_note Go field existing.
	var env struct {
		Data struct {
			Protocols []struct {
				Name          string `json:"name"`
				ContractCount int    `json:"contract_count"`
			} `json:"protocols"`
			CoverageNote string `json:"coverage_note"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&env); err != nil {
		t.Fatalf("decode: %v", err)
	}

	for _, p := range env.Data.Protocols {
		if p.Name == "blend" {
			t.Fatalf("blend has a failing roster read but was serialised with contract_count=%d — a failed read must be omitted, not published as a real zero", p.ContractCount)
		}
	}
	if !strings.Contains(env.Data.CoverageNote, "blend") {
		t.Fatalf("coverage_note = %q, want it to name the omitted degraded source blend", env.Data.CoverageNote)
	}
}

func TestProtocolsList_OmittedRowsAreNoStore(t *testing.T) {
	roster := map[string][]timescale.ProtocolContract{
		"blend": {{Source: "blend", ContractID: "CPOOL1", FactoryID: "CFACTORY1", FirstLedger: 51_500_000}},
	}
	healthy := v1.New(v1.Options{ProtocolContracts: &rosterCacheStubReader{bySource: roster}})
	if got := cacheControlOf(t, healthy, "/v1/protocols"); got != "public, max-age=60" {
		t.Errorf("full roster: Cache-Control = %q, want public, max-age=60", got)
	}
	failing := v1.New(v1.Options{ProtocolContracts: &rosterCacheStubReader{bySource: roster, errFor: map[string]bool{"blend": true}}})
	if got := cacheControlOf(t, failing, "/v1/protocols"); got != "no-store" {
		t.Errorf("roster read failed: Cache-Control = %q, want no-store", got)
	}
}

func envelopeStale(t *testing.T, url string) bool {
	t.Helper()
	resp := mustGet(t, url)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s: status = %d, want 200", url, resp.StatusCode)
	}
	var env struct {
		Data  json.RawMessage `json:"data"`
		Flags struct {
			Stale bool `json:"stale"`
		} `json:"flags"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&env); err != nil {
		t.Fatalf("decode %s: %v", url, err)
	}
	// Non-vacuity: the completeness summary must actually be served, so
	// flags.stale is qualifying a republished verdict.
	if !strings.Contains(string(env.Data), `"completeness":{"complete":true`) {
		t.Fatalf("GET %s served no completeness summary; flags.stale would be meaningless", url)
	}
	return env.Flags.Stale
}

// TestProtocols_StaleWhenRepublishedVerdictIsOld pins that /v1/protocols and /v1/protocols/{name} republish the
// completeness_snapshots rows /v1/coverage gates, so a 30h-old verdict raises flags.stale on all three.
func TestProtocols_StaleWhenRepublishedVerdictIsOld(t *testing.T) {
	snaps := []timescale.CompletenessSnapshot{{
		Source: "blend", Genesis: 51_499_546, Tip: 63_000_000, Watermark: 63_000_000,
		CoveragePct: 1, Complete: true, LakeComplete: true,
		SubstrateOK: true, RecognitionOK: true, ProjectionOK: true,
		ComputedAt:            time.Now().UTC().Add(-30 * time.Hour),
		ProjectionEvidencedAt: time.Now().UTC().Add(-30 * time.Hour),
	}}
	// The blend row is complete only when its folded Backstop and Emitter sources are too.
	for _, sub := range []string{"blend_backstop", "blend_emitter"} {
		s := snaps[0]
		s.Source = sub
		snaps = append(snaps, s)
	}
	old := httpTestServer(t, v1.New(v1.Options{CompletenessReader: &stubCompletenessReader{snaps: snaps}}))
	for _, path := range []string{"/v1/protocols", "/v1/protocols/blend"} {
		if !envelopeStale(t, old.URL+path) {
			t.Errorf("GET %s: flags.stale = false for a 30h-old verdict, want true "+
				"(/v1/coverage flags the same row stale)", path)
		}
	}
	if !coverageStaleFlag(t, old.URL) {
		t.Fatal("/v1/coverage flags.stale = false for the same row — the gate itself regressed")
	}

	for i := range snaps {
		snaps[i].ComputedAt = time.Now().UTC().Add(-5 * time.Minute)
	}
	fresh := httpTestServer(t, v1.New(v1.Options{CompletenessReader: &stubCompletenessReader{snaps: snaps}}))
	for _, path := range []string{"/v1/protocols", "/v1/protocols/blend"} {
		if envelopeStale(t, fresh.URL+path) {
			t.Errorf("GET %s: flags.stale = true for a 5-minute-old verdict", path)
		}
	}
}

func protocolDetailWith(t *testing.T, activity *stubProtocolActivityReader) v1.ProtocolDetailView {
	t.Helper()
	srv := v1.New(v1.Options{
		ProtocolContracts: &stubProtocolContractsReader{bySource: map[string][]timescale.ProtocolContract{
			"blend": {{Source: "blend", ContractID: "CPOOL1", FactoryID: "CFAC", FirstLedger: 51_500_000}},
		}},
		ProtocolActivity: activity,
	})
	resp := mustGet(t, httpTestServer(t, srv).URL+"/v1/protocols/blend")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	var body struct {
		Data v1.ProtocolDetailView `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	return body.Data
}

// The series and the breakdown are separate aggregations: a gap between them is estimation error, not events of a type.
func TestProtocolDetail_BreakdownGapIsNotServedAsUntyped(t *testing.T) {
	d := protocolDetailWith(t, &stubProtocolActivityReader{
		tip:       63_000_000,
		breakdown: []clickhouse.ProtocolEventTypeCount{{EventType: "supply", Count: 995}},
		daily:     []clickhouse.ProtocolDailyPoint{{Date: "2026-06-14", Events: 1000}},
	})
	if len(d.EventBreakdown) != 1 || d.EventBreakdown[0].EventType != "supply" {
		t.Errorf("event_breakdown = %+v, want the one counted type and no residual bucket", d.EventBreakdown)
	}
	if d.EventsTotal != 1000 {
		t.Errorf("events_total = %d, want 1000", d.EventsTotal)
	}
}

// A failed breakdown read must not leave a total over no types: the whole block is absent.
func TestProtocolDetail_FailedBreakdownServesNoAnalyticsBlock(t *testing.T) {
	d := protocolDetailWith(t, &stubProtocolActivityReader{
		tip:          63_000_000,
		breakdownErr: errors.New("clickhouse: memory limit exceeded"),
		daily:        []clickhouse.ProtocolDailyPoint{{Date: "2026-06-14", Events: 1000}},
	})
	if len(d.EventBreakdown) != 0 || len(d.ActivitySeries) != 0 || d.EventsTotal != 0 || d.ActivityWindowDays != 0 {
		t.Errorf("half-filled analytics served: breakdown=%+v series=%+v total=%d window=%d",
			d.EventBreakdown, d.ActivitySeries, d.EventsTotal, d.ActivityWindowDays)
	}
}

// events24hOrNeg flattens the optional count for comparisons; -1 is "absent".
func events24hOrNeg(n *int64) int64 {
	if n == nil {
		return -1
	}
	return *n
}
