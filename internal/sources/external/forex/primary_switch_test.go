package forex

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/Stellar-Index/StellarIndex/internal/obs"
)

// namedPrimary is a PrimaryProvider that only names itself; every fetch fails.
type namedPrimary string

func (n namedPrimary) Name() string { return string(n) }
func (namedPrimary) LatestUSDRates(context.Context) (map[string]float64, time.Time, error) {
	return nil, time.Time{}, errors.New("unused")
}

func (namedPrimary) HistoricalUSDRates(context.Context, string) (map[string]float64, time.Time, error) {
	return nil, time.Time{}, errors.New("unused")
}

func (namedPrimary) CurrencyNames(context.Context) (map[string]string, error) {
	return nil, errors.New("unused")
}

func (namedPrimary) FixingCandidates(context.Context, string, time.Time) (accepted, refused []FXBar, err error) {
	return nil, nil, errors.New("unused")
}

// TestWorker_SwitchPrimaryAt: the scheduled primary serves from the switch instant on and not a moment before; a switch whose
// instant has passed (a restart after the flip) applies at once.
func TestWorker_SwitchPrimaryAt(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC)
	now := at.Add(-time.Minute)
	w := (&Worker{logger: discardLogger(), now: func() time.Time { return now }}).WithPrimary(namedPrimary("massive"))
	w.SwitchPrimaryAt(namedPrimary("frankfurter"), at)

	w.adoptPending(context.Background())
	if got := w.primaryName(); got != "massive" || w.sourceLabel() != "massive" {
		t.Fatalf("a minute before the switch: primary %q, label %q, want massive", got, w.sourceLabel())
	}
	now = at
	w.adoptPending(context.Background())
	if got := w.primaryName(); got != "frankfurter" || w.sourceLabel() != "frankfurter" || w.pending != nil {
		t.Fatalf("at the switch: primary %q, label %q, pending %v, want frankfurter and nothing pending", got, w.sourceLabel(), w.pending)
	}

	late := (&Worker{logger: discardLogger(), now: func() time.Time { return at.Add(time.Hour) }}).WithPrimary(namedPrimary("massive"))
	late.SwitchPrimaryAt(namedPrimary("frankfurter"), at)
	if late.primaryName() != "frankfurter" || late.pending != nil {
		t.Errorf("after the switch instant: primary %q, want frankfurter at once", late.primaryName())
	}
}

// TestWorker_SwitchRetiresTheOldSeries: the old primary's newest-row gauges are deleted at the switch, so the frozen time stops
// reading as a stalled series, and the worker's newest-row times restart for the new primary.
func TestWorker_SwitchRetiresTheOldSeries(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC)
	w := (&Worker{logger: discardLogger(), now: func() time.Time { return at }}).WithPrimary(namedPrimary("retiring-hourly"))
	w.stampNewestFixing([]FXBar{{Grain: GrainHour, BarStart: at.Add(-2 * time.Hour), BarEnd: at.Add(-time.Hour), Source: "retiring-hourly"}})
	w.pending, w.pendingAt = namedPrimary("daily-next"), at

	w.adoptPending(context.Background())
	if obs.FXFixingsNewestBarEndUnix.DeleteLabelValues("retiring-hourly") {
		t.Error("the old primary's bar_end gauge survived the switch")
	}
	if !w.fixingNewest.IsZero() || !w.dailyNewest.IsZero() {
		t.Errorf("newest-row times %v / %v carried across the switch, want zero", w.fixingNewest, w.dailyNewest)
	}
}

// TestWorker_ReportsThePrimaryInForce: the daily-primary gauge the feed-staleness alert keys its bound on reads 0 under the
// hourly vendor and 1 from the refresh that adopts the daily primary. Not parallel: the gauge is process-wide.
func TestWorker_ReportsThePrimaryInForce(t *testing.T) {
	at := time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC)
	now := at.Add(-time.Minute)
	w := (&Worker{logger: discardLogger(), now: func() time.Time { return now }}).WithPrimary(namedPrimary(fxSource))
	w.SwitchPrimaryAt(namedPrimary("frankfurter"), at)
	w.refreshOnce(context.Background())
	if got := testutil.ToFloat64(obs.ExternalFXDailyPrimary); got != 0 {
		t.Errorf("before the switch: gauge %v, want 0", got)
	}
	now = at
	w.refreshOnce(context.Background())
	if got := testutil.ToFloat64(obs.ExternalFXDailyPrimary); got != 1 {
		t.Errorf("after the switch: gauge %v, want 1", got)
	}
}

// TestWorker_SwitchTimer: Run's timer fires at the switch instant and never without a pending switch.
func TestWorker_SwitchTimer(t *testing.T) {
	t.Parallel()
	idle := (&Worker{}).switchTimer()
	select {
	case <-idle.C:
		t.Fatal("timer fired with no switch pending")
	case <-time.After(20 * time.Millisecond):
	}
	w := (&Worker{logger: discardLogger()}).WithPrimary(namedPrimary("massive"))
	w.pending, w.pendingAt = namedPrimary("frankfurter"), time.Now().Add(10*time.Millisecond)
	select {
	case <-w.switchTimer().C:
	case <-time.After(5 * time.Second):
		t.Fatal("timer did not fire at the switch instant")
	}
}
