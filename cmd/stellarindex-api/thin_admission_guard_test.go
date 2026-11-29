package main

import (
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"sort"
	"testing"
	"time"

	"github.com/Stellar-Index/StellarIndex/cmd/stellarindex-api/internal/wiring"
	v1 "github.com/Stellar-Index/StellarIndex/internal/api/v1"
	"github.com/Stellar-Index/StellarIndex/internal/canonical"
	"github.com/Stellar-Index/StellarIndex/internal/pricingguard"
	"github.com/Stellar-Index/StellarIndex/internal/storage/timescale"
)

// thinAdmissionSites is where each admission symbol may be named, keyed
// "dir:func". The record releases a thin market only because the two
// gate chokepoints read it; a second reader is a second release rule.
var thinAdmissionSites = map[string]map[string]bool{
	"ThinAdmissionFrom": {
		wiringDir + ":PriceWithheld":                    true,
		v1ChokepointDir + ":withheldBy":                 true,
		v1ChokepointDir + ":readPriceWithAliasesServed": true,
		v1ChokepointDir + ":assetUSDWithheld":           true,
	},
	"WithThinAdmission": {
		v1ChokepointDir + ":resolvePriceServeThin":      true,
		v1ChokepointDir + ":readBatchRowThin":           true,
		v1ChokepointDir + ":handlePriceAt":              true,
		v1ChokepointDir + ":priceChangeCurrentThin":     true,
		v1ChokepointDir + ":priceChangeHorizonThin":     true,
		v1ChokepointDir + ":handleAssetGet":             true,
		v1ChokepointDir + ":thinDetailPricePass":        true,
		v1ChokepointDir + ":readPriceWithAliasesServed": true,
		// The raw-tier evidence probe: it never withholds, only reads the verdict.
		v1ChokepointDir + ":thinMarketMeasure": true,
	},
	"Merge":     {v1ChokepointDir + ":readPriceWithAliasesServed": true},
	"AdmitThin": {wiringDir + ":PriceWithheld": true},
	"Judge":     {wiringDir + ":PriceWithheld": true},
	"Fold":      {v1ChokepointDir + ":withheldBy": true},
	// The context key is private to its file; any other reader bypasses
	// the nil-safe accessors.
	"thinAdmissionKey": {},
}

// thinAdmissionHome is the record's own file, where every symbol is free.
var thinAdmissionHome = filepath.Join(v1ChokepointDir, "thin_admission.go")

func ruleThinAdmissionIsReadOnlyAtTheChokepoint(t *testing.T) {
	fset := token.NewFileSet()
	files := readerSeamFiles(t)
	files = append(files, apiSourceFiles(t, apiTreeDir)...)
	seen := map[string]bool{}
	for _, sf := range files {
		if filepath.Clean(sf.path) == filepath.Clean(thinAdmissionHome) {
			continue
		}
		f, err := parser.ParseFile(fset, sf.path, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", sf.path, err)
		}
		violations, permitted := thinAdmissionViolations(fset, sf.dir, f)
		for _, v := range violations {
			t.Error(v)
		}
		for _, p := range permitted {
			seen[p] = true
		}
	}
	// Every permitted site must be seen, or the scan has gone blind
	// rather than the tree clean.
	var missing []string
	for sym, sites := range thinAdmissionSites {
		for site := range sites {
			if !seen[sym+"@"+site] {
				missing = append(missing, sym+"@"+site)
			}
		}
	}
	sort.Strings(missing)
	for _, m := range missing {
		t.Errorf("permitted admission site %s not found: the scan is broken or the allowlist is stale", m)
	}
}

func ruleThinAdmissionGuardCatchesPlantedSites(t *testing.T) {
	shapes := []struct{ name, dir, src string }{
		{"record read in a handler", v1ChokepointDir, `func (s *Server) h() { _ = ThinAdmissionFrom(ctx) }`},
		{"record installed in another handler", v1ChokepointDir, `func (s *Server) h() { _, _ = WithThinAdmission(ctx, a, q, true) }`},
		{"release spelled in a store method", ".", `func (r storePriceReader) f() { _ = pricingguard.Query{AdmitThin: true} }`},
		{"Judge outside the chokepoint", ".", `func (r storePriceReader) f() { _ = g.Judge(ctx, a, q, "x", qy) }`},
		{"release spelled in a wiring store method", wiringDir, `func (r StorePriceReader) f() { _ = pricingguard.Query{AdmitThin: true} }`},
		{"Judge outside the chokepoint in wiring", wiringDir, `func (r StorePriceReader) f() { _ = g.Judge(ctx, a, q, "x", qy) }`},
		{"chokepoint name in main.go", ".", `func PriceWithheld() { _ = g.Judge(ctx, a, q, "x", qy) }`},
		{"Fold in another package", "../../internal/api/streaming", `func withheldBy() { _ = pricingguard.Fold(false, v, true, "x") }`},
		{"Merge outside the flight", v1ChokepointDir, `func (s *Server) h() { adm.Merge(true, ev) }`},
		{"context key outside its file", v1ChokepointDir, `func h() { _ = ctx.Value(thinAdmissionKey{}) }`},
		{"release set on a query value", ".", `func f() { q.AdmitThin = true }`},
		{"Judge taken as a method value", ".", `func f() { j := gate.Judge; _ = j }`},
		{"unrelated Fold field is not the fold", v1ChokepointDir, `func h() { _ = x.Fold; _ = ThinAdmissionFrom(ctx) }`},
	}
	for _, sh := range shapes {
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, "planted.go", "package p\n"+sh.src, 0)
		if err != nil {
			t.Fatalf("%s: %v", sh.name, err)
		}
		if v, _ := thinAdmissionViolations(fset, sh.dir, f); len(v) != 1 {
			t.Errorf("%s: got %d violations, want 1: %v", sh.name, len(v), v)
		}
	}
}

// thinAdmissionViolations reports each admission symbol named outside
// its permitted sites, and returns the "symbol@dir:func" sites it saw.
func thinAdmissionViolations(fset *token.FileSet, dir string, f *ast.File) (violations, permitted []string) {
	for _, decl := range f.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil {
			continue
		}
		site := dir + ":" + fn.Name.Name
		check := func(sym string, pos token.Pos) {
			if thinAdmissionSites[sym][site] {
				permitted = append(permitted, sym+"@"+site)
				return
			}
			violations = append(violations, fmt.Sprintf("%s names %s at %s — the include_thin record is "+
				"installed by the two-pass drivers and read only at the gate chokepoints; a second reader "+
				"is a second rule for releasing a thin market", enclosingName(fn), sym, fset.Position(pos)))
		}
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.SelectorExpr:
				if pkg, ok := x.X.(*ast.Ident); ok && pkg.Name == "pricingguard" && x.Sel.Name == "Fold" {
					check("Fold", x.Pos())
				}
			case *ast.Ident:
				if x.Name != "Fold" && thinAdmissionSites[x.Name] != nil {
					check(x.Name, x.Pos())
				}
			}
			return true
		})
	}
	return violations, permitted
}

// TestPriceWithheldReleasesThinUnderAdmission pins the chokepoint's half
// of include_thin: only a covered, opted-in thin verdict is released.
func TestPriceWithheldReleasesThinUnderAdmission(t *testing.T) {
	dust := timescale.MarketSubstance{VolumeUSD: "8.57", Buckets: 1}
	pair := thinMarketTestPair(t)
	substance := pricingguard.NewSubstanceGate(&historyAwareSubstance{trailing: dust, atInstant: dust}, pricingguard.SubstanceGateOptions{})
	other, err := canonical.NewClassicAsset("OTHR", "GA7QYNF7SOWQ3GLR2BGMZEHXAVIRZA4KVWLTJJFC7MGXUA74P7UJVSGZ")
	if err != nil {
		t.Fatal(err)
	}

	offCtx, off := v1.WithThinAdmission(context.Background(), pair.Base, pair.Quote, false)
	if got := wiring.PriceWithheld(offCtx, substance, nil, pair.Base, pair.Quote, "price_read"); got != pricingguard.WithheldThinMarket {
		t.Fatalf("default: %v, want WithheldThinMarket", got)
	}
	if off.Admitted() || off.Evidence() == nil {
		t.Error("default: the record must collect evidence and admit nothing")
	}

	onCtx, on := v1.WithThinAdmission(context.Background(), pair.Base, pair.Quote, true)
	if got := wiring.PriceWithheld(onCtx, substance, nil, pair.Base, pair.Quote, "price_read"); got != pricingguard.NotWithheld {
		t.Fatalf("opted in: %v, want the thin market released", got)
	}
	if !on.Admitted() || on.Evidence() == nil || on.Evidence().VolumeUSD != "8.57" {
		t.Errorf("opted in: admitted=%v evidence=%+v, want the measured thin market recorded", on.Admitted(), on.Evidence())
	}
	if got := wiring.PriceWithheld(onCtx, substance, nil, pair.Base, pair.Quote, "price_read", wiring.AsOfInstant(time.Date(2021, 3, 1, 9, 0, 0, 0, time.UTC))); got != pricingguard.NotWithheld {
		t.Errorf("opted in, point in time: %v, want released", got)
	}

	if got := wiring.PriceWithheld(context.Background(), substance, nil, pair.Base, pair.Quote, "price_read"); got != pricingguard.WithheldThinMarket {
		t.Errorf("no record: %v, want WithheldThinMarket", got)
	}

	otherCtx, _ := v1.WithThinAdmission(context.Background(), other, pair.Quote, true)
	if got := wiring.PriceWithheld(otherCtx, substance, nil, pair.Base, pair.Quote, "price_read"); got != pricingguard.WithheldThinMarket {
		t.Errorf("uncovered leg: %v, want withheld — an opt-in on one asset must not release another's market", got)
	}

	scam := pricingguard.NewScamGate(&flaggingScamDirectory{flagged: map[string]bool{pair.Base.Issuer: true}}, pricingguard.ScamGateOptions{})
	if got := wiring.PriceWithheld(onCtx, substance, scam, pair.Base, pair.Quote, "price_read"); got != pricingguard.WithheldFlaggedIssuer {
		t.Errorf("flagged issuer: %v, want WithheldFlaggedIssuer — the opt-in releases substance only", got)
	}

	sharedCtx, shared := v1.WithThinAdmission(context.Background(), pair.Base, pair.Quote, true)
	if got := wiring.PriceWithheld(sharedCtx, substance, nil, pair.Base, pair.Quote, "price_read", wiring.ForSharedRead()); got != pricingguard.WithheldThinMarket {
		t.Errorf("shared read under an opt-in: %v, want withheld — one caller's opt-in must not admit an answer kept for all", got)
	}
	if shared.Admitted() || shared.Evidence() != nil {
		t.Error("shared read: the caller's record must be left untouched")
	}
}

// anchorStore is a change24hStore holding one bucket for every market; its trailing read fails, which the
// serving-sanity guard treats as "serve the candidate".
type anchorStore struct{ reads int }

func (a *anchorStore) ClosedVWAP1mAtOrBefore(_ context.Context, _ canonical.Pair, at time.Time) (timescale.Vwap1mRow, error) {
	a.reads++
	return timescale.Vwap1mRow{Bucket: at.Truncate(time.Minute), VWAP: "0.5"}, nil
}

func (*anchorStore) ClosedVWAP1mCombinedBefore(context.Context, canonical.Pair, time.Time, int) ([]timescale.Vwap1mRow, error) {
	return nil, errors.New("no trailing rows in this test")
}

// failingSubstance is a substance store whose point-in-time read fails.
type failingSubstance struct{ historyAwareSubstance }

func (*failingSubstance) PairMarketSubstanceAt(
	context.Context, []canonical.Asset, []canonical.Asset, time.Time, time.Duration, timescale.HistoryGranularity,
) (timescale.MarketSubstance, error) {
	return timescale.MarketSubstance{}, errors.New("statement timeout")
}

// The 24h-ago anchor is a served price's divisor, so a bucket found for it is judged by the same gates as the price,
// as of the anchor instant. A market thin then (however healthy now), a flagged issuer, a caller's include_thin
// opt-in and a measurement that failed all end with no anchor; a healthy market keeps its anchor.
func TestChange24hAnchorIsWithheldLikeAPrice(t *testing.T) {
	dust := timescale.MarketSubstance{VolumeUSD: "8.57", Buckets: 1}
	deep := timescale.MarketSubstance{VolumeUSD: "5000000", Buckets: 1440, SpanSeconds: 86400, ValuedBuckets: 1440}
	pair := thinMarketTestPair(t)
	thinThen := &historyAwareSubstance{trailing: deep, atInstant: dust}
	thin := pricingguard.NewSubstanceGate(thinThen, pricingguard.SubstanceGateOptions{})
	healthy := pricingguard.NewSubstanceGate(&historyAwareSubstance{trailing: deep, atInstant: deep}, pricingguard.SubstanceGateOptions{})
	unreadable := pricingguard.NewSubstanceGate(&failingSubstance{}, pricingguard.SubstanceGateOptions{})
	flagged := pricingguard.NewScamGate(&flaggingScamDirectory{flagged: map[string]bool{pair.Base.Issuer: true}}, pricingguard.ScamGateOptions{})
	optedIn, _ := v1.WithThinAdmission(context.Background(), pair.Base, usdQuoteAsset, true)

	for name, tc := range map[string]struct {
		ctx       context.Context
		substance *pricingguard.SubstanceGate
		scam      *pricingguard.ScamGate
		served    bool
	}{
		"thin at the anchor instant":           {ctx: context.Background(), substance: thin},
		"flagged issuer":                       {ctx: context.Background(), substance: healthy, scam: flagged},
		"thin, caller opted in":                {ctx: optedIn, substance: thin},
		"substance could not be measured":      {ctx: context.Background(), substance: unreadable},
		"healthy market at the anchor instant": {ctx: context.Background(), substance: healthy, served: true},
	} {
		t.Run(name, func(t *testing.T) {
			store := &anchorStore{}
			r := storeChange24hReader{s: store, substance: tc.substance, scam: tc.scam, pegs: []canonical.Asset{pair.Quote}}
			got, err := r.USDPrice24hAgo(tc.ctx, pair.Base)
			if store.reads == 0 {
				t.Fatal("no bucket was read: the gates must be asked about a bucket that exists")
			}
			if tc.served {
				if err != nil || got != "0.5" {
					t.Fatalf("anchor = %q, %v; want the bucket 0.5 from a market the gates admit", got, err)
				}
				return
			}
			if !errors.Is(err, v1.ErrChange24hUnavailable) {
				t.Fatalf("anchor = %q, %v; want ErrChange24hUnavailable: no anchor from a market the gates refuse", got, err)
			}
		})
	}

	if len(thinThen.askedAt) == 0 {
		t.Fatal("the substance gate was never asked about an instant")
	}
	if age := time.Since(thinThen.askedAt[0]); age < 23*time.Hour || age > 25*time.Hour {
		t.Errorf("substance was measured as of %s ago, want the anchor instant 24h ago", age.Round(time.Minute))
	}
}
