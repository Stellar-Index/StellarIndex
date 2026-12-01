package forex

import (
	"errors"
	"fmt"
	"math/big"
	"sort"
	"strings"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/domain"
)

// Policy kinds, as fx_source_policy.kind (migration 0245).
const (
	PolicyBlend    = "blend"
	PolicyPeg      = "peg"
	PolicyProvider = "provider"
	PolicyWithhold = "withhold"
)

// Source labels the daily primary stamps on what it writes.
const (
	FrankfurterSource = "frankfurter"
	PegSource         = "fx-peg"
)

// SourcePolicy is one fx_source_policy row: how a ticker's daily reference rate is resolved.
//
// A peg row's level was seeded only where its cited providers publish it: a provider matches a peg when the peg, rounded to the
// precision that provider publishes, equals the provider's figure (CBO's 0.3845 for 1/2.6008 OMR per USD).
type SourcePolicy domain.FXSourcePolicy

// PoliciesFromRows converts stored fx_source_policy rows.
func PoliciesFromRows(rows []domain.FXSourcePolicy) []SourcePolicy {
	out := make([]SourcePolicy, len(rows))
	for i, r := range rows {
		out[i] = SourcePolicy(r)
	}
	return out
}

// PolicyAt returns the row governing each ticker at t: the greatest EffectiveFrom at or before t.
func PolicyAt(rows []SourcePolicy, t time.Time) map[string]SourcePolicy {
	out := map[string]SourcePolicy{}
	for _, p := range rows {
		if p.EffectiveFrom.After(t) {
			continue
		}
		if cur, ok := out[p.Ticker]; !ok || p.EffectiveFrom.After(cur.EffectiveFrom) {
			out[p.Ticker] = p
		}
	}
	return out
}

// Validate refuses a row the resolver must never act on; the table's CHECKs say the same, this guards a hand-built row.
func (p SourcePolicy) Validate() error {
	if strings.TrimSpace(p.Citation) == "" {
		return fmt.Errorf("fx policy %s: no citation", p.Ticker)
	}
	switch p.Kind {
	case PolicyBlend, PolicyWithhold:
		return nil
	case PolicyProvider:
		if p.ProviderKey == "" {
			return fmt.Errorf("fx policy %s: provider row without a provider key", p.Ticker)
		}
		return nil
	case PolicyPeg:
		if _, err := p.PegRate(); err != nil {
			return err
		}
		return nil
	}
	return fmt.Errorf("fx policy %s: unknown kind %q", p.Ticker, p.Kind)
}

// PegRate is the exact peg: units of Ticker per 1 unit of PegAnchor.
func (p SourcePolicy) PegRate() (*big.Rat, error) {
	t, okT := new(big.Rat).SetString(p.PegTickerUnits)
	a, okA := new(big.Rat).SetString(p.PegAnchorUnits)
	if p.PegAnchor == "" || !okT || !okA || t.Sign() <= 0 || a.Sign() <= 0 {
		return nil, fmt.Errorf("fx policy %s: peg needs an anchor and two positive unit counts", p.Ticker)
	}
	return t.Quo(t, a), nil
}

// Cells is one value date's observed rates, units per 1 USD as decimal text: the blend by ticker and each provider's series.
type Cells struct {
	Blend    map[string]string
	Provider map[string]map[string]string // provider key → ticker → rate
}

// Resolved is a ticker's rate for one value date under its policy.
type Resolved struct {
	Ticker   string
	Rate     *big.Rat
	Text     string // the upstream decimal text when Rate is one observed cell, kept byte for byte
	Source   string
	Provider string
	Policy   SourcePolicy
	// ValueDate is the value date (YYYY-MM-DD) of the cells the rate came from, set by the daily provider.
	ValueDate string
}

// errWithheld marks a ticker the policy or the evidence leaves without a rate.
var errWithheld = errors.New("fx policy: withheld")

// Resolve applies p to a day's cells. anchor resolves a peg's anchor currency for the same day (USD needs none). A withheld
// ticker returns [errWithheld].
func Resolve(p SourcePolicy, day Cells, anchor func(ticker string) (Resolved, error)) (Resolved, error) {
	if err := p.Validate(); err != nil {
		return Resolved{}, err
	}
	out := Resolved{Ticker: p.Ticker, Policy: p}
	switch p.Kind {
	case PolicyBlend:
		out.Source = FrankfurterSource
		return withRate(out, day.Blend[p.Ticker])
	case PolicyProvider:
		out.Source, out.Provider = FrankfurterSource, p.ProviderKey
		return withRate(out, day.Provider[p.ProviderKey][p.Ticker])
	case PolicyPeg:
		peg, _ := p.PegRate()
		out.Source = PegSource
		out.Rate = peg
		if p.PegAnchor == "USD" {
			return out, nil
		}
		a, err := anchor(p.PegAnchor)
		if err != nil {
			return Resolved{}, err
		}
		out.Rate = new(big.Rat).Mul(peg, a.Rate)
		// The anchor's provider: the row follows its publication schedule, so its staleness follows that publisher's calendar.
		out.Source, out.Provider = a.Source+"+"+PegSource, a.Provider
		return out, nil
	}
	return Resolved{}, errWithheld
}

func withRate(r Resolved, text string) (Resolved, error) {
	v, ok := new(big.Rat).SetString(text)
	if text == "" || !ok || v.Sign() <= 0 {
		return Resolved{}, errWithheld
	}
	r.Rate, r.Text = v, text
	return r, nil
}

// RateString is the rate as NUMERIC text: the observed text when there is one, else [RateText].
func (r Resolved) RateString() string {
	if r.Text != "" {
		return r.Text
	}
	return RateText(r.Rate)
}

// Peg witness thresholds: the home central bank must stay within 1% (two value dates running), the median of three or more other
// witnesses within 2%; beyond [pegWitnessWarn] the deviation is reported but the row is still written.
var (
	pegHomeLimit   = big.NewRat(1, 100)
	pegMedianLimit = big.NewRat(2, 100)
	pegWitnessWarn = big.NewRat(5, 1000)
)

// PegMedianLimit is the witnesses' median limit (2%), a copy.
func PegMedianLimit() *big.Rat { return new(big.Rat).Set(pegMedianLimit) }

// PegWitnessCheck judges a peg against its witnesses for one value date. home is the home central bank's last two observations
// (oldest first; empty without one); others is each other witness's observation. departed means no peg row may be written, so the
// binding ages out to withheld instead of smoothing over a break; warn means some witness is past 0.5%.
func PegWitnessCheck(peg *big.Rat, home []string, others []string) (departed, warn bool) {
	homeOff := 0
	for _, h := range home {
		d := relDev(h, peg)
		if d == nil {
			continue
		}
		warn = warn || d.Cmp(pegWitnessWarn) > 0
		if d.Cmp(pegHomeLimit) > 0 {
			homeOff++
		}
	}
	if len(home) >= 2 && homeOff == len(home) {
		departed = true
	}
	var vals []*big.Rat
	for _, o := range others {
		if v, ok := new(big.Rat).SetString(o); ok && v.Sign() > 0 {
			vals = append(vals, v)
			if d := relDev(o, peg); d != nil && d.Cmp(pegWitnessWarn) > 0 {
				warn = true
			}
		}
	}
	if len(vals) >= 3 {
		sort.Slice(vals, func(i, j int) bool { return vals[i].Cmp(vals[j]) < 0 })
		if d := relDev(medianRat(vals).RatString(), peg); d != nil && d.Cmp(pegMedianLimit) > 0 {
			departed = true
		}
	}
	return departed, warn
}

// PegWitnessed reports whether the witnesses are enough for [PegWitnessCheck] to refute a peg: two home observations, or three
// others.
func PegWitnessed(home, others []string) bool {
	count := func(vs []string) int {
		n := 0
		for _, v := range vs {
			if x, ok := new(big.Rat).SetString(v); ok && x.Sign() > 0 {
				n++
			}
		}
		return n
	}
	return count(home) >= 2 || count(others) >= 3
}

// relDev is |v − ref| ÷ ref, nil when v is not a positive decimal.
func relDev(v string, ref *big.Rat) *big.Rat {
	x, ok := new(big.Rat).SetString(v)
	if !ok || x.Sign() <= 0 {
		return nil
	}
	d := new(big.Rat).Sub(x, ref)
	return d.Abs(d).Quo(d, ref)
}

// RateText renders an exact rate as NUMERIC text: every digit when the decimal expansion terminates, else 12 decimal places.
func RateText(r *big.Rat) string {
	den := new(big.Int).Set(r.Denom())
	scale := 0
	for _, f := range []int64{2, 5} {
		n := 0
		for new(big.Int).Mod(den, big.NewInt(f)).Sign() == 0 {
			den.Quo(den, big.NewInt(f))
			n++
		}
		scale = max(scale, n)
	}
	if den.Cmp(big.NewInt(1)) != 0 || scale > 30 {
		return r.FloatString(12)
	}
	return r.FloatString(scale)
}
