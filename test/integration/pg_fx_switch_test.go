//go:build integration

package integration_test

import (
	"context"
	"testing"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/config"
	"github.com/Stellar-Index/StellarIndex/internal/sources/external/forex"
	"github.com/Stellar-Index/StellarIndex/internal/storage/timescale"
)

// TestForexPrimary_GoldenUnderBothValues: one database holding the hourly vendor's rows and the daily primary's. With
// forex.primary = frankfurter every read before switch_at is the massive primary's, byte for byte; from switch_at on the daily
// row binds and no vendor row is served; setting massive back (rollback) restores the vendor's answers at every date.
func TestForexPrimary_GoldenUnderBothValues(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	store, _ := openFXPolicyStore(t, ctx)

	day := time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, -6)
	switchAt := day.AddDate(0, 0, 3)
	if _, err := store.InsertFXFixingBatch(ctx, []timescale.FXFixing{
		{Ticker: "EUR", Grain: timescale.FXGrainHour, BarStart: day.AddDate(0, 0, 4), BarEnd: day.AddDate(0, 0, 4).Add(time.Hour), RateUSD: "0.95", Source: "massive"},
		{Ticker: "EUR", Grain: timescale.FXGrainDay, BarStart: day, BarEnd: day.Add(16 * time.Hour), BindsAt: switchAt, RateUSD: "0.91116", Source: forex.FrankfurterSource, Provider: "ECB"},
	}); err != nil {
		t.Fatalf("InsertFXFixingBatch: %v", err)
	}
	if err := store.InsertFXQuoteBatch(ctx, []timescale.FXQuote{
		{Bucket: day, Ticker: "EUR", RateUSDText: "0.91116", Source: forex.FrankfurterSource},
		{Bucket: day.AddDate(0, 0, 1), Ticker: "EUR", RateUSDText: "0.95", Source: "massive"},
	}); err != nil {
		t.Fatalf("InsertFXQuoteBatch: %v", err)
	}
	const maxAge = 76 * time.Hour
	e := day.AddDate(0, 0, 4).Add(time.Hour + timescale.FXFixingLag)
	read := func(now time.Time) (timescale.FXFixingBinding, []timescale.FXQuote) {
		t.Helper()
		store.SetFXClock(func() time.Time { return now })
		b, err := store.FXFixingAtOrBefore(ctx, []string{"EUR"}, e, maxAge)
		if err != nil {
			t.Fatal(err)
		}
		q, err := store.LatestFXQuotes(ctx, day.AddDate(0, 0, -1))
		if err != nil {
			t.Fatal(err)
		}
		return b["EUR"], q
	}

	store.UseForexPrimary(config.ForexPrimaryMassive, time.Time{})
	golden, goldenQuotes := read(switchAt.Add(-time.Hour))
	if golden.Source != "massive" || golden.RateUSD != "0.95" || len(goldenQuotes) != 1 || goldenQuotes[0].Source != "massive" {
		t.Fatalf("massive primary: %+v %+v, want the vendor bar and quote", golden, goldenQuotes)
	}

	store.UseForexPrimary(config.ForexPrimaryFrankfurter, switchAt)
	if b, q := read(switchAt.Add(-time.Nanosecond)); b != golden || len(q) != 1 || q[0] != goldenQuotes[0] {
		t.Errorf("frankfurter before switch_at: %+v %+v, want the massive answers byte for byte", b, q)
	}
	b, q := read(switchAt)
	if b.Source != forex.FrankfurterSource || b.RateUSD != "0.91116" || b.Provider != "ECB" {
		t.Errorf("frankfurter at switch_at: %+v, want the daily ECB row", b)
	}
	for _, row := range q {
		if row.Source == "massive" {
			t.Errorf("frankfurter at switch_at served the vendor quote %+v", row)
		}
	}

	store.UseForexPrimary(config.ForexPrimaryMassive, switchAt)
	if b, q := read(switchAt.Add(24 * time.Hour)); b != golden || len(q) != 1 || q[0] != goldenQuotes[0] {
		t.Errorf("rollback to massive after switch_at: %+v %+v, want the massive answers byte for byte", b, q)
	}
}
