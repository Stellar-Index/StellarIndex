//go:build integration

package integration_test

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	v1 "github.com/Stellar-Index/StellarIndex/internal/api/v1"
	c "github.com/Stellar-Index/StellarIndex/internal/canonical"
	"github.com/Stellar-Index/StellarIndex/internal/pricingguard"
	"github.com/Stellar-Index/StellarIndex/internal/storage/timescale"
)

// boardPrices stands in for the prices_1m reader only; the oracle side is the real LatestOracleStreams read.
type boardPrices struct {
	snaps map[string]v1.PriceSnapshot
	stale map[string]bool
	errs  map[string]error
}

func (p boardPrices) LatestPrice(_ context.Context, a, q c.Asset) (v1.PriceSnapshot, []string, bool, error) {
	k := a.String() + "/" + q.String()
	if err := p.errs[k]; err != nil {
		return v1.PriceSnapshot{}, nil, false, err
	}
	s, ok := p.snaps[k]
	if !ok {
		return v1.PriceSnapshot{}, nil, false, v1.ErrPriceNotFound
	}
	return s, []string{"sdex"}, p.stale[k], nil
}

func (boardPrices) RecentClosedSnapshots(context.Context, c.Asset, c.Asset, int) ([]v1.PriceSnapshot, error) {
	return nil, nil
}

type boardRead struct {
	Source            string  `json:"source"`
	AssetID           string  `json:"asset_id"`
	Price             any     `json:"price"`
	Stale             bool    `json:"stale"`
	Independent       bool    `json:"independent"`
	NotIndependentWhy *string `json:"not_independent_reason"`
	DivergenceBps     any     `json:"divergence_bps"`
	Reason            *string `json:"reason"`
}

type boardEntry struct {
	AssetID     string   `json:"asset_id"`
	QuoteID     string   `json:"quote_id"`
	Spellings   []string `json:"spellings"`
	Mapped      bool     `json:"mapped"`
	SourceCount int      `json:"source_count"`
	OurPrice    struct {
		Status    string  `json:"status"`
		Price     any     `json:"price"`
		PriceType *string `json:"price_type"`
		Stale     bool    `json:"stale"`
	} `json:"our_price"`
	MaxAbs   any         `json:"max_abs_divergence_bps"`
	Readings []boardRead `json:"readings"`
}

// TestOracleBoard_ProductionRead seeds oracle_updates and reads /v1/oracle/board through the real handler and store.
func TestOracleBoard_ProductionRead(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	dsn := startTimescale(t, ctx)
	applyMigrations(t, dsn)
	store, err := timescale.Open(ctx, dsn)
	if err != nil {
		t.Fatalf("store open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	usd, _ := c.NewFiatAsset("USD")
	crypto := func(code string) c.Asset { a, _ := c.NewCryptoAsset(code); return a }
	raw, _ := c.NewOracleRawAsset("NOTACOIN")
	now := time.Now().UTC().Truncate(time.Second)
	amt := func(s string) c.Amount { v, _ := new(big.Int).SetString(s, 10); return c.NewAmount(v) }
	op := 0
	seed := func(src string, a c.Asset, price string, dec uint8, ts time.Time) {
		op++
		u := c.OracleUpdate{
			Source: src, Ledger: 52_430_010, TxHash: fmt.Sprintf("%064x", op), OpIndex: uint32(op),
			Timestamp: ts, Asset: a, Quote: usd, Price: amt(price), Decimals: dec,
		}
		if err := store.InsertOracleUpdate(ctx, u); err != nil {
			t.Fatalf("InsertOracleUpdate(%s %s): %v", src, a, err)
		}
	}
	// BTC, three sources; the 18-dp reading is above 2^64, so the bps arithmetic runs at 128-bit scale.
	seed("reflector-cex", crypto("BTC"), "100001000000000000000000", 18, now)
	seed("redstone", crypto("BTC"), "9999000000000", 8, now)
	seed("band", crypto("BTC"), "100250000000000", 9, now)
	seed("pyth-onchain", crypto("BTC"), "10000000000000", 8, now) // redistribution-barred: never served
	// XLM under two spellings, one market; reflector-dex reads the same book our VWAP does.
	seed("reflector-cex", crypto("XLM"), "25250000000000", 14, now)
	seed("band", c.NativeAsset(), "240000000", 9, now)
	seed("reflector-dex", c.NativeAsset(), "30000000000000", 14, now)
	seed("redstone", crypto("USDC"), "100010000", 8, now)                              // our price is a declared peg
	seed("band", crypto("ETH"), "3000000000000", 9, now)                               // thin-withheld
	seed("redstone", crypto("SOL"), "15000000000", 8, now)                             // our price stale
	seed("reflector-cex", crypto("DOGE"), "10000000000000", 14, now.Add(-3*time.Hour)) // stale reading
	seed("reflector-cex", raw, "12420000000000", 14, now)

	snap := func(a, price, typ string) v1.PriceSnapshot {
		return v1.PriceSnapshot{AssetID: a, Quote: "fiat:USD", Price: price, PriceType: typ, ObservedAt: v1.WireTime(now)}
	}
	prices := boardPrices{
		snaps: map[string]v1.PriceSnapshot{
			"crypto:BTC/fiat:USD":  snap("crypto:BTC", "100000", "vwap"),
			"crypto:XLM/fiat:USD":  snap("crypto:XLM", "0.25", "vwap"),
			"crypto:USDC/fiat:USD": snap("crypto:USDC", "1.000000000000", "peg"),
			"crypto:SOL/fiat:USD":  snap("crypto:SOL", "150", "vwap"),
			"crypto:DOGE/fiat:USD": snap("crypto:DOGE", "0.1", "vwap"),
		},
		stale: map[string]bool{"crypto:SOL/fiat:USD": true},
		errs:  map[string]error{"crypto:ETH/fiat:USD": v1.PriceWithheldError(pricingguard.WithheldThinMarket)},
	}
	srv := httptest.NewServer(v1.New(v1.Options{Oracle: store, Prices: prices}).Handler())
	t.Cleanup(srv.Close)

	resp, err := http.Get(srv.URL + "/v1/oracle/board")
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}
	var body struct {
		Data struct {
			Entries []boardEntry `json:"entries"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	xlm := c.CanonicalAsset(c.NativeAsset()).String()
	wantOrder := []string{"crypto:BTC", xlm, "crypto:DOGE", "crypto:ETH", "crypto:SOL", "crypto:USDC", raw.String()}
	if xlm < "crypto:BTC" {
		wantOrder[0], wantOrder[1] = xlm, "crypto:BTC"
	}
	var got []string
	byID := map[string]boardEntry{}
	for _, e := range body.Data.Entries {
		got = append(got, e.AssetID)
		byID[e.AssetID] = e
	}
	if fmt.Sprint(got) != fmt.Sprint(wantOrder) {
		t.Fatalf("order = %v, want %v (most sources first, ties by asset id, one XLM row)", got, wantOrder)
	}

	bps := func(e boardEntry, src string) (any, string) {
		for _, r := range e.Readings {
			if r.Source == src {
				if _, ok := r.Price.(string); !ok {
					t.Errorf("%s %s price %#v is not a string", e.AssetID, src, r.Price)
				}
				reason := ""
				if r.Reason != nil {
					reason = *r.Reason
				}
				return r.DivergenceBps, reason
			}
		}
		t.Fatalf("%s: no %s reading", e.AssetID, src)
		return nil, ""
	}
	btc := byID["crypto:BTC"]
	// (ours − oracle) / oracle × 10^4, the divergence worker's convention, truncated toward zero.
	for src, want := range map[string]string{"reflector-cex": "-0.09", "redstone": "1.00", "band": "-24.93"} {
		if got, _ := bps(btc, src); got != want {
			t.Errorf("BTC %s bps = %#v, want %q", src, got, want)
		}
	}
	if btc.SourceCount != 3 || btc.MaxAbs != "24.93" {
		t.Errorf("BTC source_count=%d max=%#v, want 3 and \"24.93\" (pyth-onchain not served)", btc.SourceCount, btc.MaxAbs)
	}

	x := byID[xlm]
	if len(x.Spellings) != 2 || x.SourceCount != 3 {
		t.Errorf("XLM spellings=%v sources=%d, want both spellings merged over 3 sources", x.Spellings, x.SourceCount)
	}
	if got, _ := bps(x, "band"); got != "416.66" {
		t.Errorf("XLM band bps = %#v, want 416.66", got)
	}
	for _, r := range x.Readings {
		if r.Source == "reflector-dex" && (r.Independent || r.NotIndependentWhy == nil || *r.NotIndependentWhy != "same_book") {
			t.Errorf("reflector-dex reading = %+v, want independent=false same_book", r)
		}
	}
	if x.MaxAbs != "416.66" {
		t.Errorf("XLM max = %#v, want 416.66 (reflector-dex's -1666.66 bps is not independent)", x.MaxAbs)
	}

	for id, want := range map[string]string{"crypto:USDC": "declared_peg", "crypto:ETH": "thin_withheld", "crypto:SOL": "stale", "crypto:DOGE": "stale", raw.String(): "unmapped"} {
		e := byID[id]
		got, reason := bps(e, e.Readings[0].Source)
		if got != nil || reason != want {
			t.Errorf("%s divergence=%#v reason=%q, want null and %q", id, got, reason, want)
		}
		if e.MaxAbs != nil {
			t.Errorf("%s max_abs = %#v, want null", id, e.MaxAbs)
		}
	}
	if e := byID["crypto:ETH"]; e.OurPrice.Price != nil || e.OurPrice.Status != "thin_withheld" {
		t.Errorf("thin our_price = %+v, want null price with status thin_withheld", e.OurPrice)
	}
	if e := byID["crypto:USDC"]; e.OurPrice.Status != "declared_peg" {
		t.Errorf("peg our_price = %+v", e.OurPrice)
	}
	if e := byID[raw.String()]; e.Mapped || e.OurPrice.Status != "unmapped" || e.OurPrice.Price != nil {
		t.Errorf("raw entry = %+v, want mapped=false, no our price", e)
	}
	if !byID["crypto:DOGE"].Readings[0].Stale {
		t.Error("a 3h-old reading against a 1h comparability ceiling must be stale")
	}
}
