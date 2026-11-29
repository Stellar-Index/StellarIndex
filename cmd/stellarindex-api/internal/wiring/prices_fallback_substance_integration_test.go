//go:build integration

package wiring

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	v1 "github.com/Stellar-Index/StellarIndex/internal/api/v1"
	"github.com/Stellar-Index/StellarIndex/internal/cachekeys"
	"github.com/Stellar-Index/StellarIndex/internal/canonical"
	"github.com/Stellar-Index/StellarIndex/internal/pricingguard"
)

// TestPriceFallback_ProductionRead runs the production fiat path for an on-chain base: BURST trades twice (native, USDC) and DEEP
// 25 times on native over 6 h, never against a literal fiat:USD; both USD prices sit in the aggregator's Redis VWAP and the
// default substance gate measures the real prices_1m. BURST is withheld on substance (served labelled under include_thin), DEEP
// and the off-chain crypto:BTC are served from the VWAP.
func TestPriceFallback_ProductionRead(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	store, rdb := itStore(t, ctx), itRedis(t, ctx)
	usd := canonical.Asset{Type: canonical.AssetFiat, Code: "USD"}
	usdc := canonical.Asset{Type: canonical.AssetClassic, Code: "USDC", Issuer: itIssUSDC}
	burst := canonical.Asset{Type: canonical.AssetClassic, Code: "BURST", Issuer: itIssVetted}
	deep := canonical.Asset{Type: canonical.AssetClassic, Code: "DEEP", Issuer: itIssVetted}
	btc, err := canonical.NewCryptoAsset("BTC")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Minute)
	itIssTrade(t, ctx, store, 1, now.Add(-2*time.Minute), burst, canonical.NativeAsset())
	itIssTrade(t, ctx, store, 2, now.Add(-3*time.Minute), burst, usdc)
	for i := range 25 {
		itIssTrade(t, ctx, store, 10+i, now.Add(-time.Duration(i*15+2)*time.Minute), deep, canonical.NativeAsset())
	}
	for base, price := range map[canonical.Asset]string{burst: "0.5", deep: "2.5", btc: "90000"} {
		keys := vwapMGetKeys(base, usd, 5*time.Minute)
		if err := rdb.Set(ctx, keys[0], price, time.Hour).Err(); err != nil {
			t.Fatal(err)
		}
		if err := rdb.Set(ctx, keys[2], cachekeys.FormatVWAPObservedAt(now.Add(-time.Minute)), time.Hour).Err(); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.DB().ExecContext(ctx, `CALL refresh_continuous_aggregate('prices_1m', NULL, NULL)`); err != nil {
		t.Fatal(err)
	}
	gate := pricingguard.NewSubstanceGate(store, pricingguard.SubstanceGateOptions{})
	srv := httptest.NewServer(v1.New(v1.Options{
		Prices: StorePriceReader{S: store, Substance: gate}, Substance: gate, Triangulated: RedisTriangulatedLooker{RDB: rdb},
		USDPeggedClassics: []canonical.Asset{usdc},
	}).Handler())
	defer srv.Close()

	if code, body := itGet(t, srv.URL, "/v1/price?asset="+burst.String()+"&quote=fiat:USD"); code != 404 ||
		!bytes.Contains(body, []byte(`/price-withheld"`)) || !bytes.Contains(body, []byte(`"reason":"substance"`)) {
		t.Fatalf("BURST = %d %s, want price-withheld substance", code, body)
	}
	if code, body := itGet(t, srv.URL, "/v1/price?asset="+burst.String()+"&quote=fiat:USD&include_thin=true"); code != 200 ||
		!bytes.Contains(body, []byte(`"thin_market":true`)) || !bytes.Contains(body, []byte(`"price":"0.5"`)) {
		t.Fatalf("BURST include_thin = %d %s, want the VWAP labelled thin", code, body)
	}
	for id, price := range map[string]string{deep.String(): "2.5", btc.String(): "90000"} {
		if code, body := itGet(t, srv.URL, "/v1/price?asset="+id+"&quote=fiat:USD"); code != 200 ||
			!bytes.Contains(body, []byte(`"price":"`+price+`"`)) {
			t.Fatalf("%s = %d %s, want %s served", id, code, body, price)
		}
	}
	code, raw := itGet(t, srv.URL, "/v1/price/batch?quote=fiat:USD&asset_ids="+burst.String()+","+deep.String()+","+btc.String())
	var batch struct {
		Data []struct {
			AssetID string `json:"asset_id"`
		} `json:"data"`
		Withheld []string `json:"withheld"`
	}
	if err := json.Unmarshal(raw, &batch); err != nil {
		t.Fatal(err)
	}
	if code != 200 || len(batch.Data) != 2 || !slices.Equal(batch.Withheld, []string{burst.String()}) {
		t.Fatalf("batch = %d %s, want DEEP and BTC served, BURST on `withheld`", code, raw)
	}
}
