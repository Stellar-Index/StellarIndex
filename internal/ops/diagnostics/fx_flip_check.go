package diagnostics

import (
	"context"
	"flag"
	"fmt"
	"io"
	"math/big"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/config"
	"github.com/Stellar-Index/StellarIndex/internal/domain"
	"github.com/Stellar-Index/StellarIndex/internal/ops/opsutil"
	"github.com/Stellar-Index/StellarIndex/internal/sources/external"
	"github.com/Stellar-Index/StellarIndex/internal/sources/external/forex"
	"github.com/Stellar-Index/StellarIndex/internal/sources/external/frankfurter"
	"github.com/Stellar-Index/StellarIndex/internal/storage/timescale"
)

// fxFlipMinSchema is the first schema with every table the daily primary reads and writes.
const fxFlipMinSchema = 248

// Flip thresholds. A normal ticker fails past fxFlipMaxDeviation from its newest stored rate; one in [fxFlipExpected] past its
// expected gap plus fxFlipExpectedMargin; one in [fxFlipReview] unless accepted; a disputed or dual-rate ticker not listed only
// past fxFlipGrossError. A peg fails when its witnesses departed by the production rule (forex.PegWitnessCheck); the ECB
// tickers are checked against ECB's EUR base instead (forex.ECBRebaseTolerance).
var (
	fxFlipMaxDeviation   = big.NewRat(5, 100)
	fxFlipExpectedMargin = big.NewRat(2, 100)
	fxFlipGrossError     = big.NewRat(50, 100)
)

// fxFlipWitnesses is the daily provider's peg witness view.
type fxFlipWitnesses interface {
	PegWitnessVerdict(ticker string, rate *big.Rat) (departed, warn bool, obs []forex.PegWitnessObs)
	UnwitnessedPegs() []string
}

// fxFlipBase is the currency rates are quoted against; the forex worker stores it at 1 and no policy covers it.
const fxFlipBase = "USD"

// fxFlipCheck reports whether this deployment can switch forex.primary to frankfurter: the daily sources in the FX registry,
// schema, policy coverage of every stored ticker, a live resolve of every policy ticker, agreement with the stored rates, and
// the ECB entries against ECB's own EUR base. Reads only; five upstream requests.
func fxFlipCheck(args []string) error {
	fs := flag.NewFlagSet("fx-flip-check", flag.ContinueOnError)
	cfgPath := fs.String("config", "", "Path to TOML config file (required)")
	review := fs.String("accept-review", "", "Comma-separated review tickers (DOP, MUR, SCR) or pegs whose printed deviation from the stored rate was checked and accepted")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *cfgPath == "" {
		return fmt.Errorf("-config is required")
	}
	accept := fxFlipAccept(*review)
	cfg, err := config.LoadWithEnv(*cfgPath)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	store, err := opsutil.OpenFXStore(ctx, cfg)
	if err != nil {
		return err
	}
	defer func() { _ = store.Close() }()
	now := time.Now()
	problems, err := fxFlipProblems(ctx, store, frankfurter.NewV2(), os.Stdout, now, accept)
	if err != nil {
		return err
	}
	problems = append(fxFlipConfig(os.Stdout, cfg.Forex, now), problems...)
	for _, p := range problems {
		_, _ = fmt.Fprintln(os.Stdout, "FAIL", p)
	}
	if len(problems) > 0 {
		return fmt.Errorf("%d problem(s); keep forex.primary = %q", len(problems), config.ForexPrimaryMassive)
	}
	_, err = fmt.Fprintln(os.Stdout, "OK: the daily primary can take effect at forex.switch_at")
	return err
}

// fxFlipConfig refuses a config that would not switch, or whose switch instant has passed (each host would then switch when it
// restarts, not together). It prints the instant so every host's run can be compared.
func fxFlipConfig(out io.Writer, c config.ForexConfig, now time.Time) []string {
	if c.Primary != config.ForexPrimaryFrankfurter {
		return []string{fmt.Sprintf("forex.primary = %q, want %q", c.Primary, config.ForexPrimaryFrankfurter)}
	}
	at, err := c.SwitchTime()
	if err != nil {
		return []string{err.Error()}
	}
	_, _ = fmt.Fprintf(out, "forex.switch_at = %s\n", at.Format(time.RFC3339))
	if !at.After(now) {
		return []string{"forex.switch_at " + at.Format(time.RFC3339) + " is not in the future"}
	}
	return nil
}

type fxFlipStore interface {
	SchemaMigrationVersion(ctx context.Context) (uint, bool, error)
	FXSourcePolicies(ctx context.Context) ([]domain.FXSourcePolicy, error)
	LatestFXQuotes(ctx context.Context, since time.Time) ([]timescale.FXQuote, error)
}

func fxFlipProblems(ctx context.Context, store fxFlipStore, v2 *frankfurter.V2, out io.Writer, now time.Time, accept map[string]bool) ([]string, error) {
	problems := fxFlipRegistry(external.IsFXSource)
	if v, dirty, err := store.SchemaMigrationVersion(ctx); err != nil || dirty || v < fxFlipMinSchema {
		problems = append(problems, fmt.Sprintf("schema %d (dirty=%v, err=%v), want >= %d", v, dirty, err, fxFlipMinSchema))
		return problems, nil
	}
	rows, err := store.FXSourcePolicies(ctx)
	if err != nil {
		return nil, err
	}
	policies := forex.PoliciesFromRows(rows)
	current := forex.PolicyAt(policies, now)
	if err := fxFlipAcceptable(accept, current); err != nil {
		return nil, err
	}
	stored, err := store.LatestFXQuotes(ctx, now.AddDate(0, 0, -10))
	if err != nil {
		return nil, err
	}
	for _, q := range stored {
		if _, ok := current[q.Ticker]; !ok && q.Ticker != fxFlipBase {
			problems = append(problems, "stored ticker "+q.Ticker+" has no fx_source_policy row")
		}
	}
	p, err := forex.NewFrankfurterProvider(forex.FrankfurterOptions{V2: v2, Policies: policies})
	if err != nil {
		return append(problems, err.Error()), nil
	}
	resolved, unresolved, err := p.LatestResolved(ctx)
	if err != nil {
		return nil, err
	}
	for _, t := range unresolved {
		problems = append(problems, "policy ticker "+t+" did not resolve")
	}
	problems = append(problems, fxFlipDeviations(out, resolved, stored, accept)...)
	problems = append(problems, fxFlipPegs(out, p, resolved)...)
	return append(problems, fxFlipECB(ctx, v2, now, current)...), nil
}

// fxFlipRegistry names the daily primary's sources the binary's registry does not class as FX: the snap guard refuses a live
// FX snap from any of them, so switching on this binary would serve no daily rate.
func fxFlipRegistry(isFX func(string) bool) []string {
	var missing []string
	for _, src := range []string{forex.FrankfurterSource, forex.HistoricalSource, forex.PegSource} {
		if !isFX(src) {
			missing = append(missing, src)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	return []string{"the FX source registry lacks " + strings.Join(missing, ", ") + ": this binary refuses every live FX snap from them"}
}

func pct(r *big.Rat) string { return new(big.Rat).Mul(r, big.NewRat(100, 1)).FloatString(3) + "%" }

// fxFlipDeviations prints each resolved rate beside the newest stored one and judges the gap by the ticker's threshold; pegs and
// ECB tickers are printed only, since they are judged against their witnesses and ECB's own base.
func fxFlipDeviations(out io.Writer, resolved map[string]forex.Resolved, stored []timescale.FXQuote, accept map[string]bool) []string {
	var problems []string
	sort.Slice(stored, func(i, j int) bool { return stored[i].Ticker < stored[j].Ticker })
	for _, q := range stored {
		r, ok := resolved[q.Ticker]
		old, okOld := new(big.Rat).SetString(q.RateUSDText)
		if !ok || !okOld || old.Sign() <= 0 {
			continue
		}
		signed := new(big.Rat).Sub(r.Rate, old)
		signed.Quo(signed, old)
		_, _ = fmt.Fprintf(out, "%s\t%s\t%s\t%s\t%s\n", q.Ticker, q.RateUSDText, r.RateString(), r.Source, pct(signed))
		if why := fxFlipJudge(r.Policy, q.Ticker, signed, accept[q.Ticker]); why != "" {
			problems = append(problems, fmt.Sprintf("%s resolves to %s, %s from the stored %s (%s)", q.Ticker, r.RateString(), pct(signed), q.RateUSDText, why))
		}
	}
	return problems
}

// fxFlipJudge is "" when a signed relative gap (resolved − stored) ÷ stored is within the ticker's threshold, else the rule it
// broke. A review ticker passes only when accepted, and never past the gross-error bound.
func fxFlipJudge(p forex.SourcePolicy, ticker string, signed *big.Rat, accepted bool) string {
	dev := new(big.Rat).Abs(signed)
	if p.Kind == forex.PolicyPeg {
		// Thin witnesses cannot refute a wrong constant; the stored vendor rate still can.
		if dev.Cmp(fxFlipMaxDeviation) > 0 && !accepted {
			return "peg constant past 5% from the stored rate; check it, then pass -accept-review " + ticker
		}
		return ""
	}
	if p.Kind == forex.PolicyProvider && p.ProviderKey == "ECB" {
		return ""
	}
	if dev.Cmp(fxFlipGrossError) > 0 {
		return "gross error"
	}
	if gap, ok := fxFlipReview[ticker]; ok {
		if accepted {
			return ""
		}
		return fmt.Sprintf("REVIEW: up to about %d%% (worst daily gap in the reference month); check it, then pass -accept-review %s", gap, ticker)
	}
	if gap, ok := fxFlipExpected[ticker]; ok {
		if dev.Cmp(new(big.Rat).Add(big.NewRat(gap, 100), fxFlipExpectedMargin)) > 0 {
			return "past its expected deviation"
		}
		return ""
	}
	if p.Confidence == "disputed" || p.RateKind == "official_dual_rate" {
		return ""
	}
	if dev.Cmp(fxFlipMaxDeviation) > 0 {
		return "past 5%"
	}
	return ""
}

// fxFlipPegs fails a peg whose witnesses departed by the production rule, prints one only warned about with every witness's
// date and deviation, and notes the pegs too thinly witnessed to judge (which cannot depart).
func fxFlipPegs(out io.Writer, w fxFlipWitnesses, resolved map[string]forex.Resolved) []string {
	var problems []string
	tickers := make([]string, 0, len(resolved))
	for t, r := range resolved {
		if r.Policy.Kind == forex.PolicyPeg {
			tickers = append(tickers, t)
		}
	}
	sort.Strings(tickers)
	for _, t := range tickers {
		r := resolved[t]
		departed, warn, obs := w.PegWitnessVerdict(t, r.Rate)
		switch {
		case departed:
			problems = append(problems, fmt.Sprintf("peg %s %s: its witnesses departed: %s", t, r.RateString(), fxFlipWitnessList(obs, r.Rate)))
		case fxFlipWitnessPast(obs, r.Rate, forex.PegMedianLimit()):
			problems = append(problems, fmt.Sprintf("peg %s %s: a witness is past %s: %s", t, r.RateString(), pct(forex.PegMedianLimit()), fxFlipWitnessList(obs, r.Rate)))
		case warn:
			_, _ = fmt.Fprintf(out, "PEG-WARN\t%s\t%s\t%s\n", t, r.RateString(), fxFlipWitnessList(obs, r.Rate))
		}
	}
	unwitnessed := w.UnwitnessedPegs()
	sort.Strings(unwitnessed)
	for _, t := range unwitnessed {
		_, _ = fmt.Fprintf(out, "UNWITNESSED\t%s\ttoo few witnesses to refute the peg\n", t)
	}
	return problems
}

// fxFlipWitnessDev is |witness − peg| ÷ peg; nil when the witness rate is not a decimal.
func fxFlipWitnessDev(o forex.PegWitnessObs, peg *big.Rat) *big.Rat {
	v, ok := new(big.Rat).SetString(o.Rate)
	if !ok {
		return nil
	}
	d := v.Sub(v, peg)
	return d.Abs(d).Quo(d, peg)
}

// fxFlipWitnessPast reports whether any single witness, home or other, is past limit from peg: a constant mistyped where the
// witnesses are too few for the production rule to refute it.
func fxFlipWitnessPast(obs []forex.PegWitnessObs, peg, limit *big.Rat) bool {
	for _, o := range obs {
		if d := fxFlipWitnessDev(o, peg); d != nil && d.Cmp(limit) > 0 {
			return true
		}
	}
	return false
}

// fxFlipWitnessList is each observation as "witness as-of rate (deviation from peg)".
func fxFlipWitnessList(obs []forex.PegWitnessObs, peg *big.Rat) string {
	parts := make([]string, 0, len(obs))
	for _, o := range obs {
		dev := "?"
		if d := fxFlipWitnessDev(o, peg); d != nil {
			dev = pct(d)
		}
		parts = append(parts, fmt.Sprintf("%s %s %s (%s)", o.Witness, o.AsOf, o.Rate, dev))
	}
	return strings.Join(parts, ", ")
}

// fxFlipECB cross-checks every ECB ticker in the blend against ECB's EUR base within [forex.ECBRebaseTolerance].
func fxFlipECB(ctx context.Context, v2 *frankfurter.V2, now time.Time, current map[string]forex.SourcePolicy) []string {
	var quotes []string
	for t, p := range current {
		if p.Kind == forex.PolicyProvider && p.ProviderKey == "ECB" {
			quotes = append(quotes, t)
		}
	}
	sort.Strings(quotes)
	today := now.UTC().Truncate(24 * time.Hour)
	q := frankfurter.RangeQuery{From: today.AddDate(0, 0, -10), To: today, Quotes: quotes, Providers: true}
	time.Sleep(time.Second) // the provider spaces its own requests a second apart; keep that here
	blend, err := v2.Rates(ctx, q)
	if err != nil {
		return []string{"ECB cross-check: " + err.Error()}
	}
	time.Sleep(time.Second)
	ecb, err := v2.ProviderRates(ctx, "ECB", frankfurter.RangeQuery{From: q.From, To: q.To, Base: "EUR"})
	if err != nil {
		return []string{"ECB cross-check: " + err.Error()}
	}
	checked, off := forex.ECBCrossCheck(blend, ecb)
	if checked == 0 {
		return []string{"ECB cross-check compared nothing"}
	}
	return off
}
