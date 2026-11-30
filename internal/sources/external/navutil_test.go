package external_test

import (
	"testing"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/canonical"
	"github.com/Stellar-Index/StellarIndex/internal/sources/external"
)

func navRow(t *testing.T, symbol, value string, at time.Time) canonical.OracleUpdate {
	t.Helper()
	u, err := external.NAVUpdate(external.NAVRow{Source: "etherfuse", Symbol: symbol, Currency: "EUR", Value: value, AsOf: at, Seed: symbol + at.Format("0102150405")}, 8)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

// TestNAVAgeOrigin_Restamped: for a re-stamping source the origin is the oldest row of the newest unbroken run of the
// newest value, whatever the input order; an equal value at another precision is the same figure; a row after now is ignored.
func TestNAVAgeOrigin_Restamped(t *testing.T) {
	t0 := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
	now := t0.Add(10 * time.Hour)
	rows := []canonical.OracleUpdate{
		navRow(t, "EUROB", "1.03", t0.Add(4*time.Hour)),
		navRow(t, "EUROB", "1.02", t0),
		navRow(t, "EUROB", "1.03", t0.Add(time.Hour)),
		navRow(t, "EUROB", "1.01", t0.Add(2*time.Hour)), // breaks the run: the 1.03 at t0+1h is an older run
		navRow(t, "EUROB", "1.030", t0.Add(3*time.Hour)),
		navRow(t, "EUROB", "9.99", now.Add(time.Hour)),
		navRow(t, "CETES", "1.19", t0.Add(5*time.Hour)),
	}
	if !external.Lookup("etherfuse").NAVRestamped {
		t.Fatal("etherfuse is not declared NAVRestamped")
	}
	got := external.NAVAgeOrigin("etherfuse", rows, now)
	if want := t0.Add(3 * time.Hour); !got["EUROB"].Equal(want) {
		t.Errorf("EUROB since %s, want %s", got["EUROB"], want)
	}
	if want := t0.Add(5 * time.Hour); !got["CETES"].Equal(want) {
		t.Errorf("CETES since %s, want %s (a single row is its own origin)", got["CETES"], want)
	}
}

// TestNAVAgeOrigin_ValuationDay: a source whose stamp is the valuation day ages from its newest day, even when consecutive
// days carry the same value (a day's interest rounding to zero).
func TestNAVAgeOrigin_ValuationDay(t *testing.T) {
	monday := time.Date(2026, 11, 16, 0, 0, 0, 0, time.UTC)
	rows := []canonical.OracleUpdate{
		navRow(t, "chfSAFO", "1.000412", monday),
		navRow(t, "chfSAFO", "1.000412", monday.AddDate(0, 0, 1)),
		navRow(t, "chfSAFO", "1.000412", monday.AddDate(0, 0, 2)),
	}
	for i := range rows {
		rows[i].Source = "spiko"
	}
	if got := external.NAVAgeOrigin("spiko", rows, monday.AddDate(0, 0, 3))["chfSAFO"]; !got.Equal(monday.AddDate(0, 0, 2)) {
		t.Errorf("chfSAFO origin %s, want Wednesday's valuation day", got)
	}
}
