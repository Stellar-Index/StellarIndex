package v1

import (
	"context"
	"errors"
	"math/big"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/canonical"
	"github.com/Stellar-Index/StellarIndex/internal/storage/timescale"
)

// tipDailyLegs binds the tip's FX legs while the daily primary's policy is in force: each ticker's newest committed reference
// rate at now, without the closed surfaces' lag, carrying its value date and kind. daily=false under the hourly rule, where the
// tip keeps converting at the live snapshot. A ticker no daily row labels (withheld, unresolved, aged out) withholds the price.
func (s *Server) tipDailyLegs(ctx context.Context, tickers []string) (legs map[string]fxLeg, daily bool, err error) {
	if s.fxFixings == nil {
		return nil, false, nil
	}
	p := s.fxFixings.currentPolicy()
	if !p.Active() {
		return nil, false, nil
	}
	legs, err = s.bindFXFixingsUnder(ctx, p, tickers, time.Now().UTC().Add(timescale.FXFixingLag))
	if errors.Is(err, errFXLegMissing) {
		return nil, true, newPriceWithheld(PriceWithheldFXLeg)
	}
	return legs, true, err
}

// tipDailyFiatCross is [Server.tryFiatCrossRate] under the daily primary: rate_usd[quote] / rate_usd[asset] from the bound
// rows in exact NUMERIC, observed at the older leg, labelled with the merged basis.
func tipDailyFiatCross(asset, quote canonical.Asset, legs map[string]fxLeg) (PriceSnapshot, []string, bool) {
	rateOf := func(code string) (*big.Rat, bool) {
		if code == "USD" {
			return big.NewRat(1, 1), true
		}
		return fixingRate(legs[code].FXFixingBinding)
	}
	rateAsset, okA := rateOf(asset.Code)
	rateQuote, okQ := rateOf(quote.Code)
	if !okA || !okQ {
		return PriceSnapshot{}, nil, false
	}
	var sources []string
	var observedAt time.Time
	var basis *fxBasis
	for _, code := range []string{asset.Code, quote.Code} {
		leg, ok := legs[code]
		if !ok {
			continue
		}
		sources = appendFXSource(sources, leg.Source)
		if observedAt.IsZero() || leg.Effective().Before(observedAt) {
			observedAt = leg.Effective()
		}
		basis = mergeBasis(basis, leg.basis)
	}
	out := PriceSnapshot{
		AssetID:    asset.String(),
		Quote:      quote.String(),
		Price:      formatCrossRate(new(big.Rat).Quo(rateQuote, rateAsset)),
		PriceType:  PriceTypeReferenceRate,
		ObservedAt: WireTime(observedAt),
	}
	basis.stamp(&out)
	return out, sources, true
}

// tipDailyUSDAnchored is [Server.tryUSDAnchoredFiatCross] under the daily primary: the USD leg as the tip resolves it × the
// bound rate, observed at the older leg, labelled with the leg's basis. Returns as tryUSDAnchoredFiatCross does.
func (s *Server) tipDailyUSDAnchored(ctx context.Context, asset, quote canonical.Asset, leg fxLeg) (PriceSnapshot, []string, bool, bool, error) {
	usd, usdSources, usdServed, _, ok, withheld, err := s.resolveUSDLeg(ctx, asset)
	switch {
	case err != nil:
		return PriceSnapshot{}, nil, false, false, err
	case withheld:
		return PriceSnapshot{}, nil, false, true, nil
	case !ok || isDeclaredPeg(usd):
		return PriceSnapshot{}, nil, false, false, nil
	}
	usdRat, okU := new(big.Rat).SetString(usd.Price)
	rate, okR := fixingRate(leg.FXFixingBinding)
	if !okU || !okR {
		return PriceSnapshot{}, nil, false, false, nil
	}
	out := usd
	out.AssetID = asset.String()
	out.Quote = quote.String()
	out.Price = formatCrossRate(new(big.Rat).Mul(usdRat, rate))
	out.ObservedAt = WireTime(olderNonZero(time.Time(usd.ObservedAt), leg.Effective()))
	out.usdLeg = &usdLegFacts{sources: usdSources, served: usdServed}
	leg.basis.stamp(&out)
	return out, appendFXSource(usdSources, leg.Source), true, false, nil
}
