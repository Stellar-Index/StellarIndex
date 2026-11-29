package v1_test

import (
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"

	v1 "github.com/Stellar-Index/StellarIndex/internal/api/v1"
	"github.com/Stellar-Index/StellarIndex/internal/canonical"
	"github.com/Stellar-Index/StellarIndex/internal/currency"
	"github.com/Stellar-Index/StellarIndex/internal/pricingguard"
)

var (
	fbBurst = gateAQUAAssetID
	fbDeep  = "DEEP-" + gateAQUAIssuer
)

// fbOptions is production's shape for an on-chain base quoted off-chain: prices_1m misses every fiat:/crypto: quote and the
// aggregator's Redis VWAP holds the asset's USD price, written under a volume-only floor; the real substance gate measures the
// asset's on-chain books. AQUA trades only as a burst (thin); DEEP trades a deep native book.
func fbOptions(t *testing.T, store pricingguard.SubstanceStore) v1.Options {
	t.Helper()
	cat, err := currency.LoadEmbedded()
	if err != nil {
		t.Fatal(err)
	}
	cache := eqCache{}
	for id, usd := range map[string]string{fbBurst: "0.5", fbDeep: "2.5", "native": "0.25", "crypto:BTC": "90000"} {
		cache[id+"/fiat:USD"] = v1.CachedVWAP{Value: usd, ObservedAt: eqObservedAt}
	}
	return v1.Options{
		Prices:             &stubPriceReader{snapshots: map[string]v1.PriceSnapshot{}},
		Triangulated:       cache,
		Substance:          pricingguard.NewSubstanceGate(store, pricingguard.SubstanceGateOptions{}),
		USDPeggedClassics:  []canonical.Asset{usdcPeg},
		FXFixings:          fixingsOf(hourlyFixing("EUR", "0.92", eqBarEnd)),
		AssetsReader:       &gatedCatalogueAssets{},
		VerifiedCurrencies: cat,
	}
}

func fbStore() issPairStore {
	return issPairStore{fbBurst + "/native": thinMarket, fbDeep + "/native": thickMarket}
}

// fbBatch fetches /v1/price/batch and decodes the envelope's lists.
func fbBatch(t *testing.T, base, ids, quote string, thin bool) (int, []map[string]any, map[string][]string) {
	t.Helper()
	q := base + "/v1/price/batch?asset_ids=" + ids + "&quote=" + quote
	if thin {
		q += "&include_thin=true"
	}
	code, raw := fetch(t, q)
	var env struct {
		Data []map[string]any `json:"data"`
		Meta struct {
			Thin []string `json:"thin"`
		} `json:"meta"`
		Withheld []string `json:"withheld"`
		Unread   []string `json:"unread"`
		Thin     []string `json:"thin"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatalf("batch %s: %v: %s", ids, err, raw)
	}
	return code, env.Data, map[string][]string{"withheld": env.Withheld, "unread": env.Unread, "thin": append(env.Thin, env.Meta.Thin...)}
}

// TestPriceFallback_BurstAssetWithheldOffChainQuoted: an on-chain asset whose only market is a burst misses prices_1m in fiat:USD and
// fiat:EUR, and the Redis VWAP holds its price; /v1/price and the batch withhold it on the substance reason, as the listing does.
func TestPriceFallback_BurstAssetWithheldOffChainQuoted(t *testing.T) {
	srv := startHTTPTest(t, v1.New(fbOptions(t, fbStore())).Handler())
	for _, quote := range []string{"fiat:USD", "fiat:EUR"} {
		code, body := issuanceGet(t, srv.URL, fbBurst, quote, false)
		typ, _ := body["type"].(string)
		if code != 404 || !strings.HasSuffix(typ, "/price-withheld") || body["reason"] != string(v1.PriceWithheldSubstance) {
			t.Errorf("%s: %d %v, want 404 price-withheld reason=substance", quote, code, body)
		}
		bcode, rows, lists := fbBatch(t, srv.URL, fbBurst+",native", quote, false)
		if bcode != 200 || len(rows) != 1 || rows[0]["asset_id"] != "native" || !slices.Equal(lists["withheld"], []string{fbBurst}) {
			t.Errorf("%s batch: %d %v %v, want the burst id on `withheld` only", quote, bcode, rows, lists)
		}
	}
}

// TestPriceFallback_SubstantialAssetUnchanged: a deep asset's fallback answer is exactly the one served with no substance gate.
func TestPriceFallback_SubstantialAssetUnchanged(t *testing.T) {
	gated := startHTTPTest(t, v1.New(fbOptions(t, fbStore())).Handler())
	o := fbOptions(t, fbStore())
	o.Substance = nil
	ungated := startHTTPTest(t, v1.New(o).Handler())
	for _, quote := range []string{"fiat:USD", "fiat:EUR"} {
		code, got := issuanceGet(t, gated.URL, fbDeep, quote, false)
		_, want := issuanceGet(t, ungated.URL, fbDeep, quote, false)
		if code != 200 || !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %d %v, want %v", quote, code, got, want)
		}
	}
}

// TestPriceFallback_IncludeThinLabelsTheBurst: include_thin serves the burst asset's fallback price with the thin label, the
// capped confidence and the evidence, as the classic-quoted route does, in /v1/price and in the batch.
func TestPriceFallback_IncludeThinLabelsTheBurst(t *testing.T) {
	srv := startHTTPTest(t, v1.New(fbOptions(t, fbStore())).Handler())
	code, body := issuanceGet(t, srv.URL, fbBurst, "fiat:USD", true)
	data, _ := body["data"].(map[string]any)
	flags, _ := body["flags"].(map[string]any)
	sub, _ := data["substance"].(map[string]any)
	if code != 200 || data["price"] != "0.5" || flags["thin_market"] != true || sub == nil || sub["base"] != fbBurst {
		t.Fatalf("single: %d %v, want the price labelled thin with the burst's evidence", code, body)
	}
	if c, ok := data["confidence"].(float64); ok && c > v1.ThinMarketConfidenceCeiling {
		t.Errorf("single: confidence %v above the thin ceiling", c)
	}
	bcode, rows, lists := fbBatch(t, srv.URL, fbBurst+",native", "fiat:USD", true)
	if bcode != 200 || len(rows) != 2 || !slices.Contains(lists["thin"], fbBurst) || len(lists["withheld"]) != 0 {
		t.Errorf("batch: %d %v %v, want the burst row served and named thin", bcode, rows, lists)
	}
}

// TestPriceFallback_UnmeasuredIsAReadFailure: with the substance store down, the on-chain asset is a 503 and a batch `unread`,
// never withheld and never served; native and an off-chain base, which the verdict does not cover, still answer.
func TestPriceFallback_UnmeasuredIsAReadFailure(t *testing.T) {
	srv := startHTTPTest(t, v1.New(fbOptions(t, issDownStore{})).Handler())
	for _, thin := range []bool{false, true} {
		code, body := issuanceGet(t, srv.URL, fbBurst, "fiat:USD", thin)
		if typ, _ := body["type"].(string); code != 503 || !strings.HasSuffix(typ, "/price-unavailable") {
			t.Errorf("thin=%v: %d %v, want 503 price-unavailable", thin, code, body)
		}
	}
	bcode, rows, lists := fbBatch(t, srv.URL, fbBurst+",native,crypto:BTC", "fiat:USD", false)
	if bcode != 200 || len(rows) != 2 || !slices.Equal(lists["unread"], []string{fbBurst}) || len(lists["withheld"]) != 0 {
		t.Errorf("batch: %d %v %v, want the burst id on `unread` only", bcode, rows, lists)
	}
}

// TestPriceFallback_OffChainAndNativeBasesUnaffected: crypto:BTC and XLM (native, its SAC) are out of the verdict's scope, so with
// every book empty or the store down their fallback answer is the ungated one.
func TestPriceFallback_OffChainAndNativeBasesUnaffected(t *testing.T) {
	o := fbOptions(t, nil)
	o.Substance = nil
	ungated := startHTTPTest(t, v1.New(o).Handler())
	for name, store := range map[string]pricingguard.SubstanceStore{"empty": issPairStore{}, "down": issDownStore{}} {
		srv := startHTTPTest(t, v1.New(fbOptions(t, store)).Handler())
		for _, id := range []string{"crypto:BTC", "native", eqXLMSAC} {
			for _, quote := range []string{"fiat:USD", "fiat:EUR"} {
				code, got := issuanceGet(t, srv.URL, id, quote, false)
				_, want := issuanceGet(t, ungated.URL, id, quote, false)
				if code != 200 || !reflect.DeepEqual(got, want) {
					t.Errorf("%s %s/%s: %d %v, want %v", name, id, quote, code, got, want)
				}
			}
		}
	}
}

// TestPriceFallback_ListingAndPriceAgree: the asset listing and /v1/price give one verdict on the same on-chain asset, thin or deep.
func TestPriceFallback_ListingAndPriceAgree(t *testing.T) {
	for name, store := range map[string]issPairStore{
		"thin": {fbBurst + "/native": thinMarket},
		"deep": {fbBurst + "/native": thickMarket},
	} {
		ts := httpTestServer(t, v1.New(fbOptions(t, store)))
		listed := gatedCatalogueRow(t, ts, "/v1/assets/aqua").PriceUSD != nil
		code, body := issuanceGet(t, ts.URL, fbBurst, "fiat:USD", false)
		if served := code == 200; served != listed || served != (name == "deep") {
			t.Errorf("%s: listing price_usd present=%v, /v1/price %d %v", name, listed, code, body)
		}
	}
}
