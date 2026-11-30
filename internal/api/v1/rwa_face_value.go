// Copyright (c) 2026 Stellar Index contributors.
// SPDX-License-Identifier: Apache-2.0

package v1

import (
	"math/big"
	"sort"
	"strings"

	"github.com/Stellar-Index/StellarIndex/internal/canonical"
)

// rwaFaceValueLabel is how the face-value total is labelled wherever it is shown.
const rwaFaceValueLabel = "face value, unverified"

const rwaFaceValueBasis = "Members this index holds supply for but values on neither basis, whose issuer-bound SEP-1 entry declares a " +
	"currency as the token's anchor_asset: each token counted as one unit of that currency, per currency and never converted. " +
	"The unit is the issuer's own declaration, unchecked against any price, oracle or NAV, so this is not part of any verified " +
	"total, price or ordering on this surface."

// RWAFaceValue totals the members only an issuer-declared currency unit can size. It is never added to a verified figure.
type RWAFaceValue struct {
	Label string `json:"label"`
	// InVerifiedTotal is always false, served so the separation is read from the document.
	InVerifiedTotal bool                `json:"in_verified_total"`
	Assets          int                 `json:"assets"`
	ByCurrency      []RWAFaceValueTotal `json:"by_currency"`
	Basis           string              `json:"basis"`
}

// RWAFaceValueTotal is one currency's face-value sum, in that currency's units, exact.
type RWAFaceValueTotal struct {
	Currency string `json:"currency"`
	Amount   string `json:"amount"`
	Assets   int    `json:"assets"`
	// LowerBound is true when a summed supply is a provable floor.
	LowerBound bool `json:"lower_bound"`
}

// rwaFaceValueOf sums the face-value members of the finished verified rows, or nil when none qualifies.
func rwaFaceValueOf(assets []RWAAsset) *RWAFaceValue {
	type acc struct {
		sum      *big.Rat
		scale    int
		assets   int
		lowerBnd bool
	}
	by := map[string]*acc{}
	for _, a := range assets {
		cur, units, ok := rwaFaceValueUnits(a)
		if !ok {
			continue
		}
		g := by[cur]
		if g == nil {
			g = &acc{sum: new(big.Rat)}
			by[cur] = g
		}
		g.sum.Add(g.sum, units)
		g.scale = max(g.scale, *a.Decimals)
		g.assets++
		g.lowerBnd = g.lowerBnd || a.CirculatingSupplyLowerBound
	}
	if len(by) == 0 {
		return nil
	}
	out := &RWAFaceValue{Label: rwaFaceValueLabel, Basis: rwaFaceValueBasis, ByCurrency: make([]RWAFaceValueTotal, 0, len(by))}
	for cur, g := range by {
		out.Assets += g.assets
		out.ByCurrency = append(out.ByCurrency, RWAFaceValueTotal{
			Currency: cur, Amount: trimDecimalZeros(g.sum.FloatString(g.scale)), Assets: g.assets, LowerBound: g.lowerBnd,
		})
	}
	sort.Slice(out.ByCurrency, func(i, j int) bool { return out.ByCurrency[i].Currency < out.ByCurrency[j].Currency })
	return out
}

// rwaFaceValueUnits is a row's supply in its declared currency's units, when the row qualifies: unvalued on both bases, a
// known scale and supply, and an anchor_asset naming a known fiat currency.
func rwaFaceValueUnits(a RWAAsset) (string, *big.Rat, bool) {
	if a.Valuation.MarketCapUSD != nil || a.ReferenceValuation.ValueUSD != nil || a.Decimals == nil || *a.Decimals < 0 {
		return "", nil, false
	}
	cur := strings.ToUpper(strings.TrimSpace(a.AnchorAsset))
	if !canonical.IsKnownFiat(cur) {
		return "", nil, false
	}
	supply := ratFromOptionalString(a.CirculatingSupply)
	if supply == nil || supply.Sign() < 0 {
		return "", nil, false
	}
	scale := new(big.Rat).SetInt(new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(*a.Decimals)), nil))
	return cur, supply.Quo(supply, scale), true
}

// trimDecimalZeros drops a fraction's trailing zeros, and the point with them, without touching the integer part.
func trimDecimalZeros(s string) string {
	if !strings.Contains(s, ".") {
		return s
	}
	s = strings.TrimRight(s, "0")
	return strings.TrimSuffix(s, ".")
}
