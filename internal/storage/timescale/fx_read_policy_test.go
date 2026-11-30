package timescale

import (
	"context"
	"database/sql/driver"
	"math/big"
	"testing"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/canonical"
)

// TestFXQuoteAtOrBefore_AnyFXFeedSourceReadsTheFixings: the fixing snap is reached whichever FX feed the caller names, so a
// source list carrying the daily primary but not the hourly vendor's label still prices a fiat pair from fx_fixings.
func TestFXQuoteAtOrBefore_AnyFXFeedSourceReadsTheFixings(t *testing.T) {
	for _, src := range []string{"massive", "frankfurter", "fx-peg", "ecb", "frankfurter-historical+fx-peg"} {
		if !fxFeedSource(src) {
			t.Errorf("fxFeedSource(%q) = false", src)
		}
	}
	for _, src := range []string{"exchangeratesapi", "binance", "coingecko", ""} {
		if fxFeedSource(src) {
			t.Errorf("fxFeedSource(%q) = true; only reference-rate FX sources feed fx_fixings", src)
		}
	}

	eur, _ := canonical.NewFiatAsset("EUR")
	usd, _ := canonical.NewFiatAsset("USD")
	pair, err := canonical.NewPair(eur, usd)
	if err != nil {
		t.Fatal(err)
	}
	day := time.Date(2026, 11, 26, 0, 0, 0, 0, time.UTC)
	store, _ := newScriptedStore(t, scriptedResult{
		cols: []string{"ticker", "grain", "bar_start", "bar_end", "rate_usd", "source", "generation", "binds_at", "provider"},
		rows: [][]driver.Value{{"EUR", FXGrainDay, day, day.Add(16 * time.Hour), "0.8", "frankfurter", int64(0), day.Add(16 * time.Hour), "ECB"}},
	})
	price, _, source, err := store.FXQuoteAtOrBefore(context.Background(), pair, day.Add(24*time.Hour), []string{"frankfurter"})
	if err != nil {
		t.Fatalf("FXQuoteAtOrBefore: %v", err)
	}
	if price.Cmp(big.NewRat(5, 4)) != 0 || source != "frankfurter" {
		t.Errorf("price %s from %q, want 5/4 from the frankfurter fixing", price.RatString(), source)
	}
}

// TestStoreFXReadPolicy_FlipsAtSwitchAt: the daily primary's rule takes effect at switch_at on the clock, not when the process
// starts, so hosts restarted at different times flip together and every read before it keeps the hourly-vendor rule.
func TestStoreFXReadPolicy_FlipsAtSwitchAt(t *testing.T) {
	switchAt := time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC)
	daily := FXReadPolicyFor("frankfurter")
	cases := []struct {
		name     string
		primary  string
		switchAt time.Time
		now      time.Time
		want     FXReadPolicy
	}{
		{"before switch", "frankfurter", switchAt, switchAt.Add(-time.Nanosecond), FXReadPolicy{}},
		{"at switch", "frankfurter", switchAt, switchAt, daily},
		{"after switch", "frankfurter", switchAt, switchAt.Add(30 * 24 * time.Hour), daily},
		{"no switch instant", "frankfurter", time.Time{}, switchAt, daily},
		{"rollback to massive", "massive", switchAt, switchAt.Add(time.Hour), FXReadPolicy{}},
	}
	for _, c := range cases {
		s := &Store{}
		s.UseForexPrimary(c.primary, c.switchAt)
		s.SetFXClock(func() time.Time { return c.now })
		if got := s.FXReadPolicy(); !got.Equal(c.want) || got.Active() != c.want.Active() {
			t.Errorf("%s: FXReadPolicy() = %+v, want %+v", c.name, got, c.want)
		}
	}
}

// TestFXReadPolicyFor_MassiveIsTheZeroPolicy: the default primary installs exactly the hourly-vendor rule.
func TestFXReadPolicyFor_MassiveIsTheZeroPolicy(t *testing.T) {
	for _, primary := range []string{"", "massive"} {
		if p := FXReadPolicyFor(primary); p.Active() || p.Excluded != nil || p.DailyMaxAge != 0 {
			t.Errorf("FXReadPolicyFor(%q) = %+v, want the zero policy", primary, p)
		}
	}
	p := FXReadPolicyFor("frankfurter")
	if !p.IsExcluded("massive") || !p.IsExcluded("") || p.IsExcluded("frankfurter") || p.MaxAgeFor(FXGrainDay, time.Hour) != FXDailyMaxAge ||
		p.MaxAgeFor(FXGrainHour, time.Hour) != time.Hour {
		t.Errorf("FXReadPolicyFor(frankfurter) = %+v", p)
	}
}

// TestSelectFXFixing_HourlyRuleNeverBindsDailyRows: a daily row staged before the switch, effective earlier than the hourly
// vendor's newest bar, must not bind under the hourly rule; under the daily rule it does and the hourly bar does not.
func TestSelectFXFixing_HourlyRuleNeverBindsDailyRows(t *testing.T) {
	cutoff := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	rows := []FXFixing{
		{Ticker: "EUR", Grain: FXGrainHour, BarEnd: cutoff.Add(-2 * time.Hour), RateUSD: "0.95", Source: "massive"},
		{Ticker: "EUR", Grain: FXGrainDay, BarEnd: cutoff.Add(-20 * time.Hour), BindsAt: cutoff.Add(-time.Hour), RateUSD: "0.91", Source: "frankfurter"},
		{Ticker: "KYD", Grain: FXGrainDay, BarEnd: cutoff.Add(12 * time.Hour), BindsAt: cutoff.Add(-12 * time.Hour), RateUSD: "0.83", Source: "fx-peg"},
		{Ticker: "ANG", Grain: FXGrainDay, BarEnd: cutoff.Add(12 * time.Hour), BindsAt: cutoff.Add(-12 * time.Hour), RateUSD: "1.79", Source: "fx-peg+fx-peg"},
	}
	for _, tc := range []struct {
		policy FXReadPolicy
		ticker string
		want   string
	}{
		{FXReadPolicy{}, "EUR", "massive"},
		{FXReadPolicy{}, "KYD", ""},
		{FXReadPolicy{}, "ANG", ""},
		{FXReadPolicyFor("frankfurter"), "ANG", "fx-peg+fx-peg"},
		{FXReadPolicyFor("frankfurter"), "EUR", "frankfurter"},
		{FXReadPolicyFor("frankfurter"), "KYD", "fx-peg"},
	} {
		var held []FXFixing
		for _, r := range rows {
			if r.Ticker == tc.ticker {
				held = append(held, r)
			}
		}
		got, _ := tc.policy.SelectFXFixing(held, cutoff, 24*time.Hour)
		if got.Source != tc.want {
			t.Errorf("policy %+v, %s: bound %q, want %q", tc.policy, tc.ticker, got.Source, tc.want)
		}
	}
}
