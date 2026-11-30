//go:build integration

package integration_test

import (
	"context"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/Stellar-Index/StellarIndex/internal/config"
	"github.com/Stellar-Index/StellarIndex/internal/obs"
	"github.com/Stellar-Index/StellarIndex/internal/sources/external/forex"
	"github.com/Stellar-Index/StellarIndex/internal/storage/timescale"
)

// TestInsertFXFixingBatch_CountsLateInserts: a new daily row whose binds_at is already more than the fixing lag behind the
// commit is counted late; a row binding later, a re-offered row, and an hourly row without binds_at are not.
func TestInsertFXFixingBatch_CountsLateInserts(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	store, _ := openFXPolicyStore(t, ctx)
	now := time.Now().UTC()
	d := now.Truncate(24*time.Hour).AddDate(0, 0, -2)
	late := timescale.FXFixing{Ticker: "EUR", Grain: timescale.FXGrainDay, BarStart: d, BarEnd: d.Add(16 * time.Hour), BindsAt: d.Add(16 * time.Hour), RateUSD: "0.91", Source: forex.FrankfurterSource, Provider: "ECB"}
	onTime := timescale.FXFixing{Ticker: "SAR", Grain: timescale.FXGrainDay, BarStart: now.Truncate(24*time.Hour).AddDate(0, 0, 1), BarEnd: now.Truncate(24*time.Hour).AddDate(0, 0, 2), BindsAt: now.Truncate(24*time.Hour).AddDate(0, 0, 1), RateUSD: "3.75", Source: forex.PegSource}
	hourly := timescale.FXFixing{Ticker: "EUR", Grain: timescale.FXGrainHour, BarStart: now.Add(-10 * time.Hour).Truncate(time.Hour), BarEnd: now.Add(-9 * time.Hour).Truncate(time.Hour), RateUSD: "0.92", Source: "massive"}

	before := testutil.ToFloat64(obs.FXFixingsLateInsertsTotal)
	n, err := store.InsertFXFixingBatch(ctx, []timescale.FXFixing{late, onTime, hourly})
	if err != nil || n != 3 {
		t.Fatalf("InsertFXFixingBatch: n=%d err=%v, want 3 rows", n, err)
	}
	if got := testutil.ToFloat64(obs.FXFixingsLateInsertsTotal) - before; got != 1 {
		t.Errorf("late inserts = %v, want 1 (the ECB row two days old)", got)
	}
	if n, err := store.InsertFXFixingBatch(ctx, []timescale.FXFixing{late}); err != nil || n != 0 {
		t.Fatalf("re-offer: n=%d err=%v, want no new row", n, err)
	}
	if got := testutil.ToFloat64(obs.FXFixingsLateInsertsTotal) - before; got != 1 {
		t.Errorf("late inserts after a re-offer = %v, want still 1", got)
	}
}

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
