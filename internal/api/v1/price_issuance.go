package v1

import (
	"context"
	"net/http"
	"strings"

	"github.com/Stellar-Index/StellarIndex/internal/canonical"
	"github.com/Stellar-Index/StellarIndex/internal/currency"
)

// PriceTierStellarIssuance labels a crypto-ticker price read from the market of the ticker's one vetted Stellar issuance
// (named by issuance_asset_id): the token as it trades on Stellar, never a global or aggregated price.
const PriceTierStellarIssuance = "stellar_issuance"

// PriceUnpricedReason names why an asset an oracle prices has no price of ours; it rides a price-not-found problem's `reason`.
type PriceUnpricedReason string

const (
	// UnpricedNoObservableMarket: an oracle prices the pair, but no market we observe trades it.
	UnpricedNoObservableMarket PriceUnpricedReason = "no_observable_market"
	// UnpricedNAVOnlyOffchain: the oracle's number is an off-chain reference (a fund NAV or an off-chain listing).
	UnpricedNAVOnlyOffchain PriceUnpricedReason = "nav_only_offchain"
	// UnpricedAmbiguousIssuance: the catalogue vets more than one Stellar issuance for the ticker, so none is chosen.
	UnpricedAmbiguousIssuance PriceUnpricedReason = "ambiguous_issuance"
)

type issuanceVerdict int

const (
	issuanceNone issuanceVerdict = iota
	issuanceOne
	issuanceAmbiguous
)

// vettedIssuance maps a crypto ticker to its catalogue-vetted Stellar issuance, the only source of that binding: the issuer comes
// from the entry, so a same-code token of any other issuer never matches, and two vetted issuances are refused rather than picked.
func (s *Server) vettedIssuance(asset canonical.Asset) (canonical.Asset, issuanceVerdict) {
	if asset.Type != canonical.AssetCrypto || s.VerifiedCurrencies == nil {
		return canonical.Asset{}, issuanceNone
	}
	vc, ok := s.VerifiedCurrencies.LookupByTicker(asset.Code)
	if !ok || vc.ReferenceOnly || vc.Class == currency.ClassFiat {
		return canonical.Asset{}, issuanceNone
	}
	var entries []currency.IssuanceEntry
	for _, n := range vc.Issuance {
		if n.Network == "stellar" {
			entries = append(entries, n)
		}
	}
	switch {
	case len(entries) > 1:
		return canonical.Asset{}, issuanceAmbiguous
	case len(entries) == 0:
		return canonical.Asset{}, issuanceNone
	}
	n := entries[0]
	a, err := canonical.ParseAsset(n.AssetID)
	if err != nil || a.Type != canonical.AssetClassic || a.Code != n.Code || a.Issuer != n.Issuer || !strings.EqualFold(n.Code, asset.Code) {
		return canonical.Asset{}, issuanceNone
	}
	return a, issuanceOne
}

// plainMiss: nothing priced it, nothing withheld it and every layer was read.
func plainMiss(fb *fallbackResult) bool { return fb != nil && fb.err == nil && fb.withheld == "" }

// issuanceStandIn answers a crypto ticker that /v1/price left unpriced, or priced only by declaration, from its vetted issuance
// through the resolve that issuance's own request runs, so the gates and flags are that request's. A declared peg gives way only
// to an observed price; a plain miss also takes the issuance's withheld or failed verdict.
func (s *Server) issuanceStandIn(r *http.Request, reader PriceReader, asset, quote canonical.Asset, ps priceServe) (canonical.Asset, priceServe, *ThinAdmission, canonical.Asset, bool) {
	miss, peg := plainMiss(ps.miss), ps.priced() && ps.snap.PriceType == "peg"
	if !miss && !peg {
		return canonical.Asset{}, priceServe{}, nil, canonical.Asset{}, false
	}
	iss, v := s.vettedIssuance(asset)
	if v != issuanceOne || sameAsset(iss, quote) {
		return canonical.Asset{}, priceServe{}, nil, canonical.Asset{}, false
	}
	ips, adm, market := s.resolvePriceServeQuoteAliases(r, reader, iss, quote)
	observed := ips.priced() && ips.snap.PriceType != "peg"
	if observed || (miss && !ips.priced() && !plainMiss(ips.miss)) {
		return iss, ips, adm, market, true
	}
	return canonical.Asset{}, priceServe{}, nil, canonical.Asset{}, false
}

// issuanceBatchRow is [Server.issuanceStandIn] for a /v1/price/batch row.
func (s *Server) issuanceBatchRow(ctx context.Context, r *http.Request, asset, quote canonical.Asset, row batchRowResult) (batchRowResult, bool) {
	miss, peg := row.skip && !row.withheld && !row.readFailed, row.ok && row.snap.PriceType == "peg"
	if !miss && !peg {
		return row, false
	}
	iss, v := s.vettedIssuance(asset)
	if v != issuanceOne || sameAsset(iss, quote) {
		return row, false
	}
	irow, _, _ := walkQuoteAliases(iss, quote, func(q canonical.Asset) (batchRowResult, *ThinAdmission) {
		return s.readBatchRowThin(ctx, r, iss, q), nil
	}, batchRowResult.answersWalk)
	switch {
	case irow.ok && irow.snap.PriceType != "peg":
		if irow.changeAnchor.IsZero() {
			irow.changeAnchor = iss
		}
		labelIssuance(&irow.snap, asset, iss)
		return irow, true
	case miss && !irow.ok && (irow.withheld || irow.readFailed):
		return irow, true
	}
	return row, false
}

// labelIssuance restamps an issuance's answer as the ticker's: the requested id, the tier, and the issuance it was read from.
func labelIssuance(snap *PriceSnapshot, requested, issuance canonical.Asset) {
	snap.AssetID = requested.String()
	snap.PriceTier = PriceTierStellarIssuance
	snap.IssuanceAssetID = issuance.String()
}

// unpricedReason names a plain miss on an asset some oracle prices in this quote; empty keeps the bare not-found.
func (s *Server) unpricedReason(ctx context.Context, asset, quote canonical.Asset) PriceUnpricedReason {
	if _, v := s.vettedIssuance(asset); v == issuanceAmbiguous {
		return UnpricedAmbiguousIssuance
	}
	if s.Oracle == nil || (asset.Type != canonical.AssetCrypto && asset.Type != canonical.AssetRWA) {
		return ""
	}
	ups, err := s.Oracle.LatestOracleUpdatesForAssets(ctx, assetAliases(asset), "")
	if err != nil {
		return ""
	}
	for _, u := range ups {
		if !sameAsset(u.Quote, quote) {
			continue
		}
		if asset.Type == canonical.AssetRWA || strings.Contains(strings.ToUpper(asset.Code), "_FUNDAMENTAL") {
			return UnpricedNAVOnlyOffchain
		}
		return UnpricedNoObservableMarket
	}
	return ""
}

// writePriceMiss is [Server.writeFallbackMiss] with a plain miss on an oracle-priced asset named by [Server.unpricedReason]. The
// problem type stays price-not-found, so a client keyed on it is unaffected.
func (s *Server) writePriceMiss(w http.ResponseWriter, r *http.Request, requested, asset, quote canonical.Asset, fb fallbackResult, ev *SubstanceEvidence) {
	if plainMiss(&fb) {
		if reason := s.unpricedReason(r.Context(), requested, quote); reason != "" {
			writeProblemCoverage(w, r,
				"https://api.stellarindex.io/errors/price-not-found",
				"No price data for pair", http.StatusNotFound, unpricedDetail(requested.String()+" / "+quote.String(), reason),
				nil, false, nil, PriceWithheldReason(reason))
			return
		}
	}
	s.writeFallbackMiss(w, r, asset, quote, fb, ev)
}

func unpricedDetail(pair string, reason PriceUnpricedReason) string {
	switch reason {
	case UnpricedNAVOnlyOffchain:
		return "an oracle publishes an off-chain reference (a NAV or an off-chain listing) for " + pair +
			", but no market we observe trades it; the oracle's number is not served as ours — see /v1/oracle/latest"
	case UnpricedAmbiguousIssuance:
		return "the verified catalogue lists more than one Stellar issuance for " + pair +
			"'s ticker, so no issuance is chosen to price it — price an issuance by its CODE-ISSUER id"
	case UnpricedNoObservableMarket:
	}
	return "an oracle prices " + pair + ", but no market we observe trades it; the oracle's number is not served as ours" +
		" — see /v1/oracle/latest"
}
