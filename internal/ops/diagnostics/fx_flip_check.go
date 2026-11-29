package diagnostics

import (
	"context"
	"flag"
	"fmt"
	"io"
	"math/big"
	"os"
	"sort"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/config"
	"github.com/Stellar-Index/StellarIndex/internal/domain"
	"github.com/Stellar-Index/StellarIndex/internal/ops/opsutil"
	"github.com/Stellar-Index/StellarIndex/internal/sources/external/forex"
	"github.com/Stellar-Index/StellarIndex/internal/sources/external/frankfurter"
	"github.com/Stellar-Index/StellarIndex/internal/storage/timescale"
)

// fxFlipMinSchema is the first schema with every table the daily primary reads and writes.
const fxFlipMinSchema = 248

// fxFlipMaxDeviation is how far a resolved daily rate may sit from the newest stored one before the check fails; a
// disputed or dual-rate ticker is reported but never fails it.
var fxFlipMaxDeviation = big.NewRat(5, 100)

// fxFlipCheck reports whether this deployment can switch forex.primary to frankfurter: schema, policy coverage of every
// stored ticker, a live resolve of every policy ticker, agreement with the stored rates, and the ECB entries against ECB's
// own EUR base. Reads only; five upstream requests.
func fxFlipCheck(args []string) error {
	fs := flag.NewFlagSet("fx-flip-check", flag.ContinueOnError)
	cfgPath := fs.String("config", "", "Path to TOML config file (required)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *cfgPath == "" {
		return fmt.Errorf("-config is required")
	}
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
	problems, err := fxFlipProblems(ctx, store, frankfurter.NewV2(), os.Stdout, time.Now())
	if err != nil {
		return err
	}
	for _, p := range problems {
		_, _ = fmt.Fprintln(os.Stdout, "FAIL", p)
	}
	if len(problems) > 0 {
		return fmt.Errorf("%d problem(s); keep forex.primary = %q", len(problems), config.ForexPrimaryMassive)
	}
	_, err = fmt.Fprintln(os.Stdout, "OK: forex.primary = \"frankfurter\" can be set")
	return err
}

type fxFlipStore interface {
	SchemaMigrationVersion(ctx context.Context) (uint, bool, error)
	FXSourcePolicies(ctx context.Context) ([]domain.FXSourcePolicy, error)
	LatestFXQuotes(ctx context.Context, since time.Time) ([]timescale.FXQuote, error)
}

func fxFlipProblems(ctx context.Context, store fxFlipStore, v2 *frankfurter.V2, out io.Writer, now time.Time) ([]string, error) {
	var problems []string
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
	stored, err := store.LatestFXQuotes(ctx, now.AddDate(0, 0, -10))
	if err != nil {
		return nil, err
	}
	for _, q := range stored {
		if _, ok := current[q.Ticker]; !ok {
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
	problems = append(problems, fxFlipDeviations(out, resolved, stored)...)
	return append(problems, fxFlipECB(ctx, v2, now, current)...), nil
}

// fxFlipDeviations prints each resolved rate beside the newest stored one and fails a normal reference rate past
// [fxFlipMaxDeviation].
func fxFlipDeviations(out io.Writer, resolved map[string]forex.Resolved, stored []timescale.FXQuote) []string {
	var problems []string
	sort.Slice(stored, func(i, j int) bool { return stored[i].Ticker < stored[j].Ticker })
	for _, q := range stored {
		r, ok := resolved[q.Ticker]
		old, okOld := new(big.Rat).SetString(q.RateUSDText)
		if !ok || !okOld || old.Sign() <= 0 {
			continue
		}
		dev := new(big.Rat).Sub(r.Rate, old)
		dev.Abs(dev).Quo(dev, old)
		_, _ = fmt.Fprintf(out, "%s\t%s\t%s\t%s\t%s%%\n", q.Ticker, q.RateUSDText, r.RateString(), r.Source, new(big.Rat).Mul(dev, big.NewRat(100, 1)).FloatString(3))
		if dev.Cmp(fxFlipMaxDeviation) > 0 && r.Policy.Confidence != "disputed" && r.Policy.RateKind != "official_dual_rate" {
			problems = append(problems, fmt.Sprintf("%s resolves to %s, %s%% from the stored %s", q.Ticker, r.RateString(), dev.FloatString(4), q.RateUSDText))
		}
	}
	return problems
}

// fxFlipECB cross-checks the blend's ECB entries against ECB's EUR base within [forex.ECBRebaseTolerance].
func fxFlipECB(ctx context.Context, v2 *frankfurter.V2, now time.Time, current map[string]forex.SourcePolicy) []string {
	var quotes []string
	for t, p := range current {
		if p.Kind == forex.PolicyProvider && p.ProviderKey == "ECB" && len(quotes) < 5 {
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
