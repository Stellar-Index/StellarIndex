package forex

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/Stellar-Index/StellarIndex/internal/obs"
	"github.com/Stellar-Index/StellarIndex/internal/sources/external/frankfurter"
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

// TestFrankfurterProvider_BlendCarryStopsAtFiveDays: a cell five days before the value date still answers; six days is withheld.
func TestFrankfurterProvider_BlendCarryStopsAtFiveDays(t *testing.T) {
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	p := carryProvider(t, now)
	if r, err := p.resolve("UAH", "2026-11-30", resolveLive); err != nil || r.RateString() != "41.9" || r.ValueDate != "2026-11-25" {
		t.Errorf("five days: %+v %v, want the 25th's 41.9 stamped with its date", r, err)
	}
	if _, err := p.resolve("UAH", "2026-12-01", resolveLive); err == nil {
		t.Error("six days: resolved, want withheld")
	}
}

// TestHistoryFromBlend_NoCarry: the history backfill writes a blend ticker only on the dates the blend published it; a date that
// exists for other tickers gets no row carrying an earlier cell.
func TestHistoryFromBlend_NoCarry(t *testing.T) {
	from := time.Date(1999, 1, 1, 0, 0, 0, 0, time.UTC)
	policies := []SourcePolicy{
		{Ticker: "GBP", Kind: PolicyBlend, EffectiveFrom: from, Citation: testCitation},
		{Ticker: "TJS", Kind: PolicyBlend, EffectiveFrom: from, Citation: testCitation},
	}
	recs := []frankfurter.Rate{
		{Date: "2026-11-29", Base: "USD", Quote: "GBP", Rate: "0.75"},
		{Date: "2026-11-29", Base: "USD", Quote: "TJS", Rate: "9.25"},
		{Date: "2026-11-30", Base: "USD", Quote: "GBP", Rate: "0.76"},
	}
	var got []string
	for _, r := range HistoryFromBlend(recs, policies) {
		got = append(got, r.Date+" "+r.Ticker+" "+r.Rate)
	}
	want := []string{"2026-11-29 GBP 0.75", "2026-11-29 TJS 9.25", "2026-11-30 GBP 0.76"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("history rows %q, want %q", got, want)
	}
}

// TestWorker_RefreshStampsTheDailyPrimarysValueDates: a refresh through the daily primary stamps a carried rate with its own
// value date and writes its fx_quotes row on that date; the same rates from another source are stamped with the publication.
func TestWorker_RefreshStampsTheDailyPrimarysValueDates(t *testing.T) {
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	writer := &captureWriter{}
	w := &Worker{
		primary: carryProvider(t, now), cache: NewCache(), writer: writer, logger: discardLogger(),
		guards: map[string]*rateGuard{}, now: func() time.Time { return now },
	}
	w.refreshOnce(context.Background())
	snap := w.cache.Latest()
	if snap == nil {
		t.Fatal("no snapshot installed")
	}
	for _, c := range snap.Currencies {
		if c.Ticker == "TJS" && !c.UpdateAt.Equal(now.AddDate(0, 0, -1)) {
			t.Errorf("TJS UpdateAt = %v, want its 30 Nov value date", c.UpdateAt)
		}
	}
	var buckets []string
	for _, b := range writer.batches {
		for _, q := range b {
			if q.Ticker == "TJS" && q.RateUSD == 9.2668 {
				buckets = append(buckets, q.Bucket.Format(time.DateOnly))
			}
		}
	}
	// the current row and the history bar for the same date
	if len(buckets) == 0 || strings.Trim(strings.ReplaceAll(strings.Join(buckets, ","), "2026-11-30", ""), ",") != "" {
		t.Errorf("TJS rows at 9.2668 on %q, want them on 2026-11-30 only", buckets)
	}
	if _, ok := PrimaryProvider(massiveProvider{}).(valueDater); ok {
		t.Error("the hourly provider claims per-rate value dates")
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
