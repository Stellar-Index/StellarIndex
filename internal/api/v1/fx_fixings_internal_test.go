package v1

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/domain"
	"github.com/Stellar-Index/StellarIndex/internal/storage/timescale"
)

func fixingRow(ticker, grain string, barEnd time.Time, rate string, gen int64) timescale.FXFixing {
	width := time.Hour
	if grain == timescale.FXGrainDay {
		width = 24 * time.Hour
	}
	return timescale.FXFixing{Ticker: ticker, Grain: grain, BarStart: barEnd.Add(-width), BarEnd: barEnd, RateUSD: rate, Source: "massive", Generation: gen}
}

// countingFixings serves a fixed window and counts every read.
type countingFixings struct {
	mu        sync.Mutex
	rows      []timescale.FXFixing
	loadAt    time.Time
	dbReads   int
	loads     []time.Time // ingestedAfter of each load
	dbBinding map[string]timescale.FXFixingBinding
}

func (f *countingFixings) FXFixingAtOrBefore(_ context.Context, tickers []string, _ time.Time, _ time.Duration) (map[string]timescale.FXFixingBinding, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.dbReads++
	out := map[string]timescale.FXFixingBinding{}
	for _, t := range tickers {
		if b, ok := f.dbBinding[t]; ok {
			out[t] = b
		}
	}
	return out, nil
}

func (f *countingFixings) LoadFXFixingWindow(_ context.Context, _ time.Duration, after time.Time) ([]timescale.FXFixing, time.Time, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.loads = append(f.loads, after)
	return f.rows, f.loadAt, nil
}

func (f *countingFixings) reads() (int, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.dbReads, len(f.loads)
}

func waitLoaded(t *testing.T, c *fxFixingCache) {
	t.Helper()
	c.mu.Lock()
	done := c.flight
	c.mu.Unlock()
	if done != nil {
		<-done
	}
}

func TestFXFixingCutoff(t *testing.T) {
	bar := time.Date(2026, 9, 30, 10, 0, 0, 0, time.UTC) // a Wednesday
	rows := []timescale.FXFixing{
		fixingRow("EUR", timescale.FXGrainHour, bar, "0.90", 0),
		fixingRow("EUR", timescale.FXGrainDay, bar, "0.80", 0),
		fixingRow("EUR", timescale.FXGrainHour, bar.Add(-time.Hour), "0.70", 0),
		fixingRow("EUR", timescale.FXGrainHour, bar.Add(-time.Hour), "0.71", 1),
	}
	const maxAge = 76 * time.Hour
	cases := []struct {
		name     string
		e        time.Time
		wantRate string
	}{
		{"bar invisible one minute before E − lag reaches it", bar.Add(timescale.FXFixingLag - time.Minute), "0.71"},
		{"bar visible at E − lag == bar_end; 1h beats 1d", bar.Add(timescale.FXFixingLag), "0.90"},
		{"highest generation wins", bar.Add(timescale.FXFixingLag - 30*time.Minute), "0.71"},
		{"lookback bound is exclusive", bar.Add(timescale.FXFixingLag + maxAge), ""},
		{"inside the lookback", bar.Add(timescale.FXFixingLag + maxAge - time.Second), "0.90"},
	}
	for _, tc := range cases {
		got, ok := timescale.FXReadPolicy{}.SelectFXFixing(rows, tc.e.Add(-timescale.FXFixingLag), maxAge)
		if tc.wantRate == "" {
			if ok {
				t.Errorf("%s: bound %+v, want a miss", tc.name, got)
			}
			continue
		}
		if !ok || got.RateUSD != tc.wantRate {
			t.Errorf("%s: bound %q (ok=%v), want %q", tc.name, got.RateUSD, ok, tc.wantRate)
		}
	}
}

func TestFXFixingCacheHorizon(t *testing.T) {
	const maxAge = 76 * time.Hour
	loadAt := time.Date(2026, 9, 30, 12, 0, 30, 0, time.UTC)
	reader := &countingFixings{
		rows:      []timescale.FXFixing{fixingRow("BRL", timescale.FXGrainHour, time.Date(2026, 9, 30, 9, 0, 0, 0, time.UTC), "5.1", 0)},
		loadAt:    loadAt,
		dbBinding: map[string]timescale.FXFixingBinding{"BRL": {FXFixing: fixingRow("BRL", timescale.FXGrainHour, time.Date(2026, 9, 30, 9, 0, 0, 0, time.UTC), "5.1", 0), Resolution: timescale.FXResolutionHourly}},
	}
	c := newFXFixingCache(reader, slog.New(slog.NewTextHandler(io.Discard, nil)), maxAge)
	ctx := context.Background()
	e := time.Date(2026, 9, 30, 12, 0, 0, 0, time.UTC)

	// Cold: the store answers and one full load starts.
	if _, err := c.bind(ctx, c.currentPolicy(), []string{"BRL"}, e); err != nil {
		t.Fatal(err)
	}
	waitLoaded(t, c)
	if db, loads := reader.reads(); db != 1 || loads != 1 || !reader.loads[0].IsZero() {
		t.Fatalf("cold: db=%d loads=%d first-after=%s, want 1/1/zero", db, loads, reader.loads[0])
	}

	// E ≤ L inside the horizon: memory answers, equal to the store's.
	got, err := c.bind(ctx, c.currentPolicy(), []string{"BRL"}, e)
	if err != nil || got["BRL"].RateUSD != "5.1" || got["BRL"].Resolution != timescale.FXResolutionHourly {
		t.Fatalf("warm: %+v %v", got, err)
	}
	if db, _ := reader.reads(); db != 1 {
		t.Errorf("warm bind read the store (%d reads)", db)
	}

	// E > L: the store answers and one delta load re-reads from L − slack.
	if _, err := c.bind(ctx, c.currentPolicy(), []string{"BRL"}, loadAt.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	waitLoaded(t, c)
	db, loads := reader.reads()
	if db != 2 || loads != 2 || !reader.loads[1].Equal(loadAt.Add(-timescale.FXFixingIngestSlack)) {
		t.Errorf("E > L: db=%d loads=%d after=%v, want 2/2/L−slack", db, loads, reader.loads)
	}

	// E whose lookback reaches below the held floor: the store answers.
	old := loadAt.Add(-c.horizon()).Add(maxAge + timescale.FXFixingLag - time.Second)
	if _, err := c.bind(ctx, c.currentPolicy(), []string{"BRL"}, old); err != nil {
		t.Fatal(err)
	}
	if db, _ := reader.reads(); db != 3 {
		t.Errorf("below-floor bind answered from memory (%d store reads)", db)
	}

	// A ticker the window does not hold reads the store, which may miss.
	if _, err := c.bind(ctx, c.currentPolicy(), []string{"BRL", "JPY"}, e); !errors.Is(err, errFXLegMissing) {
		t.Errorf("unheld ticker: err = %v, want errFXLegMissing", err)
	}
}

// TestFXFixingCacheTip_AnswersFromMemory: after the first load, tip reads bind from memory with no store binding and at most
// one delta load per fxTipRefreshEvery, however many read; a row committed after a load but stamped inside its slack is
// picked up by the next delta load and then served.
func TestFXFixingCacheTip_AnswersFromMemory(t *testing.T) {
	const maxAge = 76 * time.Hour
	loadAt := time.Date(2026, 9, 30, 12, 0, 0, 0, time.UTC)
	daily := func(rate string, binds time.Time) timescale.FXFixing {
		r := fixingRow("EUR", timescale.FXGrainDay, binds.Add(-time.Hour), rate, 0)
		r.Source, r.BindsAt = "frankfurter", binds
		return r
	}
	reader := &switchingFixings{switched: true, countingFixings: countingFixings{
		rows:      []timescale.FXFixing{daily("0.91", loadAt.Add(-20*time.Hour))},
		loadAt:    loadAt,
		dbBinding: map[string]timescale.FXFixingBinding{"EUR": {FXFixing: daily("0.91", loadAt.Add(-20*time.Hour))}},
	}}
	c := newFXFixingCache(reader, slog.New(slog.NewTextHandler(io.Discard, nil)), maxAge)
	ctx, p := context.Background(), c.currentPolicy()

	if _, err := c.tipBind(ctx, p, []string{"EUR"}, loadAt.Add(time.Second)); err != nil { // cold: store + first load
		t.Fatal(err)
	}
	waitLoaded(t, c)
	db0, loads0 := reader.reads()
	for i := range 100 {
		got, err := c.tipBind(ctx, p, []string{"EUR"}, loadAt.Add(time.Duration(i)*100*time.Millisecond))
		if err != nil || got["EUR"].RateUSD != "0.91" {
			t.Fatalf("tip read %d: %+v %v", i, got, err)
		}
	}
	if db, loads := reader.reads(); db != db0 || loads != loads0 {
		t.Fatalf("100 tip reads inside the refresh interval: %d store bindings, %d loads; want none", db-db0, loads-loads0)
	}
	if _, err := c.tipBind(ctx, p, []string{"JPY"}, loadAt.Add(time.Second)); !errors.Is(err, errFXLegMissing) {
		t.Errorf("unheld ticker on the tip: err = %v, want errFXLegMissing without a store read", err)
	}

	// A row binding before L − slack but committed after L (stamped inside the slack): the next load re-reads from L − slack.
	late := daily("0.92", loadAt.Add(-2*timescale.FXFixingIngestSlack))
	stamped := loadAt.Add(-timescale.FXFixingIngestSlack / 2)
	reader.mu.Lock()
	reader.rows, reader.loadAt = append(reader.rows, late), loadAt.Add(time.Minute)
	reader.mu.Unlock()
	now := loadAt.Add(fxTipRefreshEvery + time.Second)
	for range 50 {
		if _, err := c.tipBind(ctx, p, []string{"EUR"}, now); err != nil {
			t.Fatal(err)
		}
	}
	waitLoaded(t, c)
	if db, loads := reader.reads(); db != db0 || loads != loads0+1 || reader.loads[loads-1].After(stamped) {
		t.Fatalf("past the refresh interval: %d store bindings, %d loads, last after=%v; want 0, 1, at most %v",
			db-db0, loads-loads0, reader.loads[loads-1], stamped)
	}
	if got, err := c.tipBind(ctx, p, []string{"EUR"}, now); err != nil || got["EUR"].RateUSD != "0.92" {
		t.Errorf("after the delta load: %+v %v, want the row stamped inside the slack", got, err)
	}
}

// switchingFixings is countingFixings whose read policy changes when switched is set, as the store's does at forex.switch_at.
type switchingFixings struct {
	countingFixings
	switched bool
}

func (f *switchingFixings) FXReadPolicy() timescale.FXReadPolicy {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.switched {
		return timescale.FXReadPolicyFor("frankfurter")
	}
	return timescale.FXReadPolicy{}
}

// TestFXFixingCache_DropsRowsWhenThePolicySwitches: rows loaded before the switch include the hourly vendor's, which the daily
// primary excludes; after the switch none of them answers from memory and the next load is a full one.
func TestFXFixingCache_DropsRowsWhenThePolicySwitches(t *testing.T) {
	loadAt := time.Date(2026, 9, 30, 12, 0, 30, 0, time.UTC)
	row := fixingRow("BRL", timescale.FXGrainHour, time.Date(2026, 9, 30, 9, 0, 0, 0, time.UTC), "5.1", 0)
	reader := &switchingFixings{countingFixings: countingFixings{
		rows: []timescale.FXFixing{row}, loadAt: loadAt,
		dbBinding: map[string]timescale.FXFixingBinding{"BRL": {FXFixing: row, Resolution: timescale.FXResolutionHourly}},
	}}
	c := newFXFixingCache(reader, slog.New(slog.NewTextHandler(io.Discard, nil)), 76*time.Hour)
	ctx := context.Background()
	e := time.Date(2026, 9, 30, 12, 0, 0, 0, time.UTC)
	if _, err := c.bind(ctx, c.currentPolicy(), []string{"BRL"}, e); err != nil {
		t.Fatal(err)
	}
	waitLoaded(t, c)
	if _, err := c.bind(ctx, c.currentPolicy(), []string{"BRL"}, e); err != nil {
		t.Fatal(err)
	}
	if db, loads := reader.reads(); db != 1 || loads != 1 {
		t.Fatalf("before the switch: db=%d loads=%d, want 1/1 (the second bind from memory)", db, loads)
	}

	reader.mu.Lock()
	reader.switched, reader.dbBinding = true, map[string]timescale.FXFixingBinding{}
	reader.mu.Unlock()
	if _, err := c.bind(ctx, c.currentPolicy(), []string{"BRL"}, e); !errors.Is(err, errFXLegMissing) {
		t.Fatalf("after the switch: err = %v, want the store's miss, not the held vendor row", err)
	}
	waitLoaded(t, c)
	if db, loads := reader.reads(); db != 2 || loads != 2 || !reader.loads[1].IsZero() {
		t.Errorf("after the switch: db=%d loads=%d after=%v, want 2/2 and a full reload", db, loads, reader.loads)
	}
}

// straddlingFixings switches policy after the first time it is asked, so a request that reads the policy more than once sees
// both sides of switch_at. Binding honours the policy it is given, as the store's does.
type straddlingFixings struct {
	countingFixings
	asked int
	under []timescale.FXReadPolicy
}

func (f *straddlingFixings) FXReadPolicy() timescale.FXReadPolicy {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.asked++
	if f.asked > 2 { // the cache's construction reads it once, the request's first read is the second
		return timescale.FXReadPolicyFor("frankfurter")
	}
	return timescale.FXReadPolicy{}
}

func (f *straddlingFixings) FXFixingAtOrBeforeUnder(ctx context.Context, p timescale.FXReadPolicy, tickers []string, e time.Time, maxAge time.Duration) (map[string]timescale.FXFixingBinding, error) {
	f.mu.Lock()
	f.under = append(f.under, p)
	f.mu.Unlock()
	if p.Active() {
		return map[string]timescale.FXFixingBinding{}, nil
	}
	return f.FXFixingAtOrBefore(ctx, tickers, e, maxAge)
}

func (*straddlingFixings) FXSourcePolicies(context.Context) ([]domain.FXSourcePolicy, error) {
	return []domain.FXSourcePolicy{{
		Ticker: "EUR", EffectiveFrom: time.Date(1999, 1, 1, 0, 0, 0, 0, time.UTC), Kind: "provider",
		RateKind: fxRateKindReference, Confidence: "normal",
	}}, nil
}

// TestBindFXFixings_OnePolicyPerRequest: a request that starts before switch_at binds and labels its legs under the policy it
// read first. The hourly vendor's row it bound is served under the hourly rule, never labelled with a daily value date.
func TestBindFXFixings_OnePolicyPerRequest(t *testing.T) {
	row := fixingRow("EUR", timescale.FXGrainHour, time.Date(2026, 12, 6, 20, 0, 0, 0, time.UTC), "0.95", 0)
	reader := &straddlingFixings{countingFixings: countingFixings{
		dbBinding: map[string]timescale.FXFixingBinding{"EUR": {FXFixing: row, Resolution: timescale.FXResolutionHourly}},
	}}
	s := &Server{fxFixings: newFXFixingCache(reader, slog.New(slog.NewTextHandler(io.Discard, nil)), 76*time.Hour)}
	legs, err := s.bindFXFixings(context.Background(), []string{"EUR"}, time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("bindFXFixings: %v", err)
	}
	if leg := legs["EUR"]; leg.Source != "massive" || leg.basis != nil {
		t.Errorf("EUR leg = %+v basis %+v, want the vendor row under the hourly rule with no daily label", leg.FXFixingBinding, leg.basis)
	}
	for _, p := range reader.under {
		if p.Active() {
			t.Errorf("bound under the daily policy %+v, want only the request's first-read policy", p)
		}
	}
}

func TestFXFixingStale(t *testing.T) {
	hourly := func(barEnd time.Time) timescale.FXFixingBinding {
		return timescale.FXFixingBinding{FXFixing: fixingRow("EUR", timescale.FXGrainHour, barEnd, "0.9", 0), Resolution: timescale.FXResolutionHourly}
	}
	wed := time.Date(2026, 9, 30, 15, 0, 0, 0, time.UTC)
	sat := time.Date(2026, 10, 3, 15, 0, 0, 0, time.UTC)
	cases := []struct {
		name string
		e    time.Time
		b    timescale.FXFixingBinding
		want bool
	}{
		{"weekday, 4h past E − lag", wed, hourly(wed.Add(-timescale.FXFixingLag - 4*time.Hour)), false},
		{"weekday, 30h past E − lag", wed, hourly(wed.Add(-timescale.FXFixingLag - 30*time.Hour)), true},
		{"Saturday, 60h past E − lag", sat, hourly(sat.Add(-timescale.FXFixingLag - 60*time.Hour)), false},
		{"Monday 01:59 cutoff is still the close", time.Date(2026, 10, 5, 4, 59, 0, 0, time.UTC), hourly(time.Date(2026, 10, 2, 21, 0, 0, 0, time.UTC)), false},
		{"Monday 02:00 cutoff reopens", time.Date(2026, 10, 5, 5, 0, 0, 0, time.UTC), hourly(time.Date(2026, 10, 2, 21, 0, 0, 0, time.UTC)), true},
		{"daily carries no FX staleness", wed, timescale.FXFixingBinding{FXFixing: fixingRow("EUR", timescale.FXGrainDay, wed.Add(-50*time.Hour), "0.9", 0), Resolution: timescale.FXResolutionDaily}, false},
	}
	for _, tc := range cases {
		if got := fxFixingStale(tc.e, tc.b); got != tc.want {
			t.Errorf("%s: stale = %v, want %v", tc.name, got, tc.want)
		}
	}
}
