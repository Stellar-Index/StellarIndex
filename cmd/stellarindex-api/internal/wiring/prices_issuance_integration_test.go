//go:build integration

package wiring

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http/httptest"
	"testing"
	"time"

	v1 "github.com/Stellar-Index/StellarIndex/internal/api/v1"
	"github.com/Stellar-Index/StellarIndex/internal/cachekeys"
	"github.com/Stellar-Index/StellarIndex/internal/canonical"
	"github.com/Stellar-Index/StellarIndex/internal/currency"
	"github.com/Stellar-Index/StellarIndex/internal/pricingguard"
	"github.com/Stellar-Index/StellarIndex/internal/storage/timescale"
)

const (
	itIssVetted = "GA5ZSEJYB37JRC5AVCIA5MOP4RHTM335X2KGX3IHOJAPP5RE34K4KZVN"
	itIssUSDC   = "GA7QYNF7SOWQ3GLR2BGMZEHXAVIRZA4KVWLTJJFC7MGXUA74P7UJVSGZ"
)

func itIssTrade(t *testing.T, ctx context.Context, store *timescale.Store, nonce int, ts time.Time, base, quote canonical.Asset) {
	t.Helper()
	if _, err := store.DB().ExecContext(ctx, `
		INSERT INTO trades (source, ledger, tx_hash, op_index, ts, base_asset, quote_asset, base_amount, quote_amount, usd_volume)
		VALUES ('sdex', $1, $2, 0, $3, $4, $5, 10000000, 80000000, 100)`,
		61_000_000+nonce, fmt.Sprintf("%064x", 800_000+nonce), ts, base.String(), quote.String(),
	); err != nil {
		t.Fatalf("seed trade %d: %v", nonce, err)
	}
}

func itIssCatalogue(t *testing.T, codes ...string) *currency.Catalogue {
	t.Helper()
	y := "verified_currencies:\n"
	for _, c := range codes {
		y += "  - ticker: " + c + "\n    slug: " + c + "\n    name: " + c + "\n    class: stablecoin\n    networks:\n" +
			"      - network: stellar\n        code: " + c + "\n        issuer: " + itIssVetted + "\n        asset_id: " + c + "-" + itIssVetted + "\n"
	}
	cat, err := currency.LoadFromBytes([]byte(y))
	if err != nil {
		t.Fatal(err)
	}
	return cat
}

// TestStellarIssuance_ProductionRead runs the production fiat path: the issuances trade only against native and USDC (never a
// literal fiat:USD), each USD price sits in the aggregator's Redis VWAP, and the default substance gate measures the real
// prices_1m. USDT0's native book clears the floor (25 trades over 6 h), PYUSD's and EURC's native/USDC books do not (2 trades). crypto:USDT0 is then its
// issuance's own answer plus the label; crypto:PYUSD keeps its declared peg; crypto:EURC is withheld; an oracle-priced asset with no
// market answers price-not-found naming no_observable_market.
func TestStellarIssuance_ProductionRead(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	store, rdb := itStore(t, ctx), itRedis(t, ctx)
	usd := canonical.Asset{Type: canonical.AssetFiat, Code: "USD"}
	usdc := canonical.Asset{Type: canonical.AssetClassic, Code: "USDC", Issuer: itIssUSDC}
	iss := func(code string) canonical.Asset {
		return canonical.Asset{Type: canonical.AssetClassic, Code: code, Issuer: itIssVetted}
	}
	now := time.Now().UTC().Truncate(time.Minute)
	nonce := 0
	for code, n := range map[string]int{"USDT0": 25, "PYUSD": 2, "EURC": 2} {
		for i := range n {
			nonce++
			quote := canonical.NativeAsset()
			if code != "USDT0" && i%2 == 1 {
				quote = usdc
			}
			itIssTrade(t, ctx, store, nonce, now.Add(-time.Duration(i*15+2)*time.Minute), iss(code), quote)
		}
		keys := vwapMGetKeys(iss(code), usd, 5*time.Minute)
		if err := rdb.Set(ctx, keys[0], "0.9310", time.Hour).Err(); err != nil {
			t.Fatal(err)
		}
		if err := rdb.Set(ctx, keys[2], cachekeys.FormatVWAPObservedAt(now.Add(-time.Minute)), time.Hour).Err(); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.DB().ExecContext(ctx, `CALL refresh_continuous_aggregate('prices_1m', NULL, NULL)`); err != nil {
		t.Fatal(err)
	}
	usde, err := canonical.NewCryptoAsset("USDe")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.InsertOracleUpdate(ctx, canonical.OracleUpdate{
		Source: "redstone", Ledger: 52_430_010, TxHash: fmt.Sprintf("%064x", 1), Timestamp: now.Add(-time.Hour), Asset: usde, Quote: usd,
		Price: canonical.NewAmount(big.NewInt(100_000_000)), Decimals: 8,
	}); err != nil {
		t.Fatal(err)
	}
	gate := pricingguard.NewSubstanceGate(store, pricingguard.SubstanceGateOptions{})
	srv := httptest.NewServer(v1.New(v1.Options{
		Prices: StorePriceReader{S: store, Substance: gate}, Substance: gate, Triangulated: RedisTriangulatedLooker{RDB: rdb},
		USDPeggedClassics: []canonical.Asset{usdc}, VerifiedCurrencies: itIssCatalogue(t, "USDT0", "PYUSD", "EURC"), Oracle: store,
	}).Handler())
	defer srv.Close()

	data := func(body []byte) map[string]any {
		var b struct {
			Data map[string]any `json:"data"`
		}
		if err := json.Unmarshal(body, &b); err != nil {
			t.Fatal(err)
		}
		return b.Data
	}
	code, ticker := itGet(t, srv.URL, "/v1/price?asset=crypto:USDT0&quote=fiat:USD")
	icode, issuance := itGet(t, srv.URL, "/v1/price?asset="+iss("USDT0").String()+"&quote=fiat:USD")
	if d := data(ticker); code != 200 || icode != 200 || d["price_tier"] != v1.PriceTierStellarIssuance || d["price"] != "0.9310" {
		t.Fatalf("deep USDT0: ticker %d %s; issuance %d", code, ticker, icode)
	}
	ticker = bytes.Replace(ticker, []byte(`"asset_id":"crypto:USDT0"`), []byte(`"asset_id":"`+iss("USDT0").String()+`"`), 1)
	ticker = bytes.Replace(ticker, []byte(`"price_tier":"stellar_issuance","issuance_asset_id":"`+iss("USDT0").String()+`",`), nil, 1)
	if !bytes.Equal(ticker, issuance) {
		t.Fatalf("ticker answer != issuance answer:\n ticker   %s\n issuance %s", ticker, issuance)
	}
	if code, body := itGet(t, srv.URL, "/v1/price?asset=crypto:PYUSD&quote=fiat:USD"); code != 200 || data(body)["price_type"] != "peg" ||
		data(body)["price_tier"] != nil {
		t.Fatalf("thin PYUSD = %d %s, want its declared peg unchanged", code, body)
	}
	if code, body := itGet(t, srv.URL, "/v1/price?asset=crypto:EURC&quote=fiat:USD"); code != 404 ||
		!bytes.Contains(body, []byte(`/price-withheld"`)) || !bytes.Contains(body, []byte(`"reason":"substance"`)) {
		t.Fatalf("thin EURC = %d %s, want price-withheld substance", code, body)
	}
	if code, body := itGet(t, srv.URL, "/v1/price?asset=crypto:USDe&quote=fiat:USD"); code != 404 ||
		!bytes.Contains(body, []byte(`/price-not-found"`)) || !bytes.Contains(body, []byte(`"reason":"no_observable_market"`)) {
		t.Fatalf("crypto:USDe = %d %s, want price-not-found naming no_observable_market", code, body)
	}
}
