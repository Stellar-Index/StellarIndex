package forex

import (
	"context"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/Stellar-Index/StellarIndex/internal/obs"
)

// carryProvider is a daily provider whose window is set directly: the newest value date is partial, as it is just after UTC
// midnight, while the day before is complete.
func carryProvider(t *testing.T, now time.Time) *FrankfurterProvider {
	t.Helper()
	from := time.Date(1999, 1, 1, 0, 0, 0, 0, time.UTC)
	row := func(p SourcePolicy) SourcePolicy {
		p.EffectiveFrom, p.Citation = from, testCitation
		return p
	}
	p, err := NewFrankfurterProvider(FrankfurterOptions{Policies: []SourcePolicy{
		row(SourcePolicy{Ticker: "EUR", Kind: PolicyProvider, ProviderKey: "ECB"}),
		row(SourcePolicy{Ticker: "GBP", Kind: PolicyBlend, SettleHours: 24}),
		row(SourcePolicy{Ticker: "TJS", Kind: PolicyBlend, SettleHours: 24}),
		row(SourcePolicy{Ticker: "UAH", Kind: PolicyBlend, SettleHours: 24}),
	}})
	if err != nil {
		t.Fatal(err)
	}
	p.now, p.fetchedAt = func() time.Time { return now }, now
	p.blend = map[string]map[string]string{
		"2026-11-25": {"UAH": "41.9"},
		"2026-11-29": {"GBP": "0.75", "TJS": "9.25"},
		"2026-11-30": {"GBP": "0.76", "TJS": "9.2668"},
		"2026-12-01": {"GBP": "0.761"},
	}
	p.prov = map[string]map[string]map[string]string{ecbKey: {"2026-11-30": {"EUR": "0.95"}}}
	return p
}

// TestFrankfurterProvider_LatestCarriesTheNewestPublishedBlendCell: at 00:00:00Z on a date only some blend cells exist for,
// a blend ticker serves its newest cell on or before it, stamped with that cell's own value date, and never an older cell
// when a newer exists; one with no cell within five days stays withheld. The unresolved gauge counts only that one.
func TestFrankfurterProvider_LatestCarriesTheNewestPublishedBlendCell(t *testing.T) {
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	p := carryProvider(t, now)
	rates, published, err := p.LatestUSDRates(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !published.Equal(now) {
		t.Errorf("publishedAt = %v, want the newest value date", published)
	}
	for ticker, want := range map[string]float64{"GBP": 0.761, "TJS": 9.2668, "EUR": 0.95} {
		if rates[ticker] != want {
			t.Errorf("%s = %v, want %v", ticker, rates[ticker], want)
		}
	}
	if _, ok := rates["UAH"]; ok {
		t.Error("UAH served from a cell six days old")
	}
	dates := p.LatestValueDates()
	day := func(d int, m time.Month) time.Time { return time.Date(2026, m, d, 0, 0, 0, 0, time.UTC) }
	for ticker, want := range map[string]time.Time{"GBP": day(1, 12), "TJS": day(30, 11), "EUR": day(30, 11)} {
		if !dates[ticker].Equal(want) {
			t.Errorf("%s value date = %v, want %v", ticker, dates[ticker], want)
		}
	}
	if got := testutil.ToFloat64(obs.FXPolicyUnresolved); got != 1 {
		t.Errorf("unresolved gauge = %v, want 1 (UAH only)", got)
	}
	resolved, unresolved, err := p.LatestResolved(context.Background())
	if err != nil || resolved["TJS"].RateString() != "9.2668" || len(unresolved) != 1 {
		t.Errorf("LatestResolved: TJS %q, unresolved %q, err %v; want TJS carried and UAH alone unresolved", resolved["TJS"].RateString(), unresolved, err)
	}
}

// TestFrankfurterProvider_CarriedCellWritesNoNewDateFixing: the carried cell is not relabelled as the new date's fixing; the
// fixing candidates are its own date's bars only.
func TestFrankfurterProvider_CarriedCellWritesNoNewDateFixing(t *testing.T) {
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	p := carryProvider(t, now)
	accepted, refused, err := p.FixingCandidates(context.Background(), "TJS", now)
	if err != nil {
		t.Fatal(err)
	}
	var sawOwnDate bool
	for _, b := range append(accepted, refused...) {
		if !b.BarStart.Before(now) {
			t.Errorf("TJS bar %v-%v carries the new date", b.BarStart, b.BarEnd)
		}
		// the 29th's bar binds at 00:00 on the 1st (bar end + 24 h settle), so it is the one due now
		sawOwnDate = sawOwnDate || (b.BarStart.Equal(now.AddDate(0, 0, -2)) && b.CloseText == "9.25")
	}
	if !sawOwnDate {
		t.Errorf("TJS candidates %+v %+v lack the 29th's own bar", accepted, refused)
	}
}
