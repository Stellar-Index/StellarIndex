package v1_test

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"

	v1 "github.com/Stellar-Index/StellarIndex/internal/api/v1"
	"github.com/Stellar-Index/StellarIndex/internal/canonical"
	"github.com/Stellar-Index/StellarIndex/internal/currency"
	"github.com/Stellar-Index/StellarIndex/internal/obs"
	"github.com/Stellar-Index/StellarIndex/internal/pricingguard"
	"github.com/Stellar-Index/StellarIndex/internal/storage/timescale"
)

var (
	fbBurst = gateAQUAAssetID
	fbDeep  = "DEEP-" + gateAQUAIssuer
	fbPegW  = "PEGW-" + gateAQUAIssuer
)

// fbOptions is production's shape for an on-chain base quoted off-chain: prices_1m misses every fiat:/crypto: quote and the
// aggregator's Redis VWAP holds the asset's USD price, written under a volume-only floor; the real substance gate measures the
// asset's on-chain books. AQUA trades only as a burst (thin), and the cache also holds a triangulated AQUA/native; DEEP trades a
// deep native book; PEGW has no cached value and is priced by the peg walk over its deep USDC book.
func fbOptions(t *testing.T, store pricingguard.SubstanceStore) v1.Options {
	t.Helper()
	cat, err := currency.LoadEmbedded()
	if err != nil {
		t.Fatal(err)
	}
	cache := eqCache{fbBurst + "/native": v1.CachedVWAP{Value: "2.0", ObservedAt: eqObservedAt, Triangulated: true}}
	for id, usd := range map[string]string{fbBurst: "0.5", fbDeep: "2.5", "native": "0.25", "crypto:BTC": "90000"} {
		cache[id+"/fiat:USD"] = v1.CachedVWAP{Value: usd, ObservedAt: eqObservedAt}
	}
	pegKey := fbPegW + "/" + usdcPeg.String()
	return v1.Options{
		Prices: &stubPriceReader{
			snapshots: map[string]v1.PriceSnapshot{pegKey: {
				AssetID: fbPegW, Quote: usdcPeg.String(), Price: "3.0", PriceType: "vwap", ObservedAt: v1.WireTime(eqObservedAt),
			}},
			sources: map[string][]string{pegKey: {"sdex"}},
		},
		Triangulated:       cache,
		Substance:          pricingguard.NewSubstanceGate(store, pricingguard.SubstanceGateOptions{}),
		USDPeggedClassics:  []canonical.Asset{usdcPeg},
		FXFixings:          fixingsOf(hourlyFixing("EUR", "0.92", eqBarEnd)),
		AssetsReader:       &gatedCatalogueAssets{},
		VerifiedCurrencies: cat,
	}
}

func fbStore() issPairStore {
	return issPairStore{fbBurst + "/native": thinMarket, fbDeep + "/native": thickMarket, fbPegW + "/" + usdcPeg.String(): thickMarket}
}

// countingStore counts substance reads; every verdict-cache entry is born from one.
type countingStore struct {
	pricingguard.SubstanceStore
	reads *atomic.Int64
}

func (s countingStore) PairMarketSubstance(ctx context.Context, b, q []canonical.Asset, w time.Duration) (timescale.MarketSubstance, error) {
	s.reads.Add(1)
	return s.SubstanceStore.PairMarketSubstance(ctx, b, q, w)
}

// turnoverGate answers the asset verdict from the real gate but each chokepoint re-measure from a failing store, as when the
// verdict cache turns over between the two reads and Postgres then errors.
type turnoverGate struct {
	*pricingguard.SubstanceGate
	remeasure *pricingguard.SubstanceGate
}

func (g turnoverGate) Measure(ctx context.Context, base, quote canonical.Asset) pricingguard.SubstanceVerdict {
	return g.remeasure.Measure(ctx, base, quote)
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

// TestPriceFallback_SubstantialAssetUnchanged: a deep asset's fallback answer is exactly the one served with no substance gate,
// on each layer an on-chain base reaches in a fiat quote: the cached VWAP (DEEP/USD), the USD-anchored cross over it (DEEP/EUR),
// the peg walk (PEGW/USD) and the cross over the peg walk (PEGW/EUR).
func TestPriceFallback_SubstantialAssetUnchanged(t *testing.T) {
	gated := startHTTPTest(t, v1.New(fbOptions(t, fbStore())).Handler())
	o := fbOptions(t, fbStore())
	o.Substance = nil
	ungated := startHTTPTest(t, v1.New(o).Handler())
	for _, id := range []string{fbDeep, fbPegW} {
		for _, quote := range []string{"fiat:USD", "fiat:EUR"} {
			code, got := issuanceGet(t, gated.URL, id, quote, false)
			_, want := issuanceGet(t, ungated.URL, id, quote, false)
			if code != 200 || !reflect.DeepEqual(got, want) {
				t.Errorf("%s/%s: %d %v, want %v", id, quote, code, got, want)
			}
		}
	}
}

// TestPriceFallback_MissReadsNoSubstance: a pair no layer can answer is the same price-not-found as with no gate and costs no
// substance read, whatever the quote, so a spray of unknown ids adds no verdict-cache entry; a cached on-chain-quoted answer
// (a triangulated AQUA/native) is the one on-chain quote the chain can serve, and it is judged.
func TestPriceFallback_MissReadsNoSubstance(t *testing.T) {
	var reads atomic.Int64
	srv := startHTTPTest(t, v1.New(fbOptions(t, countingStore{fbStore(), &reads})).Handler())
	o := fbOptions(t, nil)
	o.Substance = nil
	ungated := startHTTPTest(t, v1.New(o).Handler())
	ids := make([]string, 0, 40)
	for i := range 40 {
		ids = append(ids, fmt.Sprintf("U%03d-%s", i, gateAQUAIssuer))
	}
	for _, quote := range []string{"native", usdcPeg.String(), eqXLMSAC, "fiat:USD", "crypto:BTC"} {
		for _, id := range ids[:3] {
			code, got := issuanceGet(t, srv.URL, id, quote, false)
			_, want := issuanceGet(t, ungated.URL, id, quote, false)
			if typ, _ := got["type"].(string); code != 404 || !strings.HasSuffix(typ, "/price-not-found") || !reflect.DeepEqual(got, want) {
				t.Errorf("%s/%s: %d %v, want %v", id, quote, code, got, want)
			}
		}
		if code, _, _ := fbBatch(t, srv.URL, strings.Join(ids, ","), quote, true); code != 200 && code != 404 {
			t.Errorf("batch %s: %d", quote, code)
		}
	}
	if n := reads.Load(); n != 0 {
		t.Fatalf("%d substance reads for pairs no layer answers, want 0", n)
	}
	code, body := issuanceGet(t, srv.URL, fbBurst, "native", false)
	if code != 404 || body["reason"] != string(v1.PriceWithheldSubstance) || reads.Load() == 0 {
		t.Errorf("cached AQUA/native: %d %v after %d reads, want withheld on substance", code, body, reads.Load())
	}
}

// TestPriceFallback_RefusalCountedOnce: a withheld burst asset is one refusal on the withheld counter, whatever the number of
// backing books the verdict probed (native, fiat:USD, the peg).
func TestPriceFallback_RefusalCountedOnce(t *testing.T) {
	srv := startHTTPTest(t, v1.New(fbOptions(t, fbStore())).Handler())
	withheld := func() float64 {
		ch := make(chan prometheus.Metric, 64)
		go func() { obs.PriceServeSubstanceWithheldTotal.Collect(ch); close(ch) }()
		var sum float64
		for m := range ch {
			var pb dto.Metric
			if err := m.Write(&pb); err != nil {
				t.Fatal(err)
			}
			for _, l := range pb.GetLabel() {
				if l.GetName() == "surface" && l.GetValue() == "price_read" {
					sum += pb.GetCounter().GetValue()
				}
			}
		}
		return sum
	}
	before := withheld()
	if code, _ := issuanceGet(t, srv.URL, fbBurst, "fiat:USD", false); code != 404 {
		t.Fatalf("burst: %d, want 404", code)
	}
	if got := withheld() - before; got != 1 {
		t.Errorf("one refusal counted %v times, want 1", got)
	}
}

// TestPriceFallback_FailedRemeasureIsAReadFailure: the verdict measures the burst asset thin, then the chokepoint's re-measure of
// its book fails (the cache turned over and the store errored); the fail-open re-check must not let the cached VWAP through.
func TestPriceFallback_FailedRemeasureIsAReadFailure(t *testing.T) {
	o := fbOptions(t, fbStore())
	o.Substance = turnoverGate{
		SubstanceGate: pricingguard.NewSubstanceGate(fbStore(), pricingguard.SubstanceGateOptions{}),
		remeasure:     pricingguard.NewSubstanceGate(issDownStore{}, pricingguard.SubstanceGateOptions{}),
	}
	srv := startHTTPTest(t, v1.New(o).Handler())
	for _, thin := range []bool{false, true} {
		code, body := issuanceGet(t, srv.URL, fbBurst, "fiat:USD", thin)
		if typ, _ := body["type"].(string); code != 503 || !strings.HasSuffix(typ, "/price-unavailable") {
			t.Errorf("thin=%v: %d %v, want 503 price-unavailable", thin, code, body)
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
