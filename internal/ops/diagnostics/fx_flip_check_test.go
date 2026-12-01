package diagnostics

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/domain"
	"github.com/Stellar-Index/StellarIndex/internal/sources/external"
	"github.com/Stellar-Index/StellarIndex/internal/sources/external/forex"
	"github.com/Stellar-Index/StellarIndex/internal/sources/external/frankfurter"
	"github.com/Stellar-Index/StellarIndex/internal/storage/timescale"
)

type fakeFlipStore struct {
	version  uint
	policies []domain.FXSourcePolicy
	stored   []timescale.FXQuote
}

func (f fakeFlipStore) SchemaMigrationVersion(context.Context) (uint, bool, error) {
	return f.version, false, nil
}

func (f fakeFlipStore) FXSourcePolicies(context.Context) ([]domain.FXSourcePolicy, error) {
	return f.policies, nil
}

func (f fakeFlipStore) LatestFXQuotes(context.Context, time.Time) ([]timescale.FXQuote, error) {
	return f.stored, nil
}

func flipFixtureServer(t *testing.T) *frankfurter.V2 {
	t.Helper()
	return flipFixtureServerWith(t, "")
}

// flipFixtureServerWith serves the captured fixtures with extra blend records (JSON objects, comma-terminated) prepended.
func flipFixtureServerWith(t *testing.T, extraBlend string) *frankfurter.V2 {
	t.Helper()
	read := func(p string) []byte {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	rates := strings.Replace(string(read("../../sources/external/frankfurter/testdata/v2_rates_range_providers.json")), "[", "["+extraBlend, 1)
	bodies := map[string][]byte{
		"/rates":               []byte(rates),
		"/providers/ECB/rates": read("../../sources/external/forex/testdata/frankfurter_ecb_eur.json"),
		"/providers":           read("../../sources/external/frankfurter/testdata/v2_providers.json"),
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if b, ok := bodies[r.URL.Path]; ok {
			_, _ = w.Write(b)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)
	return frankfurter.NewV2().WithBase(srv.URL)
}

// TestFXFlipProblems_FlagsAnUncoveredTickerOnly: a deployment whose stored tickers all have a policy, resolve near their
// stored rates and whose ECB entries match ECB's EUR base passes; one stored ticker without a policy fails it, the USD base
// does not (USDT, which only starts with it, still does).
func TestFXFlipProblems_FlagsAnUncoveredTickerOnly(t *testing.T) {
	from := time.Date(1999, 1, 1, 0, 0, 0, 0, time.UTC)
	store := fakeFlipStore{
		version: fxFlipMinSchema,
		policies: []domain.FXSourcePolicy{
			{Ticker: "EUR", EffectiveFrom: from, Kind: forex.PolicyProvider, ProviderKey: "ECB", Citation: "c"},
			{Ticker: "KYD", EffectiveFrom: from, Kind: forex.PolicyPeg, PegAnchor: "USD", PegTickerUnits: "1", PegAnchorUnits: "1.2", Citation: "c"},
		},
		stored: []timescale.FXQuote{
			{Ticker: "EUR", RateUSDText: "0.9"},
			{Ticker: "KYD", RateUSDText: "0.8333"},
			{Ticker: "XAU", RateUSDText: "0.0004"},
			{Ticker: "USD", RateUSDText: "1"}, // the worker's synthetic base row: needs no policy
			{Ticker: "USDT", RateUSDText: "1"},
		},
	}
	problems, err := fxFlipProblems(context.Background(), store, flipFixtureServer(t), io.Discard, time.Date(2026, 11, 28, 0, 0, 0, 0, time.UTC), nil)
	if err != nil {
		t.Fatal(err)
	}
	registry := len(fxFlipRegistry(external.IsFXSource)) // TestFXFlipRegistry_FailsWhileADailySourceIsNotFX covers these
	if registry > 0 && !strings.Contains(problems[0], "registry") {
		t.Fatalf("problems %q do not lead with the registry problem", problems)
	}
	if problems = problems[registry:]; len(problems) != 2 || !strings.Contains(problems[0], "XAU") || !strings.Contains(problems[1], "USDT") {
		t.Fatalf("problems %q, want only the uncovered XAU and USDT", problems)
	}

	store.version = fxFlipMinSchema - 1
	if problems, _ := fxFlipProblems(context.Background(), store, nil, io.Discard, time.Now(), nil); len(problems) != registry+1 ||
		!strings.Contains(problems[registry], "schema") {
		t.Errorf("old schema: problems %q", problems)
	}
}

// TestFXFlipProblems_JustAfterMidnight: with the newest value date published for only some tickers, as just after UTC
// midnight, a blend ticker resolves from its own newest cell, as the serving resolver does, and is not reported unresolved.
func TestFXFlipProblems_JustAfterMidnight(t *testing.T) {
	from := time.Date(1999, 1, 1, 0, 0, 0, 0, time.UTC)
	store := fakeFlipStore{
		version: fxFlipMinSchema,
		policies: []domain.FXSourcePolicy{
			{Ticker: "EUR", EffectiveFrom: from, Kind: forex.PolicyProvider, ProviderKey: "ECB", Citation: "c"},
			{Ticker: "TJS", EffectiveFrom: from, Kind: forex.PolicyBlend, SettleHours: 24, Citation: "c"},
		},
		stored: []timescale.FXQuote{{Ticker: "EUR", RateUSDText: "0.9"}, {Ticker: "TJS", RateUSDText: "9.2668"}},
	}
	partial := `{"date":"2026-11-30","base":"USD","quote":"TJS","rate":9.2668},{"date":"2026-12-01","base":"USD","quote":"GBP","rate":0.761},`
	problems, err := fxFlipProblems(context.Background(), store, flipFixtureServerWith(t, partial), io.Discard, time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range problems {
		if strings.Contains(p, "TJS") {
			t.Errorf("problem %q: TJS must resolve from its 30 Nov cell", p)
		}
	}
}
