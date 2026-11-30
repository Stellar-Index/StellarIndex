package v1

import (
	"context"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/domain"
	"github.com/Stellar-Index/StellarIndex/internal/storage/timescale"
)

// fxPolicyReader reads fx_source_policy, which labels the daily primary's FX legs; *timescale.Store satisfies it.
type fxPolicyReader interface {
	FXSourcePolicies(ctx context.Context) ([]domain.FXSourcePolicy, error)
}

// fx_source_policy values the wire carries (migration 0245).
const (
	fxRateKindReference  = "reference"
	fxRateKindPeg        = "peg"
	fxRateKindDual       = "official_dual_rate"
	fxConfidenceDisputed = "disputed"
	fxPolicyWithhold     = "withhold"
)

// fxBasis is what a daily-primary FX leg rests on: its value date and its fx_source_policy rate kind and confidence.
type fxBasis struct {
	valueDate        time.Time
	kind, confidence string
}

// fxLeg is one ticker's bound fixing; basis is set exactly when the daily primary's read policy is in force.
type fxLeg struct {
	timescale.FXFixingBinding
	basis *fxBasis
}

// policyBasis labels b with the policy row governing ticker on b's value date (its bar's UTC start day). ok=false when no row
// governs it or the row withholds the ticker: such a leg is withheld, never served unlabelled or at a stand-in rate.
func policyBasis(rows []domain.FXSourcePolicy, ticker string, b timescale.FXFixingBinding) (fxBasis, bool) {
	day := b.BarStart.UTC().Truncate(24 * time.Hour)
	var gov *domain.FXSourcePolicy
	for i := range rows {
		r := &rows[i]
		if r.Ticker != ticker || r.EffectiveFrom.After(day) {
			continue
		}
		if gov == nil || r.EffectiveFrom.After(gov.EffectiveFrom) {
			gov = r
		}
	}
	if gov == nil || gov.Kind == fxPolicyWithhold || gov.RateKind == "" || gov.Confidence == "" {
		return fxBasis{}, false
	}
	return fxBasis{valueDate: day, kind: gov.RateKind, confidence: gov.Confidence}, true
}

// fxKindRank orders rate kinds from the most to the least exact; a cross takes its legs' least exact kind.
var fxKindRank = map[string]int{fxRateKindPeg: 0, fxRateKindReference: 1, fxRateKindDual: 2}

// mergeBasis is the basis of a cross over two labelled legs: the older value date, the less exact kind, and disputed when either
// leg is. A nil side is the other.
func mergeBasis(a, b *fxBasis) *fxBasis {
	if a == nil {
		return b
	}
	if b == nil {
		return a
	}
	out := *a
	if b.valueDate.Before(out.valueDate) {
		out.valueDate = b.valueDate
	}
	if fxKindRank[b.kind] > fxKindRank[out.kind] {
		out.kind = b.kind
	}
	if b.confidence == fxConfidenceDisputed {
		out.confidence = fxConfidenceDisputed
	}
	return &out
}

// stamp writes basis onto a served snapshot; a nil basis (the hourly-vendor rule) leaves the snapshot as it was.
func (b *fxBasis) stamp(out *PriceSnapshot) {
	if b == nil {
		return
	}
	out.FXValueDate, out.FXRateKind, out.FXConfidence = b.valueDate.Format(time.DateOnly), b.kind, b.confidence
}

// legPolicies reports whether p, the request's read policy, is the daily primary's and, when it is, the fx_source_policy rows.
// The rows are read once and kept: policy changes only by migration, which a restart follows.
func (c *fxFixingCache) legPolicies(ctx context.Context, p timescale.FXReadPolicy) (bool, []domain.FXSourcePolicy, error) {
	if !p.Active() {
		return false, nil, nil
	}
	c.mu.Lock()
	rows, loaded := c.sourcePolicies, c.sourcePoliciesLoaded
	c.mu.Unlock()
	if loaded {
		return true, rows, nil
	}
	r, ok := c.reader.(fxPolicyReader)
	if !ok {
		return true, nil, nil
	}
	rows, err := r.FXSourcePolicies(ctx)
	if err != nil {
		return true, nil, err
	}
	c.mu.Lock()
	c.sourcePolicies, c.sourcePoliciesLoaded = rows, true
	c.mu.Unlock()
	return true, rows, nil
}
