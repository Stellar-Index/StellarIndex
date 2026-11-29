package v1

import (
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/canonical"
	"github.com/Stellar-Index/StellarIndex/internal/sources/external"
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
	// 2^100 + 1 at 18 dp against an our-price one unit below it in the last place: far past int64 and float64 precision.
	raw := new(big.Int).Add(new(big.Int).Lsh(big.NewInt(1), 100), big.NewInt(1))
	oracle := new(big.Rat).SetFrac(raw, new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil))
	ours := new(big.Rat).Mul(oracle, big.NewRat(1000, 1001)) // oracle is ours × 1.001 → +10 bps exactly
	got, ok := divergenceBps(raw, 18, ours.FloatString(40))
	if !ok || got != "10.00" && got != "9.99" {
		t.Fatalf("divergenceBps = %q, %v; want ≈10.00 computed exactly", got, ok)
	}
	exact, ok := divergenceBps(big.NewInt(99_990), 0, "100000")
	if !ok || exact != "-1.00" {
		t.Fatalf("divergenceBps(99990 vs 100000) = %q, want -1.00", exact)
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
	}, now)
	e := view.Entries[0]
	if e.SourceCount != 2 {
		t.Fatalf("source_count = %d, want 2: barred pyth-onchain and non-oracle coingecko are not served", e.SourceCount)
	}
	if e.MaxAbsDivergenceBps == nil || *e.MaxAbsDivergenceBps != "100.00" {
		t.Errorf("max = %v, want 100.00 from redstone only (the consumer copy's 10000 bps is excluded)", e.MaxAbsDivergenceBps)
	}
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
