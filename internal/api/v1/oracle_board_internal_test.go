package v1

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"math/big"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/canonical"
	"github.com/Stellar-Index/StellarIndex/internal/divergence"
	"github.com/Stellar-Index/StellarIndex/internal/pricingguard"
	"github.com/Stellar-Index/StellarIndex/internal/sources/external"
	"github.com/Stellar-Index/StellarIndex/internal/storage/timescale"
)

type boardStubPrices struct {
	snaps map[string]PriceSnapshot
	err   error
}

func (p boardStubPrices) LatestPrice(_ context.Context, a, q canonical.Asset) (PriceSnapshot, []string, bool, error) {
	if p.err != nil {
		return PriceSnapshot{}, nil, false, p.err
	}
	s, ok := p.snaps[a.String()+"/"+q.String()]
	if !ok {
		return PriceSnapshot{}, nil, false, ErrPriceNotFound
	}
	return s, []string{"sdex"}, false, nil
}

func (boardStubPrices) RecentClosedSnapshots(context.Context, canonical.Asset, canonical.Asset, int) ([]PriceSnapshot, error) {
	return nil, nil
}

type boardStubOracle struct{ rows []canonical.OracleUpdate }

func (o boardStubOracle) LatestOracleUpdatesForAsset(context.Context, canonical.Asset, string) ([]canonical.OracleUpdate, error) {
	return nil, nil
}

func (o boardStubOracle) LatestOracleUpdatesForAssets(context.Context, []canonical.Asset, string) ([]canonical.OracleUpdate, error) {
	return nil, nil
}

func (o boardStubOracle) LatestOracleStreams(context.Context) ([]canonical.OracleUpdate, error) {
	return o.rows, nil
}

func boardUpdate(src string, a canonical.Asset, raw string, dec uint8, ts time.Time) canonical.OracleUpdate {
	usd, _ := canonical.NewFiatAsset("USD")
	v, _ := new(big.Int).SetString(raw, 10)
	return canonical.OracleUpdate{Source: src, Asset: a, Quote: usd, Price: canonical.NewAmount(v), Decimals: dec, Timestamp: ts}
}

func TestDivergenceBps_ExactAt128Bit(t *testing.T) {
	// The oracle is 2^100 × 1001 at 18 dp and ours exactly 1000/1001 of it, far past int64 and float64 precision:
	// (ours − oracle) / oracle = −1/1001 → −9.99000999… bps, truncated toward zero.
	unit := new(big.Int).Lsh(big.NewInt(1), 100)
	raw := new(big.Int).Mul(unit, big.NewInt(1001))
	ours := new(big.Rat).SetFrac(new(big.Int).Mul(unit, big.NewInt(1000)), new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil))
	got, ok := divergenceBps(raw, 18, ours.FloatString(18))
	if !ok || got != "-9.99" {
		t.Fatalf("divergenceBps = %q, %v; want -9.99", got, ok)
	}
	exact, ok := divergenceBps(big.NewInt(99_990), 0, "100000")
	if !ok || exact != "1.00" {
		t.Fatalf("divergenceBps(oracle 99990, ours 100000) = %q, want 1.00 (ours above the oracle is positive)", exact)
	}
	if _, ok := divergenceBps(big.NewInt(0), 0, "1"); ok {
		t.Fatal("a zero oracle price must yield no divergence, not a division")
	}
	if _, ok := divergenceBps(big.NewInt(1), 0, "0"); ok {
		t.Fatal("a zero our-price must yield no divergence, not a division")
	}
	for _, tc := range []struct {
		in   *big.Rat
		want string
	}{{big.NewRat(-1, 1000), "-0.00"}, {big.NewRat(5, 1), "5.00"}, {big.NewRat(-12345, 100), "-123.45"}, {big.NewRat(1, 3), "0.33"}} {
		if got := boardBpsString(tc.in); got != tc.want {
			t.Errorf("boardBpsString(%s) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestOracleBoard_TwoMarketsForOneAssetStaySeparate(t *testing.T) {
	now := time.Now().UTC()
	xlm, _ := canonical.NewCryptoAsset("XLM")
	prices := boardStubPrices{snaps: map[string]PriceSnapshot{
		"crypto:XLM/fiat:USD": {Price: "0.25", PriceType: "vwap", ObservedAt: WireTime(now)},
		"native/fiat:USD":     {Price: "0.26", PriceType: "vwap", ObservedAt: WireTime(now)},
	}}
	s := New(Options{Prices: prices})
	view := s.oracleBoardFrom(context.Background(), []canonical.OracleUpdate{
		boardUpdate("reflector-cex", xlm, "25000000000000", 14, now),
		boardUpdate("band", canonical.NativeAsset(), "260000000", 9, now),
	}, now)
	if len(view.Entries) != 2 {
		t.Fatalf("entries = %d, want 2: two prices of ours are two markets", len(view.Entries))
	}
	for _, e := range view.Entries {
		if e.Market == nil || *e.Market != e.AssetID {
			t.Errorf("entry %s market = %v, want its own spelling as the label", e.AssetID, e.Market)
		}
		if e.Readings[0].DivergenceBps == nil || *e.Readings[0].DivergenceBps != "0.00" {
			t.Errorf("entry %s compared against the other market's price: %+v", e.AssetID, e.Readings[0])
		}
	}
}

func TestOracleBoard_CodeAloneNeverGroups(t *testing.T) {
	now := time.Now().UTC()
	circle, _ := canonical.NewClassicAsset("USDC", "GA5ZSEJYB37JRC5AVCIA5MOP4RHTM335X2KGX3IHOJAPP5RE34K4KZVN")
	fake, _ := canonical.NewClassicAsset("USDC", "GBBD47IF6LWK7P7MDEVSCWR7DPUWV3NY3DTQEVFL4NAT4AQH3ZLLFLA5")
	s := New(Options{Prices: boardStubPrices{}})
	view := s.oracleBoardFrom(context.Background(), []canonical.OracleUpdate{
		boardUpdate("reflector-dex", circle, "100000000000000", 14, now),
		boardUpdate("reflector-dex", fake, "50000000000000", 14, now),
	}, now)
	if len(view.Entries) != 2 {
		t.Fatalf("entries = %d, want 2: (code, issuer) is the identity", len(view.Entries))
	}
}

func TestOracleBoard_IndependenceAndGate(t *testing.T) {
	const copySrc = "test-consumer-copy"
	external.Registry[copySrc] = external.Metadata{Class: external.ClassOracle, ConsumerCopy: true}
	t.Cleanup(func() { delete(external.Registry, copySrc) })
	if got := notIndependentReason(copySrc); got != boardConsumerCopy {
		t.Errorf("consumer copy reason = %q", got)
	}
	if got := notIndependentReason("reflector-dex"); got != boardSameBook {
		t.Errorf("reflector-dex reason = %q", got)
	}
	if got := notIndependentReason("redstone"); got != "" {
		t.Errorf("redstone reason = %q, want independent", got)
	}

	now := time.Now().UTC()
	btc, _ := canonical.NewCryptoAsset("BTC")
	prices := boardStubPrices{snaps: map[string]PriceSnapshot{"crypto:BTC/fiat:USD": {Price: "100", PriceType: "vwap", ObservedAt: WireTime(now)}}}
	s := New(Options{Prices: prices})
	view := s.oracleBoardFrom(context.Background(), []canonical.OracleUpdate{
		boardUpdate(copySrc, btc, "200", 0, now),
		boardUpdate("redstone", btc, "101", 0, now),
		boardUpdate("pyth-onchain", btc, "100", 0, now),
		boardUpdate("coingecko", btc, "100", 0, now),
		boardUpdate("tiingo", btc, "100", 0, now),    // redistribution-barred
		boardUpdate("chainlink", btc, "100", 0, now), // retired
	}, now)
	e := view.Entries[0]
	if e.SourceCount != 2 {
		t.Fatalf("source_count = %d, want 2: barred pyth-onchain and tiingo, retired chainlink and non-oracle coingecko are not served", e.SourceCount)
	}
	if e.MaxAbsDivergenceBps == nil || *e.MaxAbsDivergenceBps != "99.00" {
		t.Errorf("max = %v, want 99.00 from redstone only (the consumer copy's 5000 bps is excluded)", e.MaxAbsDivergenceBps)
	}
}

// TestOracleBoard_BpsMatchesTheWorker: the board's divergence is the alert feed's delta, same sign and denominator.
func TestOracleBoard_BpsMatchesTheWorker(t *testing.T) {
	for _, c := range []struct{ ours, oracleRaw string }{{"0.25", "2525"}, {"100000", "999900"}, {"1.5", "15"}} {
		got, ok := divergenceBps(mustBig(c.oracleRaw), 4, c.ours)
		if !ok {
			t.Fatalf("%v: no divergence", c)
		}
		ours, _ := new(big.Rat).SetString(c.ours)
		oracle := new(big.Rat).SetFrac(mustBig(c.oracleRaw), big.NewInt(10_000))
		of, _ := ours.Float64()
		rf, _ := oracle.Float64()
		worker := divergence.DeltaPct(of, rf) * 100
		g, _ := new(big.Rat).SetString(got)
		gf, _ := g.Float64()
		if math.Abs(gf-worker) > 0.01 {
			t.Errorf("%v: board %s bps, worker %.6f bps", c, got, worker)
		}
	}
}

func mustBig(s string) *big.Int {
	v, _ := new(big.Int).SetString(s, 10)
	return v
}

type boardStubDivergences struct{ rows []timescale.DivergenceRow }

func (d boardStubDivergences) ListDivergenceLatest(context.Context, int, bool, int) ([]timescale.DivergenceRow, error) {
	return d.rows, nil
}

func (boardStubDivergences) ListDivergenceSeries(context.Context, []string, []string, int) ([]timescale.DivergenceSeriesPoint, error) {
	return nil, nil
}

func TestOracleBoard_MonitoredKeysOnTheFamily(t *testing.T) {
	now := time.Now().UTC()
	s := New(Options{Prices: boardStubPrices{}, Divergences: boardStubDivergences{rows: []timescale.DivergenceRow{{AssetID: "crypto:XLM", QuoteID: "fiat:USD"}}}})
	view := s.oracleBoardFrom(context.Background(), []canonical.OracleUpdate{boardUpdate("band", canonical.NativeAsset(), "25", 2, now)}, now)
	if !view.Entries[0].DivergenceMonitored {
		t.Fatal("a native row must read as monitored when the worker compared crypto:XLM, the same family")
	}
}

// flipPrices answers native's first read at one bucket and every later read at the next, as a bucket closing mid-fill would.
type flipPrices struct {
	t0, t1 time.Time
	calls  map[string]int
	mu     sync.Mutex
}

func (p *flipPrices) LatestPrice(_ context.Context, a, q canonical.Asset) (PriceSnapshot, []string, bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	k := a.String() + "/" + q.String()
	p.calls[k]++
	at := p.t1
	if k == "native/fiat:USD" && p.calls[k] == 1 {
		at = p.t0
	}
	return PriceSnapshot{Price: "0.25", PriceType: "vwap", ObservedAt: WireTime(at)}, []string{"sdex"}, false, nil
}

func (*flipPrices) RecentClosedSnapshots(context.Context, canonical.Asset, canonical.Asset, int) ([]PriceSnapshot, error) {
	return nil, nil
}

func TestOracleBoard_BucketBoundaryDoesNotSplitOneMarket(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Minute)
	xlm, _ := canonical.NewCryptoAsset("XLM")
	s := New(Options{Prices: &flipPrices{t0: now.Add(-time.Minute), t1: now, calls: map[string]int{}}})
	view := s.oracleBoardFrom(context.Background(), []canonical.OracleUpdate{
		boardUpdate("reflector-cex", xlm, "25", 2, now),
		boardUpdate("band", canonical.NativeAsset(), "25", 2, now),
	}, now)
	if len(view.Entries) != 1 || view.Entries[0].Market != nil {
		t.Fatalf("entries = %+v, want one XLM market: the family is re-read when its spellings disagree", view.Entries)
	}
}

// TestOracleBoard_ScamIssuerWithheldThroughPrice: a flagged issuer withholds our price on /v1/price, so the board shows no
// price and no divergence for it.
func TestOracleBoard_ScamIssuerWithheldThroughPrice(t *testing.T) {
	now := time.Now().UTC()
	scam, _ := canonical.NewClassicAsset("USDC", "GBBD47IF6LWK7P7MDEVSCWR7DPUWV3NY3DTQEVFL4NAT4AQH3ZLLFLA5")
	servers := map[string]*Server{
		// The gated store read refuses the pair itself.
		"store gate": New(Options{Prices: boardStubPrices{err: PriceWithheldError(pricingguard.WithheldFlaggedIssuer)}}),
		// The handler's own gate before the cached-VWAP layer, which carries a price for the pair.
		"handler gate": New(Options{
			Prices: boardStubPrices{}, Scam: boardScamGate{issuer: scam.Issuer},
			Triangulated: boardCachedVWAP{value: "1"},
		}),
	}
	for name, s := range servers {
		e := s.oracleBoardFrom(context.Background(), []canonical.OracleUpdate{boardUpdate("reflector-dex", scam, "1", 0, now)}, now).Entries[0]
		if e.OurPrice.Status != boardWithheld || e.OurPrice.Price != nil || e.OurPrice.WithheldReason == nil ||
			*e.OurPrice.WithheldReason != string(PriceWithheldScamIssuer) || e.Readings[0].DivergenceBps != nil {
			t.Errorf("%s: entry = %+v, want withheld scam_issuer with no price or divergence", name, e.OurPrice)
		}
	}
}

type boardCachedVWAP struct{ value string }

func (c boardCachedVWAP) LookupTriangulatedVWAP(context.Context, canonical.Asset, canonical.Asset, time.Duration) (CachedVWAP, bool, error) {
	return CachedVWAP{Value: c.value, ObservedAt: time.Now().UTC()}, true, nil
}

type boardScamGate struct{ issuer string }

func (g boardScamGate) Withheld(_ context.Context, base canonical.Asset, _ string) bool {
	return base.Issuer == g.issuer
}

// TestOracleBoard_CacheServesStaleAndRefusesAWhollyFailedFill: a board past its life is served flagged stale with its own
// fill time while the refresh fails, and a cold fill in which every price read failed is a 503, never a cached board.
func TestOracleBoard_CacheServesStaleAndRefusesAWhollyFailedFill(t *testing.T) {
	now := time.Now().UTC()
	btc, _ := canonical.NewCryptoAsset("BTC")
	rows := []canonical.OracleUpdate{boardUpdate("redstone", btc, "101", 0, now)}

	down := New(Options{Prices: boardStubPrices{err: errors.New("db down")}, Oracle: boardStubOracle{rows: rows}})
	rec := httptest.NewRecorder()
	down.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/oracle/board", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("every price unreadable: status %d, want 503", rec.Code)
	}

	oracle := &switchOracle{rows: rows}
	s := New(Options{Prices: boardStubPrices{}, Oracle: oracle})
	clock := now
	c := s.oracleBoardCache()
	c.now = func() time.Time { return clock }
	get := func() (int, Flags, string) {
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/oracle/board", nil))
		var body struct {
			AsOf  string `json:"as_of"`
			Flags Flags  `json:"flags"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &body)
		return rec.Code, body.Flags, body.AsOf
	}
	code, flags, firstAsOf := get()
	if code != http.StatusOK || flags.Stale {
		t.Fatalf("fresh fill: status %d stale=%v", code, flags.Stale)
	}
	oracle.setErr(errors.New("oracle store down"))
	clock = now.Add(10 * oracleBoardTTL)
	code, flags, asOf := get()
	if code != http.StatusOK || !flags.Stale || asOf != firstAsOf {
		t.Fatalf("stale serve: status %d stale=%v as_of %s, want 200 stale with the original fill time %s", code, flags.Stale, asOf, firstAsOf)
	}
}

// TestOracleBoard_RoutesAsALiteral: /v1/oracle/board reaches the board handler, not any parameterised /v1/oracle/ sibling.
func TestOracleBoard_RoutesAsALiteral(t *testing.T) {
	s := New(Options{})
	_, pattern := s.mux.Handler(httptest.NewRequest(http.MethodGet, "/v1/oracle/board", nil))
	if pattern != "GET /v1/oracle/board" {
		t.Fatalf("/v1/oracle/board matched %q, want its own literal route", pattern)
	}
}

type switchOracle struct {
	boardStubOracle
	rows []canonical.OracleUpdate
	mu   sync.Mutex
	err  error
}

func (o *switchOracle) setErr(err error) { o.mu.Lock(); o.err = err; o.mu.Unlock() }

func (o *switchOracle) LatestOracleStreams(context.Context) ([]canonical.OracleUpdate, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.rows, o.err
}

func TestOracleBoard_UnavailableOurPriceIsNullNotZero(t *testing.T) {
	now := time.Now().UTC()
	btc, _ := canonical.NewCryptoAsset("BTC")
	s := New(Options{Prices: boardStubPrices{err: errors.New("db down")}})
	view := s.oracleBoardFrom(context.Background(), []canonical.OracleUpdate{boardUpdate("redstone", btc, "101", 0, now)}, now)
	r := view.Entries[0].Readings[0]
	if r.DivergenceBps != nil || r.Reason == nil || *r.Reason != boardUnavailable || view.Entries[0].OurPrice.Price != nil {
		t.Fatalf("reading = %+v our=%+v, want null divergence with reason unavailable", r, view.Entries[0].OurPrice)
	}
}

func TestOracleBoard_Handler(t *testing.T) {
	now := time.Now().UTC()
	btc, _ := canonical.NewCryptoAsset("BTC")
	s := New(Options{Prices: boardStubPrices{}, Oracle: boardStubOracle{rows: []canonical.OracleUpdate{boardUpdate("redstone", btc, "101", 0, now)}}})
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/oracle/board", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	var body struct {
		Data OracleBoardView `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || len(body.Data.Entries) != 1 {
		t.Fatalf("body %s err %v", rec.Body.String(), err)
	}
	if got := body.Data.Entries[0].OurPrice.Status; got != boardNoMarketPrice {
		t.Errorf("our_price.status = %q, want no_market_price", got)
	}

	empty := New(Options{})
	rec = httptest.NewRecorder()
	empty.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/oracle/board", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("unwired board status %d", rec.Code)
	}
}
