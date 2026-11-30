package diagnostics

import (
	"bytes"
	"math/big"
	"strings"
	"testing"

	"github.com/Stellar-Index/StellarIndex/internal/sources/external"
	"github.com/Stellar-Index/StellarIndex/internal/sources/external/forex"
)

// TestFXFlipRegistry_FailsWhileADailySourceIsNotFX: the check names every daily source the registry does not class as FX, and
// on this binary, whose registry holds none of them, it fails.
func TestFXFlipRegistry_FailsWhileADailySourceIsNotFX(t *testing.T) {
	t.Parallel()
	if got := fxFlipRegistry(func(string) bool { return true }); got != nil {
		t.Errorf("all registered: %v, want no problem", got)
	}
	got := fxFlipRegistry(external.IsFXSource)
	if len(got) != 1 {
		t.Fatalf("this binary: %v, want one problem", got)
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
		fails  bool
	}{
		{"normal within 5%", blend, "GBP", 499, false},
		{"normal past 5%", blend, "GBP", -501, true},
		{"listed within its gap plus margin", disputed, "DOP", 1399, false},
		{"listed past its gap plus margin", disputed, "DOP", -1401, true},
		{"listed normal ticker", blend, "SCR", 1500, false},
		{"unlisted dual rate under gross", dual, "XYZ", 4900, false},
		{"unlisted dual rate gross", dual, "XYZ", 5100, true},
		{"listed gross", disputed, "MUR", -5100, true},
		{"ECB judged elsewhere", ecb, "EUR", 900, false},
		{"peg judged by witnesses", peg, "SAR", 900, false},
	}
	for _, c := range cases {
		got := fxFlipJudge(c.p, c.ticker, big.NewRat(c.gapPct, 10000))
		if (got != "") != c.fails {
			t.Errorf("%s: fxFlipJudge = %q, want failing=%v", c.name, got, c.fails)
		}
	}
}

func TestFXFlipJudge_ExpectedDirection(t *testing.T) {
	saved := fxFlipExpected["CDF"]
	fxFlipExpected["CDF"] = struct{ gapPct, direction int64 }{2, 1}
	defer func() { fxFlipExpected["CDF"] = saved }()
	p := forex.SourcePolicy{Kind: forex.PolicyProvider, ProviderKey: "BCCCD", Confidence: "disputed"}
	if got := fxFlipJudge(p, "CDF", big.NewRat(-3, 100)); got != "opposite its expected direction" {
		t.Errorf("-3%% against an expected +2%% = %q", got)
	}
	if got := fxFlipJudge(p, "CDF", big.NewRat(-1, 100)); got != "" {
		t.Errorf("-1%% within the margin = %q", got)
	}
}

type fakeWitnesses map[string]*big.Rat

func (f fakeWitnesses) PegWitnessDeviation(t string, _ *big.Rat) (*big.Rat, bool) {
	d, ok := f[t]
	return d, ok
}
func (f fakeWitnesses) UnwitnessedPegs() []string { return []string{"KYD"} }

func TestFXFlipPegs_WitnessPastHalfAPercent(t *testing.T) {
	t.Parallel()
	pegged := forex.Resolved{Rate: big.NewRat(375, 100), Policy: forex.SourcePolicy{Kind: forex.PolicyPeg}}
	resolved := map[string]forex.Resolved{"SAR": pegged, "AED": pegged, "KYD": pegged}
	var out bytes.Buffer
	problems := fxFlipPegs(&out, fakeWitnesses{"SAR": big.NewRat(6, 1000), "AED": big.NewRat(4, 1000)}, resolved)
	if len(problems) != 1 || !strings.Contains(problems[0], "SAR") || !strings.Contains(problems[0], "0.600%") {
		t.Errorf("problems = %q, want SAR only, its deviation in percent", problems)
	}
	if !strings.Contains(out.String(), "UNWITNESSED\tKYD") {
		t.Errorf("output %q does not list the unwitnessed KYD", out.String())
	}
}

// TestFXFlipExpected_NeutralAndBounded: every listed gap is a positive percent under the gross-error bound, with a direction in
// {-1, 0, 1}.
func TestFXFlipExpected_NeutralAndBounded(t *testing.T) {
	t.Parallel()
	for ticker, e := range fxFlipExpected {
		if len(ticker) != 3 || e.gapPct <= 0 || e.gapPct >= 50 || e.direction < -1 || e.direction > 1 {
			t.Errorf("%s: %+v", ticker, e)
		}
	}
}
