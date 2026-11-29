package v1

import (
	"context"
	"errors"
	"slices"

	"github.com/Stellar-Index/StellarIndex/internal/canonical"
	"github.com/Stellar-Index/StellarIndex/internal/pricingguard"
)

// errAssetSubstanceUnread: no book of the asset cleared the floor and one could not be measured, so there is no verdict to
// serve or withhold on; callers take the read-failure path (503, batch `unread`).
var errAssetSubstanceUnread = errors.New("api: the asset's market substance could not be measured")

// assetUSDWithheld is the asset listing's substance verdict ([pricingguard.AssetSubstanceVerdict]: an on-chain asset's USD
// price stands if ANY of its native, fiat:USD and USD-peg books clears the floor; native and off-chain assets are out of scope)
// applied to a price read, so /v1/price never serves a price the listing would withhold. On a refusal each book goes through
// [withheldBy], the chokepoint, which records the evidence and, under the request's include_thin opt-in, admits the thin leg
// with its label as the classic-quoted route does; with no opt-in on ctx nothing is admitted.
func (s *Server) assetUSDWithheld(ctx context.Context, asset canonical.Asset) (PriceWithheldReason, error) {
	// The XLM SAC is XLM: its USD price is native's, which the verdict leaves out of scope.
	if slices.ContainsFunc(assetAliases(asset), func(a canonical.Asset) bool { return a.Type == canonical.AssetNative }) {
		return "", nil
	}
	allowed, measured, _ := pricingguard.AssetSubstanceVerdictThinServed(ctx, s.Substance, asset, s.USDPeggedClassics, "price_read")
	switch {
	case allowed:
		return "", nil
	case !measured:
		return "", errAssetSubstanceUnread
	}
	for _, q := range append([]canonical.Asset{canonical.NativeAsset(), defaultPriceQuote}, s.USDPeggedClassics...) {
		if !sameAsset(asset, q) && withheldBy(ctx, s.Substance, nil, asset, q, "price_read") == pricingguard.NotWithheld {
			return "", nil
		}
	}
	return PriceWithheldSubstance, nil
}

// gatedFallback is [Server.priceFallback]'s substance step, run before any layer can serve. A refused declared USD peg may still
// take the stablecoin-proxy layer, whose peg/XLM read is gated by the reader, as the listing fills a declared peg.
func (s *Server) gatedFallback(ctx context.Context, asset, quote canonical.Asset) (fallbackResult, bool) {
	reason, err := s.assetUSDWithheld(ctx, asset)
	switch {
	case err != nil:
		return fallbackResult{err: err}, true
	case reason == "":
		return fallbackResult{}, false
	case !s.isDeclaredUSDPeg(asset):
		return fallbackResult{withheld: reason}, true
	}
	snap, srcs, ok, withheld, err := s.tryStablecoinFiatProxy(ctx, asset, quote)
	switch {
	case err != nil:
		return fallbackResult{err: err}, true
	case ok:
		return fallbackResult{snap: snap, sources: srcs, triangulated: true, ok: true, stale: true}, true
	case withheld != "":
		return fallbackResult{withheld: withheld}, true
	}
	return fallbackResult{withheld: reason}, true
}
