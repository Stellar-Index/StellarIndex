//go:build integration

package wiring

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	v1 "github.com/Stellar-Index/StellarIndex/internal/api/v1"
	"github.com/Stellar-Index/StellarIndex/internal/canonical"
	"github.com/Stellar-Index/StellarIndex/internal/currency"
	"github.com/Stellar-Index/StellarIndex/internal/pricingguard"
)

const (
	itIssVetted = "GA5ZSEJYB37JRC5AVCIA5MOP4RHTM335X2KGX3IHOJAPP5RE34K4KZVN"
	itIssOther  = "GA7QYNF7SOWQ3GLR2BGMZEHXAVIRZA4KVWLTJJFC7MGXUA74P7UJVSGZ"
)

// TestStellarIssuance_ProductionRead: over the real prices_1m read and substance gate, crypto:USDT0 is its vetted issuance's own
// /v1/price answer plus the tier label — priced from that issuer's trades, never the impostor's — and withheld exactly when the
// issuance is; an oracle-priced asset with no market answers price-not-found naming no_observable_market.
func TestStellarIssuance_ProductionRead(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	store := itStore(t, ctx)
	usd := canonical.Asset{Type: canonical.AssetFiat, Code: "USD"}
	vetted := canonical.Asset{Type: canonical.AssetClassic, Code: "USDT0", Issuer: itIssVetted}
	other := canonical.Asset{Type: canonical.AssetClassic, Code: "USDT0", Issuer: itIssOther}
	at := time.Now().UTC().Add(-3 * time.Minute).Truncate(time.Minute)
	itTrade(t, ctx, store, 9001, at, canonical.Pair{Base: vetted, Quote: usd}, 10_000_000, 9_987_000)
	itTrade(t, ctx, store, 9002, at, canonical.Pair{Base: other, Quote: usd}, 10_000_000, 5_000_000)
	if _, err := store.DB().ExecContext(ctx, `CALL refresh_continuous_aggregate('prices_1m', NULL, NULL)`); err != nil {
		t.Fatal(err)
	}
	usde, err := canonical.NewCryptoAsset("USDe")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.InsertOracleUpdate(ctx, canonical.OracleUpdate{
		Source: "redstone", Ledger: 52_430_010, TxHash: fmt.Sprintf("%064x", 1), Timestamp: at, Asset: usde, Quote: usd,
		Price: canonical.NewAmount(big.NewInt(100_000_000)), Decimals: 8,
	}); err != nil {
		t.Fatal(err)
	}
	cat, err := currency.LoadFromBytes([]byte("verified_currencies:\n  - ticker: USDT0\n    slug: usdt0\n    name: USDT0\n" +
		"    class: stablecoin\n    networks:\n      - network: stellar\n        code: USDT0\n        issuer: " + itIssVetted +
		"\n        asset_id: " + vetted.String() + "\n"))
	if err != nil {
		t.Fatal(err)
	}
	gated := StorePriceReader{S: store, Substance: pricingguard.NewSubstanceGate(store, pricingguard.SubstanceGateOptions{})}
	for name, tc := range map[string]struct {
		reader StorePriceReader
		status int
	}{"ungated": {StorePriceReader{S: store}, 200}, "substance gate": {gated, 404}} {
		srv := httptest.NewServer(v1.New(v1.Options{Prices: tc.reader, VerifiedCurrencies: cat, Oracle: store}).Handler())
		tCode, ticker := itGet(t, srv.URL, "/v1/price?asset=crypto:USDT0&quote=fiat:USD")
		iCode, issuance := itGet(t, srv.URL, "/v1/price?asset="+vetted.String()+"&quote=fiat:USD")
		if tCode != tc.status || iCode != tc.status {
			t.Fatalf("%s: status ticker=%d issuance=%d, want %d: %s", name, tCode, iCode, tc.status, ticker)
		}
		if tCode == 200 {
			var body struct {
				Data map[string]any `json:"data"`
			}
			if err := json.Unmarshal(ticker, &body); err != nil {
				t.Fatal(err)
			}
			if body.Data["price_tier"] != v1.PriceTierStellarIssuance || body.Data["issuance_asset_id"] != vetted.String() ||
				!strings.HasPrefix(body.Data["price"].(string), "0.9987") {
				t.Fatalf("%s: ticker row = %v, want the vetted issuer's 0.9987 labelled stellar_issuance", name, body.Data)
			}
			ticker = bytes.Replace(ticker, []byte(`"asset_id":"crypto:USDT0"`), []byte(`"asset_id":"`+vetted.String()+`"`), 1)
			ticker = bytes.Replace(ticker, []byte(`"price_tier":"stellar_issuance","issuance_asset_id":"`+vetted.String()+`",`), nil, 1)
		}
		if !bytes.Equal(ticker, issuance) {
			t.Fatalf("%s: ticker answer != issuance answer:\n ticker   %s\n issuance %s", name, ticker, issuance)
		}
		code, miss := itGet(t, srv.URL, "/v1/price?asset=crypto:USDe&quote=fiat:USD")
		if code != 404 || !bytes.Contains(miss, []byte(`/price-not-found"`)) || !bytes.Contains(miss, []byte(`"reason":"no_observable_market"`)) {
			t.Fatalf("%s: crypto:USDe = %d %s, want price-not-found naming no_observable_market", name, code, miss)
		}
		srv.Close()
	}
}
