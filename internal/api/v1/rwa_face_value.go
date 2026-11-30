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
	"total, price or ordering on this surface. Only a plainly unpriced row is summed: one whose market cap a guard refused " +
	"(a contradicted scale, a stale supply, a ticker collision, thin liquidity) or that lacks a supply or scale is counted in " +
	"`excluded` under its reason, and any exclusion or capped membership makes every figure a lower bound."

// RWAFaceValue totals the members only an issuer-declared currency unit can size. It is never added to a verified figure.
type RWAFaceValue struct {
	Label string `json:"label"`
	// InVerifiedTotal is always false, served so the separation is read from the document.
	InVerifiedTotal bool                `json:"in_verified_total"`
	Assets          int                 `json:"assets"`
	ByCurrency      []RWAFaceValueTotal `json:"by_currency"`
	// LowerBound is true when any member may be missing from the totals: an excluded row or a capped membership.
	LowerBound bool `json:"lower_bound"`
	// Excluded names what was left out, per reason: fiat-anchored rows a guard refused or that lack supply or scale, and
	// `membership_truncated` when a cap or unread source bound the set.
	Excluded []RWAFaceValueExclusion `json:"excluded"`
	Basis    string                  `json:"basis"`
}

// RWAFaceValueExclusion counts the fiat-anchored members one reason kept out of the face-value totals.
type RWAFaceValueExclusion struct {
	Reason string `json:"reason"`
	Assets int    `json:"assets"`
}

// rwaFaceValueExcludedTruncated names a membership a cap or unread source bound; its count is 1, the set, not a row count.
const rwaFaceValueExcludedTruncated = "membership_truncated"

// RWAFaceValueTotal is one currency's face-value sum, in that currency's units, exact.
type RWAFaceValueTotal struct {
	Currency string `json:"currency"`
	Amount   string `json:"amount"`
	Assets   int    `json:"assets"`
	// LowerBound is true when a summed supply is a provable floor.
	LowerBound bool `json:"lower_bound"`
}

type rwaFaceValueAcc struct {
	sum    *big.Rat
	scale  int
	assets int
	floor  bool
}

// rwaFaceValueOf sums the face-value members of the finished verified rows; nil when no row is fiat-anchored and
// unvalued. Anything left out is named in Excluded and makes every total a lower bound.
func rwaFaceValueOf(assets []RWAAsset, trunc rwaTruncation) *RWAFaceValue {
	by := map[string]*rwaFaceValueAcc{}
	excluded := map[string]int{}
	for _, a := range assets {
		cur, units, refused, candidate := rwaFaceValueUnits(a)
		switch {
		case !candidate:
			continue
		case refused != "":
			excluded[refused]++
			continue
		}
		g := by[cur]
		if g == nil {
			g = &rwaFaceValueAcc{sum: new(big.Rat)}
			by[cur] = g
		}
		g.sum.Add(g.sum, units)
		g.scale = max(g.scale, *a.Decimals)
		g.assets++
		g.floor = g.floor || a.CirculatingSupplyLowerBound
	}
	if len(by) == 0 && len(excluded) == 0 {
		return nil
	}
	if trunc.any() {
		excluded[rwaFaceValueExcludedTruncated] = 1
	}
	partial := len(excluded) > 0
	out := &RWAFaceValue{
		Label: rwaFaceValueLabel, Basis: rwaFaceValueBasis, LowerBound: partial,
		ByCurrency: make([]RWAFaceValueTotal, 0, len(by)), Excluded: make([]RWAFaceValueExclusion, 0, len(excluded)),
	}
	for cur, g := range by {
		out.Assets += g.assets
		out.LowerBound = out.LowerBound || g.floor
		out.ByCurrency = append(out.ByCurrency, RWAFaceValueTotal{
			Currency: cur, Amount: trimDecimalZeros(g.sum.FloatString(g.scale)), Assets: g.assets, LowerBound: g.floor || partial,
		})
	}
	for reason, n := range excluded {
		out.Excluded = append(out.Excluded, RWAFaceValueExclusion{Reason: reason, Assets: n})
	}
	sort.Slice(out.ByCurrency, func(i, j int) bool { return out.ByCurrency[i].Currency < out.ByCurrency[j].Currency })
	sort.Slice(out.Excluded, func(i, j int) bool { return out.Excluded[i].Reason < out.Excluded[j].Reason })
	return out
}

// rwaFaceValueUnits reads one row. candidate: fiat-anchored and valued on neither basis. Of those, only a plainly
// unpriced or unmeasured row with no withheld-cap reason and a known supply and scale is summed; any other is refused
// under its reason, since a guard's refusal (a contradicted scale, a stale supply) puts the amount itself in doubt.
func rwaFaceValueUnits(a RWAAsset) (cur string, units *big.Rat, refused string, candidate bool) {
	if a.Valuation.MarketCapUSD != nil || a.ReferenceValuation.ValueUSD != nil {
		return "", nil, "", false
	}
	cur = strings.ToUpper(strings.TrimSpace(a.AnchorAsset))
	if !canonical.IsKnownFiat(cur) {
		return "", nil, "", false
	}
	switch {
	case a.Valuation.MarketCapWithheldReason != "":
		return cur, nil, string(a.Valuation.MarketCapWithheldReason), true
	case a.Valuation.Status != RWAValuationUnpriced && a.Valuation.Status != RWAValuationUnmeasured:
		return cur, nil, a.Valuation.Status, true
	case a.Decimals == nil || *a.Decimals < 0:
		return cur, nil, RWAValuationDecimalsUnknown, true
	}
	supply := ratFromOptionalString(a.CirculatingSupply)
	if supply == nil || supply.Sign() < 0 {
		return cur, nil, RWAValuationNoSupply, true
	}
	scale := new(big.Rat).SetInt(new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(*a.Decimals)), nil))
	return cur, supply.Quo(supply, scale), "", true
}

// trimDecimalZeros drops a fraction's trailing zeros, and the point with them, without touching the integer part.
func trimDecimalZeros(s string) string {
	if !strings.Contains(s, ".") {
		return s
	}
	s = strings.TrimRight(s, "0")
	return strings.TrimSuffix(s, ".")
}
