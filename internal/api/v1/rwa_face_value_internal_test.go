// Copyright (c) 2026 Stellar Index contributors.
// SPDX-License-Identifier: Apache-2.0

package v1

import (
	"testing"

	"github.com/Stellar-Index/StellarIndex/internal/rwa"
)

func faceRow(code, anchor, supply string, decimals int, lowerBound bool) RWAAsset {
	return RWAAsset{
		Code: code, Issuer: "GISSUER" + code, AnchorAsset: anchor, CirculatingSupply: &supply, Decimals: &decimals,
		CirculatingSupplyLowerBound: lowerBound,
		Valuation:                   RWAValuation{Status: RWAValuationUnpriced},
		ReferenceValuation:          RWAReferenceValuation{Status: RWAPremiumNoReference},
	}
}

func faceExcluded(fv *RWAFaceValue) map[string]int {
	out := map[string]int{}
	if fv != nil {
		for _, e := range fv.Excluded {
			out[e.Reason] = e.Assets
		}
	}
	return out
}

// A member valued on neither basis whose issuer declares a currency unit is totalled at face value, exactly, per currency,
// and kept out of every verified total; nothing qualifying is an absent block, not a zero.
func TestRWAFaceValue_SeparateExactAndNeverVerified(t *testing.T) {
	valued := faceRow("VAL", "USD", "50000000", 7, false)
	v := "5.00"
	valued.ReferenceValuation = RWAReferenceValuation{Status: RWAReferenceValuationPublished, ValueUSD: &v}
	unmeasured := faceRow("UNMS", "EUR", "1000", 3, false)
	unmeasured.Valuation.Status = RWAValuationUnmeasured
	assets := []RWAAsset{
		// 123,456,789,012.3456789 USD: more significant digits than a float64 carries.
		faceRow("BOND", "USD", "1234567890123456789", 7, false),
		faceRow("NOTE", " usd ", "5", 2, true),
		unmeasured,
		faceRow("ISIN", "US0378331005", "1000", 7, false),
		faceRow("GOLD", "XAU", "1000", 7, false),
		valued,
	}
	before := rwaSummarise(assets, rwaTruncation{})

	fv := rwaFaceValueOf(assets, rwaTruncation{})
	if fv == nil {
		t.Fatal("face value block missing")
	}
	if fv.InVerifiedTotal || fv.Label != rwaFaceValueLabel || fv.Assets != 3 || len(fv.Excluded) != 0 {
		t.Errorf("block = %+v, want 3 assets labelled %q, none excluded, not in the verified total", fv, rwaFaceValueLabel)
	}
	if len(fv.ByCurrency) != 2 {
		t.Fatalf("by_currency = %+v, want EUR and USD", fv.ByCurrency)
	}
	eur, usd := fv.ByCurrency[0], fv.ByCurrency[1]
	if eur.Currency != "EUR" || eur.Amount != "1" || eur.Assets != 1 || eur.LowerBound {
		t.Errorf("EUR = %+v, want 1 over one asset, exact", eur)
	}
	if usd.Currency != "USD" || usd.Amount != "123456789012.3956789" || usd.Assets != 2 || !usd.LowerBound {
		t.Errorf("USD = %+v, want 123456789012.3956789 over two assets, a lower bound (one floor supply)", usd)
	}

	after := rwaSummarise(assets, rwaTruncation{})
	if derefOpt(before.ReferenceValuation.ValueUSD) != "5.00" || derefOpt(after.ReferenceValuation.ValueUSD) != "5.00" {
		t.Errorf("verified reference total = %s → %s, want 5.00 both times", derefOpt(before.ReferenceValuation.ValueUSD), derefOpt(after.ReferenceValuation.ValueUSD))
	}

	if got := rwaFaceValueOf([]RWAAsset{valued, faceRow("ISIN", "US0378331005", "1", 7, false)}, rwaTruncation{}); got != nil {
		t.Errorf("nothing at face value: %+v, want the block absent", got)
	}
}

// A row whose valuation a guard REFUSED is not plainly unpriced: its supply or scale is in doubt, so it is never summed at
// face value. It is counted under its named reason and the total is a lower bound. One case per refusal.
func TestRWAFaceValue_RefusedRowsAreExcludedByName(t *testing.T) {
	withheld := func(status string, reason MarketCapWithheldReason) RWAAsset {
		r := faceRow("REF", "USD", "1000000000", 7, false)
		r.Valuation = RWAValuation{Status: status, MarketCapWithheldReason: reason}
		return r
	}
	noSupply := faceRow("NOSU", "USD", "1", 7, false)
	noSupply.CirculatingSupply = nil
	noScale := faceRow("NOSC", "USD", "1", 7, false)
	noScale.Decimals = nil
	for name, tc := range map[string]struct {
		row    RWAAsset
		reason string
	}{
		"decimals_mismatch":         {withheld(RWAValuationDecimalsUnknown, MarketCapWithheldDecimalsDiffer), "decimals_mismatch"},
		"supply_stale":              {withheld(RWAValuationCapWithheld, MarketCapWithheldSupplyStale), "supply_stale"},
		"ticker_collision":          {withheld(RWAValuationCapWithheld, MarketCapWithheldTickerCollision), "ticker_collision"},
		"low_liquidity":             {withheld(RWAValuationLowLiquidity, MarketCapWithheldLowLiquidity), "low_liquidity"},
		"decimals_unavailable":      {withheld(RWAValuationDecimalsUnknown, ""), RWAValuationDecimalsUnknown},
		"cap withheld, no reason":   {withheld(RWAValuationCapWithheld, ""), RWAValuationCapWithheld},
		"unpriced, reason attached": {withheld(RWAValuationUnpriced, MarketCapWithheldPriceBasis), "price_basis"},
		"no supply":                 {noSupply, RWAValuationNoSupply},
		"no scale":                  {noScale, RWAValuationDecimalsUnknown},
	} {
		t.Run(name, func(t *testing.T) {
			fv := rwaFaceValueOf([]RWAAsset{faceRow("OK", "USD", "10000000", 7, false), tc.row}, rwaTruncation{})
			if fv == nil || len(fv.ByCurrency) != 1 || fv.ByCurrency[0].Amount != "1" || fv.Assets != 1 {
				t.Fatalf("face value = %+v, want only the plainly unpriced row (1 USD)", fv)
			}
			if got := faceExcluded(fv); got[tc.reason] != 1 || len(got) != 1 {
				t.Errorf("excluded = %v, want one row under %q", got, tc.reason)
			}
			if !fv.LowerBound || !fv.ByCurrency[0].LowerBound {
				t.Errorf("a total with an excluded member must be a lower bound: %+v", fv)
			}
		})
	}

	// Only refused rows: the block still says what it left out, with no total to misread.
	only := rwaFaceValueOf([]RWAAsset{withheld(RWAValuationCapWithheld, MarketCapWithheldSupplyStale)}, rwaTruncation{})
	if only == nil || len(only.ByCurrency) != 0 || faceExcluded(only)["supply_stale"] != 1 || !only.LowerBound {
		t.Errorf("refused-only = %+v, want an empty total naming the exclusion", only)
	}
}

// A capped or partly unread membership may hold more face-value members than were seen: every total is a lower bound.
func TestRWAFaceValue_TruncatedMembershipIsALowerBound(t *testing.T) {
	fv := rwaFaceValueOf([]RWAAsset{faceRow("OK", "USD", "10000000", 7, false)}, rwaTruncation{unread: 1})
	if fv == nil || !fv.LowerBound || !fv.ByCurrency[0].LowerBound {
		t.Fatalf("truncated set = %+v, want every figure a lower bound", fv)
	}
	if faceExcluded(fv)[rwaFaceValueExcludedTruncated] != 1 {
		t.Errorf("excluded = %v, want the truncation named", faceExcluded(fv))
	}
}

// The verified figure beside a matched curator company is a lower bound whenever it may leave value out.
func TestRWAVerifiedFigureFor_PartialIsALowerBound(t *testing.T) {
	m, ok := rwa.CuratedCompanyMatchFor("Etherfuse")
	if !ok {
		t.Fatal("Etherfuse is a reviewed row")
	}
	v := "10.50"
	valued := RWAAsset{Code: "CETES", Issuer: m.Issuers[0], ReferenceValuation: RWAReferenceValuation{ValueUSD: &v}}
	unvalued := RWAAsset{Code: "USTRY", Issuer: m.Issuers[0]}
	other := RWAAsset{Code: "CETES", Issuer: "GOTHER", ReferenceValuation: RWAReferenceValuation{ValueUSD: &v}}

	exact := rwaVerifiedFigureFor(m, []RWAAsset{valued, other}, false)
	if exact.Assets != 1 || derefOpt(exact.ValueUSD) != "10.50" || exact.LowerBound {
		t.Errorf("exact = %+v, want the one matched row by issuer, not the same code from another issuer", exact)
	}
	if got := rwaVerifiedFigureFor(m, []RWAAsset{valued, unvalued}, false); !got.LowerBound || got.AssetsUnvalued != 1 {
		t.Errorf("one unvalued = %+v, want a lower bound naming it", got)
	}
	if got := rwaVerifiedFigureFor(m, []RWAAsset{valued}, true); !got.LowerBound {
		t.Errorf("truncated set = %+v, want a lower bound", got)
	}
}

func derefOpt(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}
