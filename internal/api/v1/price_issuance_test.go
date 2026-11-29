package v1_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	v1 "github.com/Stellar-Index/StellarIndex/internal/api/v1"
	"github.com/Stellar-Index/StellarIndex/internal/canonical"
	"github.com/Stellar-Index/StellarIndex/internal/currency"
	"github.com/Stellar-Index/StellarIndex/internal/pricingguard"
)

const (
	issVetted = "GA5ZSEJYB37JRC5AVCIA5MOP4RHTM335X2KGX3IHOJAPP5RE34K4KZVN"
	issOther  = "GA7QYNF7SOWQ3GLR2BGMZEHXAVIRZA4KVWLTJJFC7MGXUA74P7UJVSGZ"
)

// issuanceCatalogue vets USDT0, EURC and PYUSD at issuer, and EUROB under two issuances (EUROB and EUROBX).
func issuanceCatalogue(t *testing.T, issuer string) *currency.Catalogue {
	t.Helper()
	var b strings.Builder
	b.WriteString("verified_currencies:\n")
	entry := func(ticker string, codes ...string) {
		b.WriteString("  - ticker: " + ticker + "\n    slug: " + strings.ToLower(ticker) + "\n    name: " + ticker +
			"\n    class: stablecoin\n    networks:\n")
		for _, c := range codes {
			b.WriteString("      - network: stellar\n        code: " + c + "\n        issuer: " + issuer +
				"\n        asset_id: " + c + "-" + issuer + "\n")
		}
	}
	entry("USDT0", "USDT0")
	entry("EURC", "EURC")
	entry("PYUSD", "PYUSD")
	entry("EUROB", "EUROB", "EUROBX")
	cat, err := currency.LoadFromBytes([]byte(b.String()))
	if err != nil {
		t.Fatal(err)
	}
	return cat
}

func issID(code, issuer string) string { return code + "-" + issuer }

// issuanceGet fetches /v1/price for asset and decodes the body.
func issuanceGet(t *testing.T, base, asset, quote string, thin bool) (int, map[string]any) {
	t.Helper()
	q := url.Values{"asset": {asset}, "quote": {quote}}
	if thin {
		q.Set("include_thin", "true")
	}
	code, body := fetch(t, base+"/v1/price?"+q.Encode())
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		t.Fatalf("%s: %v: %s", asset, err, body)
	}
	delete(m, "as_of")
	delete(m, "instance")
	delete(m, "request_id")
	return code, m
}

// TestStellarIssuance_TickerAnswerEqualsIssuanceAnswer: under every gate, crypto:USDT0's answer is its vetted issuance's own
// /v1/price answer plus the tier label, withheld exactly when that answer is, with the same flags, sources and reason.
func TestStellarIssuance_TickerAnswerEqualsIssuanceAnswer(t *testing.T) {
	vetted := issID("USDT0", issVetted)
	priced := func(scam *pricingguard.ScamGate, thin ...string) *chokepointReader {
		r := newChokepointReader(scam, thin...)
		r.prices[vetted+"/fiat:USD"] = "0.99870000000000"
		return r
	}
	cases := []struct {
		name   string
		reader v1.PriceReader
		thin   bool
		status int
	}{
		{name: "thick", reader: priced(nil), status: 200},
		{name: "thin withheld", reader: priced(nil, vetted), status: 404},
		{name: "thin admitted", reader: priced(nil, vetted), thin: true, status: 200},
		{name: "scam issuer", reader: priced(flaggedScamGate(t)), status: 404},
		{name: "stale", reader: &stubPriceReader{
			snapshots: map[string]v1.PriceSnapshot{vetted + "/fiat:USD": {
				AssetID: vetted, Quote: "fiat:USD", Price: "0.9", PriceType: "vwap", ObservedAt: v1.WireTime(time.Now().Add(-time.Hour)),
			}},
			stale: map[string]bool{vetted + "/fiat:USD": true}, sources: map[string][]string{vetted + "/fiat:USD": {"sdex"}},
		}, status: 200},
		{name: "source excluded", reader: &stubPriceReader{errByPair: map[string]error{
			vetted + "/fiat:USD": v1.PriceWithheldError(pricingguard.WithheldSourceExcluded),
		}}, status: 404},
		{name: "read failure", reader: &stubPriceReader{errByPair: map[string]error{
			vetted + "/fiat:USD": errors.New("boom"),
		}}, status: 500},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := startHTTPTest(t, v1.New(v1.Options{Prices: tc.reader, VerifiedCurrencies: issuanceCatalogue(t, issVetted)}).Handler())
			tCode, ticker := issuanceGet(t, srv.URL, "crypto:USDT0", "fiat:USD", tc.thin)
			iCode, issuance := issuanceGet(t, srv.URL, vetted, "fiat:USD", tc.thin)
			if tCode != tc.status || iCode != tc.status {
				t.Fatalf("status ticker=%d issuance=%d, want %d (%v)", tCode, iCode, tc.status, ticker)
			}
			if tCode == 200 {
				data, _ := ticker["data"].(map[string]any)
				if data["price_tier"] != v1.PriceTierStellarIssuance || data["issuance_asset_id"] != vetted || data["asset_id"] != "crypto:USDT0" {
					t.Fatalf("ticker row not labelled: %v", data)
				}
				delete(data, "price_tier")
				delete(data, "issuance_asset_id")
				data["asset_id"] = vetted
			}
			if !reflect.DeepEqual(ticker, issuance) {
				t.Fatalf("ticker answer != issuance answer:\n ticker   %v\n issuance %v", ticker, issuance)
			}
		})
	}
}

// TestStellarIssuance_IdentityIsIssuerBound: only the catalogue's issuer can answer for a ticker; a same-code book of another
// issuer never does, and two vetted issuances are refused with a named reason rather than one being picked.
func TestStellarIssuance_IdentityIsIssuerBound(t *testing.T) {
	r := newChokepointReader(nil)
	r.prices[issID("USDT0", issOther)+"/fiat:USD"] = "0.50000000000000"
	r.prices[issID("EUROB", issVetted)+"/fiat:USD"] = "1.00000000000000"
	r.prices[issID("EUROBX", issVetted)+"/fiat:USD"] = "1.00000000000000"
	for name, cat := range map[string]*currency.Catalogue{"vetted elsewhere": issuanceCatalogue(t, issVetted), "no catalogue": nil} {
		srv := startHTTPTest(t, v1.New(v1.Options{Prices: r, VerifiedCurrencies: cat}).Handler())
		code, body := issuanceGet(t, srv.URL, "crypto:USDT0", "fiat:USD", false)
		if code != 404 || !strings.HasSuffix(body["type"].(string), "/price-not-found") {
			t.Fatalf("%s: impostor issuer answered for crypto:USDT0: %d %v", name, code, body)
		}
	}
	srv := startHTTPTest(t, v1.New(v1.Options{Prices: r, VerifiedCurrencies: issuanceCatalogue(t, issVetted)}).Handler())
	code, body := issuanceGet(t, srv.URL, "crypto:EUROB", "fiat:USD", false)
	if code != 404 || !strings.HasSuffix(body["type"].(string), "/price-not-found") || body["reason"] != string(v1.UnpricedAmbiguousIssuance) {
		t.Fatalf("ambiguous ticker: %d %v", code, body)
	}
}

// TestStellarIssuance_PegGivesWayOnlyToObservedPrice: crypto:PYUSD's declared 1.0 is replaced by its issuance's traded price,
// unclamped, and kept (unlabelled) when that market is withheld.
func TestStellarIssuance_PegGivesWayOnlyToObservedPrice(t *testing.T) {
	vetted := issID("PYUSD", issVetted)
	for _, tc := range []struct {
		name, price, priceType, tier string
		thin                         []string
	}{
		{name: "traded", price: "0.99710000000000", priceType: "vwap", tier: v1.PriceTierStellarIssuance},
		{name: "thin", price: "1.000000000000", priceType: "peg", thin: []string{vetted}},
	} {
		r := newChokepointReader(nil, tc.thin...)
		r.prices[vetted+"/fiat:USD"] = "0.99710000000000"
		srv := startHTTPTest(t, v1.New(v1.Options{Prices: r, VerifiedCurrencies: issuanceCatalogue(t, issVetted)}).Handler())
		code, body := issuanceGet(t, srv.URL, "crypto:PYUSD", "fiat:USD", false)
		data, _ := body["data"].(map[string]any)
		if code != 200 || data["price"] != tc.price || data["price_type"] != tc.priceType || (data["price_tier"] != nil) != (tc.tier != "") {
			t.Fatalf("%s: %d %v", tc.name, code, body)
		}
	}
}

// TestStellarIssuance_TickerMatchIsCaseExact: oracle symbols are case-significant, so a catalogue ticker USDE (found by the
// case-folding lookup) never answers for crypto:USDe.
func TestStellarIssuance_TickerMatchIsCaseExact(t *testing.T) {
	cat, err := currency.LoadFromBytes([]byte("verified_currencies:\n  - ticker: USDE\n    slug: usde\n    name: USDE\n" +
		"    class: stablecoin\n    networks:\n      - network: stellar\n        code: USDE\n        issuer: " + issVetted +
		"\n        asset_id: USDE-" + issVetted + "\n"))
	if err != nil {
		t.Fatal(err)
	}
	r := newChokepointReader(nil)
	r.prices[issID("USDE", issVetted)+"/fiat:USD"] = "0.99900000000000"
	srv := startHTTPTest(t, v1.New(v1.Options{Prices: r, VerifiedCurrencies: cat}).Handler())
	if code, body := issuanceGet(t, srv.URL, "crypto:USDe", "fiat:USD", false); code != 404 {
		t.Fatalf("crypto:USDe answered from USDE: %d %v", code, body)
	}
}

// namedOracle answers one fiat:USD oracle row per listed asset id, sUSDe's last published 8 days ago.
type namedOracle struct{ stubOracleReader }

func (namedOracle) LatestOracleUpdatesForAssets(_ context.Context, assets []canonical.Asset, _ string) ([]canonical.OracleUpdate, error) {
	usd, _ := canonical.ParseAsset("fiat:USD")
	var out []canonical.OracleUpdate
	for _, a := range assets {
		switch a.String() {
		case "crypto:USDe", "rwa:BENJI":
			out = append(out, canonical.OracleUpdate{Source: "redstone", Asset: a, Quote: usd, Timestamp: time.Now().Add(-time.Hour)})
		case "crypto:sUSDe":
			out = append(out, canonical.OracleUpdate{Source: "redstone", Asset: a, Quote: usd, Timestamp: time.Now().Add(-8 * 24 * time.Hour)})
		}
	}
	return out, nil
}

// TestStellarIssuance_UnpricedReasonsAreAdditive: a pair a live oracle prices that we cannot price stays a price-not-found 404 and
// names why; a pair no oracle prices, or only one silent past the streams window, keeps the bare not-found.
func TestStellarIssuance_UnpricedReasonsAreAdditive(t *testing.T) {
	srv := startHTTPTest(t, v1.New(v1.Options{Prices: newChokepointReader(nil), Oracle: &namedOracle{}}).Handler())
	for _, tc := range []struct{ asset, quote, reason string }{
		{"crypto:USDe", "fiat:USD", string(v1.UnpricedNoObservableMarket)},
		{"rwa:BENJI", "fiat:USD", string(v1.UnpricedNoObservableMarket)},
		{"crypto:USDe", "fiat:JPY", ""},
		{"crypto:sUSDe", "fiat:USD", ""},
	} {
		code, body := issuanceGet(t, srv.URL, tc.asset, tc.quote, false)
		reason, _ := body["reason"].(string)
		if code != 404 || !strings.HasSuffix(body["type"].(string), "/price-not-found") || reason != tc.reason {
			t.Errorf("%s/%s: %d %v, want price-not-found reason %q", tc.asset, tc.quote, code, body, tc.reason)
		}
	}
}
