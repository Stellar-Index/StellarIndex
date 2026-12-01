package forex

import (
	"testing"
	"time"
)

// TestWorker_CarriedRateKeepsItsValueDate: a rate the daily primary carried from an earlier value date is stamped with that date
// in the snapshot and written to fx_quotes on it, never relabelled as the newest date's.
func TestWorker_CarriedRateKeepsItsValueDate(t *testing.T) {
	t.Parallel()
	dec1 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	nov30 := dec1.AddDate(0, 0, -1)
	raw := &Snapshot{
		Currencies: []Currency{
			{Ticker: "GBP", Name: "Pound", RateUSD: 0.761, UpdateAt: dec1},
			{Ticker: "TJS", Name: "Somoni", RateUSD: 9.2668, UpdateAt: dec1},
		},
		PublishedAt: dec1,
		FetchedAt:   dec1,
	}
	stampValueDates(raw, map[string]time.Time{"GBP": dec1, "TJS": nov30})
	if !raw.Currencies[1].UpdateAt.Equal(nov30) || !raw.Currencies[0].UpdateAt.Equal(dec1) {
		t.Fatalf("stamped %+v, want TJS on its own value date", raw.Currencies)
	}
	res := newTestWorker(t).guardSnapshot(raw)
	if got := persistedDayRate(res.batch, "TJS", nov30); got != 9.2668 {
		t.Errorf("fx_quotes(TJS, 30 Nov) = %v, want the carried 9.2668", got)
	}
	if got := persistedDayRate(res.batch, "TJS", dec1); got != -1 {
		t.Errorf("fx_quotes(TJS, 1 Dec) = %v, want no row on the newer date", got)
	}
	if got := persistedDayRate(res.batch, "GBP", dec1); got != 0.761 {
		t.Errorf("fx_quotes(GBP, 1 Dec) = %v, want 0.761", got)
	}
}
