package v1_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	v1 "github.com/Stellar-Index/StellarIndex/internal/api/v1"
	"github.com/Stellar-Index/StellarIndex/internal/canonical"
	"github.com/Stellar-Index/StellarIndex/internal/pricingguard"
	"github.com/Stellar-Index/StellarIndex/internal/storage/timescale"
)

// issPairStore measures only the books it lists, as prices_1m does: an issuance's fiat:USD "market" holds no on-chain trade.
type issPairStore map[string]timescale.MarketSubstance

func (s issPairStore) measure(bases, quotes []canonical.Asset) timescale.MarketSubstance {
	for _, b := range bases {
		for _, q := range quotes {
			if m, ok := s[b.String()+"/"+q.String()]; ok {
				return m
			}
		}
	}
	return timescale.MarketSubstance{VolumeUSD: "0"}
}

func (s issPairStore) PairMarketSubstance(_ context.Context, bases, quotes []canonical.Asset, _ time.Duration) (timescale.MarketSubstance, error) {
	return s.measure(bases, quotes), nil
}

func (s issPairStore) PairMarketSubstanceAt(_ context.Context, bases, quotes []canonical.Asset, _ time.Time, _ time.Duration, _ timescale.HistoryGranularity) (timescale.MarketSubstance, error) {
	return s.measure(bases, quotes), nil
}

// issDownStore fails every substance read, as a database outage does.
type issDownStore struct{}

func (issDownStore) PairMarketSubstance(context.Context, []canonical.Asset, []canonical.Asset, time.Duration) (timescale.MarketSubstance, error) {
	return timescale.MarketSubstance{}, errors.New("connection refused")
}

func (issDownStore) PairMarketSubstanceAt(context.Context, []canonical.Asset, []canonical.Asset, time.Time, time.Duration, timescale.HistoryGranularity) (timescale.MarketSubstance, error) {
	return timescale.MarketSubstance{}, errors.New("connection refused")
}

// TestStellarIssuance_UnmeasuredGateIsAReadFailure: when the issuance's books cannot be measured the stand-in reports a read
// failure as the route does elsewhere (a 503 price-unavailable; the batch id on `unread`, not `withheld`), and a peg is kept.
func TestStellarIssuance_UnmeasuredGateIsAReadFailure(t *testing.T) {
	o := issGateOptions(t, false)
	o.Substance = pricingguard.NewSubstanceGate(issDownStore{}, pricingguard.SubstanceGateOptions{})
	srv := startHTTPTest(t, v1.New(o).Handler())
	code, body := issuanceGet(t, srv.URL, "crypto:USDT0", "fiat:USD", false)
	if typ, _ := body["type"].(string); code != 503 || !strings.HasSuffix(typ, "/price-unavailable") {
		t.Fatalf("single: %d %v, want 503 price-unavailable", code, body)
	}
	if code, body := issuanceGet(t, srv.URL, "crypto:PYUSD", "fiat:USD", false); code != 200 || body["data"].(map[string]any)["price_type"] != "peg" {
		t.Fatalf("peg: %d %v, want the declared peg kept", code, body)
	}
	// PYUSD's kept peg rides along: a batch with every row unread is itself a 503.
	_, raw := fetch(t, srv.URL+"/v1/price/batch?asset_ids=crypto:USDT0,crypto:PYUSD&quote=fiat:USD")
	var batch struct {
		Data     []any    `json:"data"`
		Withheld []string `json:"withheld"`
		Unread   []string `json:"unread"`
	}
	if err := json.Unmarshal(raw, &batch); err != nil {
		t.Fatal(err)
	}
	if len(batch.Data) != 1 || len(batch.Withheld) != 0 || !slices.Equal(batch.Unread, []string{"crypto:USDT0"}) {
		t.Fatalf("batch: %s, want crypto:USDT0 on `unread` only", raw)
	}
}

// issGateOptions is production's shape for an issuance quoted off-chain: prices_1m misses every fiat:/crypto: quote, the
// aggregator's Redis VWAP holds each issuance's USD price, and the real substance gate measures the issuance's on-chain books
// (native, USDC) — thick when deep, empty otherwise.
func issGateOptions(t *testing.T, deep bool) v1.Options {
	t.Helper()
	at := time.Now().UTC().Add(-2 * time.Minute).Truncate(time.Minute)
	cache := eqCache{}
	store := issPairStore{}
	for code, usd := range map[string]string{"USDT0": "0.9310", "PYUSD": "0.9300", "EURC": "1.0700"} {
		id := issID(code, issVetted)
		cache[id+"/fiat:USD"] = v1.CachedVWAP{Value: usd, ObservedAt: at}
		if deep {
			store[id+"/native"] = thickMarket
			store[id+"/"+usdcPeg.String()] = thickMarket
		}
	}
	return v1.Options{
		Prices:             &stubPriceReader{snapshots: map[string]v1.PriceSnapshot{}},
		Triangulated:       cache,
		Substance:          pricingguard.NewSubstanceGate(store, pricingguard.SubstanceGateOptions{}),
		USDPeggedClassics:  []canonical.Asset{usdcPeg},
		VerifiedCurrencies: issuanceCatalogue(t, issVetted),
		FXFixings:          fixingsOf(hourlyFixing("EUR", "0.92", time.Now().UTC().Add(-timescale.FXFixingLag).Truncate(time.Hour))),
		PegDeclaredAt:      at,
	}
}

// TestStellarIssuance_GateCoversTheCachePath: on the fiat path the issuance's own route answers from the Redis VWAP, which the
// reader's substance check never reaches; the stand-in gates the issuance's USD price itself. Thin: a ticker that was unpriced
// is withheld (substance) and a declared peg is kept unchanged; deep: the stand-in serves, labelled. Both hold through the EUR
// cross, in /v1/price and in /v1/price/batch.
func TestStellarIssuance_GateCoversTheCachePath(t *testing.T) {
	type want struct {
		status                  int
		priceType, tier, reason string
	}
	cases := []struct {
		asset, quote string
		thin, deep   want
	}{
		{"crypto:USDT0", "fiat:USD", want{404, "", "", "substance"}, want{200, "vwap", v1.PriceTierStellarIssuance, ""}},
		{"crypto:PYUSD", "fiat:USD", want{200, "peg", "", ""}, want{200, "vwap", v1.PriceTierStellarIssuance, ""}},
		{"crypto:USDT0", "fiat:EUR", want{404, "", "", "substance"}, want{200, "", v1.PriceTierStellarIssuance, ""}},
		{"crypto:EURC", "fiat:EUR", want{200, "peg", "", ""}, want{200, "", v1.PriceTierStellarIssuance, ""}},
	}
	for _, deep := range []bool{false, true} {
		srv := startHTTPTest(t, v1.New(issGateOptions(t, deep)).Handler())
		for _, tc := range cases {
			w := tc.thin
			if deep {
				w = tc.deep
			}
			code, body := issuanceGet(t, srv.URL, tc.asset, tc.quote, false)
			data, _ := body["data"].(map[string]any)
			tier, _ := data["price_tier"].(string)
			reason, _ := body["reason"].(string)
			typ, _ := body["type"].(string)
			if code != w.status || tier != w.tier || reason != w.reason ||
				(w.priceType != "" && data["price_type"] != w.priceType) || (w.status == 404 && !strings.HasSuffix(typ, "/price-withheld")) {
				t.Errorf("deep=%v %s/%s: %d %v, want %+v", deep, tc.asset, tc.quote, code, body, w)
			}
			bcode, raw := fetch(t, srv.URL+"/v1/price/batch?asset_ids="+tc.asset+"&quote="+tc.quote)
			var batch struct {
				Data     []map[string]any `json:"data"`
				Withheld []string         `json:"withheld"`
			}
			if err := json.Unmarshal(raw, &batch); err != nil {
				t.Fatal(err)
			}
			var row map[string]any
			if len(batch.Data) == 1 {
				row = batch.Data[0]
			}
			btier, _ := row["price_tier"].(string)
			switch {
			case bcode != 200 || btier != w.tier:
				t.Errorf("deep=%v %s/%s batch: %d %s, want tier=%q", deep, tc.asset, tc.quote, bcode, raw, w.tier)
			case w.status == 404 && (row != nil || !slices.Equal(batch.Withheld, []string{tc.asset})):
				t.Errorf("deep=%v %s/%s batch: %s, want the id on `withheld` and no row", deep, tc.asset, tc.quote, raw)
			case w.priceType == "peg" && (row["price"] != data["price"] || row["price_type"] != "peg" || row["asset_id"] != tc.asset):
				t.Errorf("deep=%v %s/%s batch: %s, want the declared peg row unchanged (%v)", deep, tc.asset, tc.quote, raw, data)
			}
		}
	}
}
