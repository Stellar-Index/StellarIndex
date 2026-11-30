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

// TestNAVFigureSince: the origin is the oldest row of the newest unbroken run of the newest value, whatever the input
// order; an equal value written at another precision is the same figure; a row after now is ignored.
func TestNAVFigureSince(t *testing.T) {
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
	got := external.NAVFigureSince(rows, now)
	if want := t0.Add(3 * time.Hour); !got["EUROB"].Equal(want) {
		t.Errorf("EUROB since %s, want %s", got["EUROB"], want)
	}
	if want := t0.Add(5 * time.Hour); !got["CETES"].Equal(want) {
		t.Errorf("CETES since %s, want %s (a single row is its own origin)", got["CETES"], want)
	}
}
