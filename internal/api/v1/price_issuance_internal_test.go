package v1

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/canonical"
	"github.com/Stellar-Index/StellarIndex/internal/currency"
)

const issInternalIssuer = "GA5ZSEJYB37JRC5AVCIA5MOP4RHTM335X2KGX3IHOJAPP5RE34K4KZVN"

func issInternalServer(t *testing.T) (*Server, canonical.Asset) {
	t.Helper()
	cat, err := currency.LoadFromBytes([]byte("verified_currencies:\n  - ticker: USDT0\n    slug: usdt0\n    name: USDT0\n" +
		"    class: stablecoin\n    networks:\n      - network: stellar\n        code: USDT0\n        issuer: " + issInternalIssuer +
		"\n        asset_id: USDT0-" + issInternalIssuer + "\n"))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	prices := boardStubPrices{snaps: map[string]PriceSnapshot{
		"USDT0-" + issInternalIssuer + "/fiat:USD": {Price: "0.9987", PriceType: "vwap", ObservedAt: WireTime(now)},
	}}
	usdt0, _ := canonical.NewCryptoAsset("USDT0")
	return New(Options{Prices: prices, VerifiedCurrencies: cat}), usdt0
}

// TestStellarIssuance_OnlyTheRouteLabelsIt: the tier lives in the /v1/price and batch handlers, never in the shared price read
// every other consumer (asset valuation, markets, SEP-40, the aggregator's readers) goes through, so none of them can take it
// as the ticker's price; the board reads the route and carries the label beside the price.
func TestStellarIssuance_OnlyTheRouteLabelsIt(t *testing.T) {
	s, usdt0 := issInternalServer(t)
	usd, _ := canonical.NewFiatAsset("USD")
	ctx := context.Background()
	if _, _, _, err := s.readPriceWithAliases(ctx, s.Prices, usdt0, usd); !errors.Is(err, ErrPriceNotFound) {
		t.Fatalf("shared read priced the ticker: %v", err)
	}
	if fb := s.priceFallback(ctx, usdt0, usd, ErrPriceNotFound); fb.ok {
		t.Fatalf("fallback chain priced the ticker: %+v", fb.snap)
	}
	op := s.boardOurPrice(ctx, usdt0, usd)
	if op.Status != boardPriced || op.PriceTier != PriceTierStellarIssuance || op.IssuanceAssetID != "USDT0-"+issInternalIssuer {
		t.Fatalf("board our_price = %+v, want priced with the stellar_issuance label", op)
	}
}
