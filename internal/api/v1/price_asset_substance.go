package v1

import (
	"context"
	"errors"

	"github.com/Stellar-Index/StellarIndex/internal/canonical"
	"github.com/Stellar-Index/StellarIndex/internal/pricingguard"
)

// errAssetSubstanceUnread: no book of the asset cleared the floor and one could not be measured, so there is no verdict to
// serve or withhold on; callers take the read-failure path (503, batch `unread`).
var errAssetSubstanceUnread = errors.New("api: the asset's market substance could not be measured")

// assetUSDWithheld is the asset listing's substance verdict ([pricingguard.AssetSubstanceVerdict]: an on-chain asset's USD
// price stands if ANY of its native, fiat:USD and USD-peg books clears the floor; XLM and off-chain assets are out of scope)
// applied to a price read, so /v1/price never serves a price the listing would withhold. A refusal is judged once more on the
// book that got furthest through [withheldBy], the chokepoint, which counts it once, records its evidence and, under the
// request's include_thin opt-in, admits it with its label as the classic-quoted route does.
func (s *Server) assetUSDWithheld(ctx context.Context, asset canonical.Asset) (PriceWithheldReason, error) {
	allowed, measured, book := pricingguard.AssetSubstanceBook(ctx, s.Substance, asset, s.USDPeggedClassics, "price_read")
	switch {
	case allowed:
		return "", nil
	case !measured:
		return "", errAssetSubstanceUnread
	case withheldBy(ctx, s.Substance, nil, asset, book, "price_read") != pricingguard.NotWithheld:
		return PriceWithheldSubstance, nil
	}
	// NotWithheld on a refused book is a thin admission, or a re-measure that failed open after the verdict cache turned
	// over; only the first may serve.
	if ThinAdmissionFrom(ctx).Admitted() {
		return "", nil
	}
	return "", errAssetSubstanceUnread
}

// gateFallbackServe is [Server.priceFallback]'s substance step for a layer that answers from the aggregator's cached VWAP
// (directly, or as a cross's USD leg), which the reader's substance check never reaches: fb stands only if the listing would
// price the asset. It runs only when such a layer has an answer, so a miss reads no substance.
func (s *Server) gateFallbackServe(ctx context.Context, asset canonical.Asset, fb fallbackResult) fallbackResult {
	reason, err := s.assetUSDWithheld(ctx, asset)
	switch {
	case err != nil:
		return fallbackResult{err: err}
	case reason != "":
		return fallbackResult{withheld: reason}
	}
	return fb
}
