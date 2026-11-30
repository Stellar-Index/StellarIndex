//go:build integration

package integration_test

import (
	"context"
	"testing"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/canonical"
	"github.com/Stellar-Index/StellarIndex/internal/sources/external/forex"
	"github.com/Stellar-Index/StellarIndex/internal/storage/timescale"
)

// TestFXReadPolicy_ExcludedOnlyTickerUsesTheDailyArm: a ticker whose only fixings before some date are the excluded vendor's
// binds from fx_quotes before its first daily fixing and from the daily fixings after it; it is never withheld for having
// excluded fixings. Under the hourly policy the same cutoff binds the vendor's bar.
func TestFXReadPolicy_ExcludedOnlyTickerUsesTheDailyArm(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	store, _ := openFXPolicyStore(t, ctx)
	day := func(d int) time.Time { return time.Date(2026, 10, d, 0, 0, 0, 0, time.UTC) }
	var fixings []timescale.FXFixing
	for _, d := range []int{1, 3, 9} {
		fixings = append(fixings, timescale.FXFixing{
			Ticker: "EUR", Grain: timescale.FXGrainHour, BarStart: day(d).Add(10 * time.Hour),
			BarEnd: day(d).Add(11 * time.Hour), RateUSD: "0.95", Source: "massive",
		})
	}
	fixings = append(fixings, timescale.FXFixing{
		Ticker: "EUR", Grain: timescale.FXGrainDay, BarStart: day(8), BarEnd: day(9),
		RateUSD: "0.91266", Source: forex.FrankfurterSource, Provider: "ECB",
	})
	if _, err := store.InsertFXFixingBatch(ctx, fixings); err != nil {
		t.Fatal(err)
	}
	var quotes []timescale.FXQuote
	for d := 1; d <= 10; d++ {
		quotes = append(quotes, timescale.FXQuote{Bucket: day(d), Ticker: "EUR", RateUSDText: "0.912", Source: forex.HistoricalSource})
	}
	if err := store.InsertFXQuoteBatch(ctx, quotes); err != nil {
		t.Fatal(err)
	}
	const maxAge = 76 * time.Hour
	bind := func(e time.Time) (timescale.FXFixingBinding, bool) {
		t.Helper()
		got, err := store.FXFixingAtOrBefore(ctx, []string{"EUR"}, e, maxAge)
		if err != nil {
			t.Fatal(err)
		}
		b, ok := got["EUR"]
		return b, ok
	}
	if b, ok := bind(day(4).Add(12 * time.Hour)); !ok || b.Source != "massive" {
		t.Fatalf("hourly policy on day 4: %+v ok=%v, want the vendor bar", b, ok)
	}
	store.SetFXReadPolicy(timescale.FXReadPolicyFor(forex.FrankfurterSource))
	if b, ok := bind(day(4).Add(12 * time.Hour)); !ok || b.Source != forex.HistoricalSource {
		t.Errorf("daily policy on day 4 (before the first daily fixing): %+v ok=%v, want the fx_quotes day", b, ok)
	}
	if b, ok := bind(day(9).Add(12 * time.Hour)); !ok || b.Source != forex.FrankfurterSource {
		t.Errorf("daily policy on day 9: %+v ok=%v, want the daily fixing", b, ok)
	}
}

// TestFXPolicySeed_CoversTheServedSet: every currency the daily primary can name, and every known fiat code, has a seeded
// policy row (resolved or explicitly withheld), USD being the base.
func TestFXPolicySeed_CoversTheServedSet(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	store, _ := openFXPolicyStore(t, ctx)
	rows, err := store.FXSourcePolicies(ctx)
	if err != nil {
		t.Fatal(err)
	}
	covered := map[string]bool{}
	for _, r := range rows {
		covered[r.Ticker] = true
	}
	codes := canonical.KnownFiatCodes()
	for code := range forex.CurrencyNamesTable() {
		codes = append(codes, code)
	}
	for _, code := range codes {
		if code != "USD" && !covered[code] {
			t.Errorf("%s has no fx_source_policy row", code)
		}
	}
}
