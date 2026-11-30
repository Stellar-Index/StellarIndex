package diagnostics

import (
	"bytes"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/config"
	"github.com/Stellar-Index/StellarIndex/internal/sources/external"
	"github.com/Stellar-Index/StellarIndex/internal/sources/external/forex"
)

// TestFXFlipConfig_WantsAFutureSwitch: the check passes only a daily primary whose switch instant is still ahead, and prints it.
func TestFXFlipConfig_WantsAFutureSwitch(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)
	cases := []struct {
		cfg config.ForexConfig
		ok  bool
	}{
		{config.ForexConfig{Primary: config.ForexPrimaryFrankfurter, SwitchAt: "2026-12-07T00:00:00Z"}, true},
		{config.ForexConfig{Primary: config.ForexPrimaryFrankfurter, SwitchAt: "2026-12-03T00:00:00Z"}, false},
		{config.ForexConfig{Primary: config.ForexPrimaryFrankfurter}, false},
		{config.ForexConfig{Primary: config.ForexPrimaryMassive, SwitchAt: "2026-12-07T00:00:00Z"}, false},
	}
	for _, c := range cases {
		var out bytes.Buffer
		got := fxFlipConfig(&out, c.cfg, now)
		if (len(got) == 0) != c.ok {
			t.Errorf("%+v: problems %v, want ok=%v", c.cfg, got, c.ok)
		}
		if c.ok && !strings.Contains(out.String(), "forex.switch_at = 2026-12-07T00:00:00Z") {
			t.Errorf("%+v: output %q does not print the switch instant", c.cfg, out.String())
		}
	}
}

// TestFXFlipRegistry_FailsWhileADailySourceIsNotFX: the check names every daily source the registry does not class as FX; this
// binary's registry classes all of them.
func TestFXFlipRegistry_FailsWhileADailySourceIsNotFX(t *testing.T) {
	t.Parallel()
	if got := fxFlipRegistry(external.IsFXSource); got != nil {
		t.Errorf("this binary: %v, want no problem", got)
	}
	got := fxFlipRegistry(func(string) bool { return false })
	if len(got) != 1 {
		t.Fatalf("none registered: %v, want one problem", got)
	}
	for _, src := range []string{forex.FrankfurterSource, forex.HistoricalSource, forex.PegSource} {
		if !strings.Contains(got[0], src) {
			t.Errorf("problem %q does not name %s", got[0], src)
		}
	}
}

func TestFXFlipJudge_Thresholds(t *testing.T) {
	t.Parallel()
	blend := forex.SourcePolicy{Kind: forex.PolicyBlend, Confidence: "normal", RateKind: "reference"}
	disputed := forex.SourcePolicy{Kind: forex.PolicyBlend, Confidence: "disputed", RateKind: "reference"}
	dual := forex.SourcePolicy{Kind: forex.PolicyBlend, Confidence: "normal", RateKind: "official_dual_rate"}
	ecb := forex.SourcePolicy{Kind: forex.PolicyProvider, ProviderKey: "ECB"}
	peg := forex.SourcePolicy{Kind: forex.PolicyPeg}
	cases := []struct {
		name   string
		p      forex.SourcePolicy
		ticker string
		gapPct int64 // signed, in hundredths of a percent
		accept bool
		fails  bool
	}{
		{"normal within 5%", blend, "GBP", 499, false, false},
		{"normal past 5%", blend, "GBP", -501, false, true},
		{"listed within its gap plus margin", dual, "SDG", 999, false, false},
		{"listed past its gap plus margin", dual, "SDG", -1001, false, true},
		{"listed normal ticker past its margin", blend, "SOS", 1001, false, true},
		{"review ticker not accepted", disputed, "DOP", 100, false, true},
		{"review ticker accepted", disputed, "DOP", -1300, true, false},
		{"review ticker accepted, gross", blend, "MUR", -5100, true, true},
		{"accepting a listed ticker does not widen it", dual, "SDG", 1100, true, true},
		{"unlisted dual rate under gross", dual, "XYZ", 4900, false, false},
		{"unlisted dual rate gross", dual, "XYZ", 5100, false, true},
		{"ECB judged elsewhere", ecb, "EUR", 900, false, false},
		{"peg 2.6% from the stored rate (SVC)", peg, "SVC", 260, false, false},
		{"peg 4.5% from the stored rate (TMT)", peg, "TMT", -448, false, false},
		{"peg constant past 5% from the stored rate", peg, "SAR", -667, false, true},
		{"peg constant past 5% from the stored rate, accepted", peg, "SAR", -667, true, false},
	}
	for _, c := range cases {
		got := fxFlipJudge(c.p, c.ticker, big.NewRat(c.gapPct, 10000), c.accept)
		if (got != "") != c.fails {
			t.Errorf("%s: fxFlipJudge = %q, want failing=%v", c.name, got, c.fails)
		}
	}
	if got := fxFlipJudge(disputed, "DOP", big.NewRat(2, 100), false); !strings.Contains(got, "up to about 12% (worst daily gap in the reference month)") {
		t.Errorf("review message %q does not name the expected gap as an upper bound", got)
	}
}

// TestFXFlipAccept_OnlyReviewTickersAndPegs: -accept-review takes review tickers and pegs in any case and refuses any other
// name.
func TestFXFlipAccept_OnlyReviewTickersAndPegs(t *testing.T) {
	t.Parallel()
	current := map[string]forex.SourcePolicy{
		"SAR": {Kind: forex.PolicyPeg},
		"SDG": {Kind: forex.PolicyBlend, RateKind: "official_dual_rate"},
	}
	got := fxFlipAccept(" dop,SCR, sar ")
	if err := fxFlipAcceptable(got, current); err != nil || !got["DOP"] || !got["SCR"] || !got["SAR"] || len(got) != 3 {
		t.Errorf("accept = %v, %v; want DOP, SCR and the peg SAR", got, err)
	}
	if err := fxFlipAcceptable(fxFlipAccept("DOP,SDG"), current); err == nil || !strings.Contains(err.Error(), "SDG") {
		t.Errorf("accepting a listed, non-review ticker: err = %v, want it refused by name", err)
	}
}

// fakeWitnesses holds each peg's witness observations, judged by the production rule.
type fakeWitnesses map[string]struct{ home, others []forex.PegWitnessObs }

func (f fakeWitnesses) PegWitnessVerdict(t string, rate *big.Rat) (bool, bool, []forex.PegWitnessObs) {
	w := f[t]
	departed, warn := forex.PegWitnessCheck(rate, forex.PegWitnessRates(w.home), forex.PegWitnessRates(w.others))
	return departed, warn, append(append([]forex.PegWitnessObs(nil), w.home...), w.others...)
}

func (f fakeWitnesses) UnwitnessedPegs() []string {
	var out []string
	for t, w := range f {
		if !forex.PegWitnessed(forex.PegWitnessRates(w.home), forex.PegWitnessRates(w.others)) {
			out = append(out, t)
		}
	}
	return out
}

// TestFXFlipPegs_ProductionRule: a peg fails only when the production witness rule says it departed. One stray witness past
// 0.5% is printed with its date and deviation and passes; an unwitnessed peg is only noted.
func TestFXFlipPegs_ProductionRule(t *testing.T) {
	t.Parallel()
	pegged := forex.Resolved{Rate: big.NewRat(375, 100), Policy: forex.SourcePolicy{Kind: forex.PolicyPeg}}
	resolved := map[string]forex.Resolved{"SAR": pegged, "AED": pegged, "CVE": pegged}
	obs := func(w, asOf, rate string) forex.PegWitnessObs {
		return forex.PegWitnessObs{Witness: w, AsOf: asOf, Rate: rate}
	}
	w := fakeWitnesses{
		// the home central bank off by 2% on both of its last two dates: departed
		"SAR": {home: []forex.PegWitnessObs{obs("SAMA", "2026-11-26", "3.825"), obs("SAMA", "2026-11-27", "3.825")}},
		// fully witnessed, one stray witness 0.8% away: a warning
		"AED": {others: []forex.PegWitnessObs{obs("A", "2026-11-27", "3.75"), obs("B", "2026-11-27", "3.75"), obs("C", "2026-11-26", "3.78")}},
		// a single witness 0.8% away: too few to refute the peg
		"CVE": {others: []forex.PegWitnessObs{obs("BDL", "2026-11-25", "3.78")}},
	}
	var out bytes.Buffer
	problems := fxFlipPegs(&out, w, resolved)
	if len(problems) != 1 || !strings.Contains(problems[0], "SAR") || !strings.Contains(problems[0], "2.000%") {
		t.Errorf("problems = %q, want SAR only, with its witnesses' deviation in percent", problems)
	}
	if !strings.Contains(out.String(), "PEG-WARN\tAED") || !strings.Contains(out.String(), "C 2026-11-26 3.78 (0.800%)") {
		t.Errorf("output %q does not print AED's stray witness with its date and deviation", out.String())
	}
	if !strings.Contains(out.String(), "UNWITNESSED\tCVE") {
		t.Errorf("output %q does not note the unwitnessed CVE", out.String())
	}
}

// TestFXFlipPegs_WrongConstantThinWitnesses: a mistyped constant (SAR 3.575, not 3.75) with one home observation and two other
// witnesses cannot depart by the production rule, but any single witness past 2% fails it.
func TestFXFlipPegs_WrongConstantThinWitnesses(t *testing.T) {
	t.Parallel()
	resolved := map[string]forex.Resolved{"SAR": {Rate: big.NewRat(3575, 1000), Policy: forex.SourcePolicy{Kind: forex.PolicyPeg}}}
	at := func(w string) forex.PegWitnessObs {
		return forex.PegWitnessObs{Witness: w, AsOf: "2026-11-27", Rate: "3.75"}
	}
	w := fakeWitnesses{"SAR": {home: []forex.PegWitnessObs{at("SAMA")}, others: []forex.PegWitnessObs{at("IMF"), at("BIS")}}}
	var out bytes.Buffer
	problems := fxFlipPegs(&out, w, resolved)
	if len(problems) != 1 || !strings.Contains(problems[0], "SAR") || !strings.Contains(problems[0], "4.895%") {
		t.Errorf("problems = %q, want SAR failing on a witness 4.895%% away", problems)
	}
}

// TestFXFlipExpected_Capped: every listed gap plus the margin is at most 10%; every review gap is past that, under the
// gross-error bound; no ticker is in both.
func TestFXFlipExpected_Capped(t *testing.T) {
	t.Parallel()
	for ticker, gap := range fxFlipExpected {
		if limit := new(big.Rat).Add(big.NewRat(gap, 100), fxFlipExpectedMargin); len(ticker) != 3 || gap <= 0 || limit.Cmp(fxFlipExpectedCap) > 0 {
			t.Errorf("expected %s: gap %d%%, tolerance %s past the %s cap", ticker, gap, pct(limit), pct(fxFlipExpectedCap))
		}
	}
	for ticker, gap := range fxFlipReview {
		limit := new(big.Rat).Add(big.NewRat(gap, 100), fxFlipExpectedMargin)
		if _, dup := fxFlipExpected[ticker]; dup || limit.Cmp(fxFlipExpectedCap) <= 0 || big.NewRat(gap, 100).Cmp(fxFlipGrossError) >= 0 {
			t.Errorf("review %s: gap %d%% (listed as expected too: %v)", ticker, gap, dup)
		}
	}
}
