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
		ReferenceValuation:          RWAReferenceValuation{Status: RWAPremiumNoReference},
	}
}

// A member valued on neither basis whose issuer declares a currency unit is totalled at face value, exactly, per currency,
// and kept out of every verified total; nothing qualifying is an absent block, not a zero.
func TestRWAFaceValue_SeparateExactAndNeverVerified(t *testing.T) {
	valued := faceRow("VAL", "USD", "50000000", 7, false)
	v := "5.00"
	valued.ReferenceValuation = RWAReferenceValuation{Status: RWAReferenceValuationPublished, ValueUSD: &v}
	assets := []RWAAsset{
		// 123,456,789,012.3456789 USD: more significant digits than a float64 carries.
		faceRow("BOND", "USD", "1234567890123456789", 7, false),
		faceRow("NOTE", " usd ", "5", 2, true),
		faceRow("EURB", "EUR", "1000", 3, false),
		faceRow("ISIN", "US0378331005", "1000", 7, false),
		faceRow("GOLD", "XAU", "1000", 7, false),
		valued,
	}
	before := rwaSummarise(assets, rwaTruncation{})

	fv := rwaFaceValueOf(assets)
	if fv == nil {
		t.Fatal("face value block missing")
	}
	if fv.InVerifiedTotal || fv.Label != rwaFaceValueLabel || fv.Assets != 3 {
		t.Errorf("block = %+v, want 3 assets labelled %q and not in the verified total", fv, rwaFaceValueLabel)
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

	// The verified summary is computed without it and does not move.
	after := rwaSummarise(assets, rwaTruncation{})
	if derefOpt(before.ReferenceValuation.ValueUSD) != "5.00" || derefOpt(after.ReferenceValuation.ValueUSD) != "5.00" {
		t.Errorf("verified reference total = %s → %s, want 5.00 both times", derefOpt(before.ReferenceValuation.ValueUSD), derefOpt(after.ReferenceValuation.ValueUSD))
	}

	if got := rwaFaceValueOf([]RWAAsset{valued, faceRow("ISIN", "US0378331005", "1", 7, false)}); got != nil {
		t.Errorf("nothing at face value: %+v, want the block absent", got)
	}
	noScale := faceRow("NOSC", "USD", "1", 7, false)
	noScale.Decimals = nil
	if got := rwaFaceValueOf([]RWAAsset{noScale}); got != nil {
		t.Errorf("unknown scale: %+v, want refused rather than assumed", got)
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
