package v1

import (
	"testing"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/storage/timescale"
)

func TestFXDailyStale(t *testing.T) {
	day := func(s string) time.Time {
		d, err := time.Parse(time.DateOnly, s)
		if err != nil {
			t.Fatal(err)
		}
		return d.UTC()
	}
	leg := func(source, provider, value string, effective time.Time) fxLeg {
		d := day(value)
		return fxLeg{
			FXFixingBinding: timescale.FXFixingBinding{
				FXFixing:   timescale.FXFixing{Grain: timescale.FXGrainDay, BarStart: d, BarEnd: effective, BindsAt: effective, Source: source, Provider: provider},
				Resolution: timescale.FXResolutionDaily,
			},
			basis: &fxBasis{valueDate: d, kind: fxRateKindReference, confidence: "normal"},
		}
	}
	ecb := func(value string) fxLeg { return leg("frankfurter", "ECB", value, day(value).Add(16*time.Hour)) }
	bank := func(value string) fxLeg { return leg("frankfurter", "BCCCD", value, day(value).Add(14*time.Hour)) }
	blend := leg("frankfurter", "", "2026-11-25", day("2026-11-27")) // binds at d + 24 h + 24 h settle
	// at is the bucket end whose cutoff (E − lag) sits h after the leg's effective time.
	at := func(l fxLeg, h time.Duration) time.Time { return l.Effective().Add(timescale.FXFixingLag + h) }
	hourly := leg("massive", "", "2026-11-25", day("2026-11-26"))
	hourly.basis = nil

	cases := []struct {
		name string
		e    time.Time
		leg  fxLeg
		want bool
	}{
		{"blend, next day's row 5h overdue", at(blend, 29*time.Hour), blend, false},
		{"blend, next day's row 7h overdue", at(blend, 31*time.Hour), blend, true},
		{"ECB Wednesday, Thursday's fix 6h overdue", at(ecb("2026-11-25"), 30*time.Hour), ecb("2026-11-25"), false},
		{"ECB Wednesday, Thursday's fix 7h overdue", at(ecb("2026-11-25"), 31*time.Hour), ecb("2026-11-25"), true},
		{"ECB Friday over the weekend", at(ecb("2026-11-27"), 3*24*time.Hour+5*time.Hour), ecb("2026-11-27"), false},
		{"ECB Friday, Monday's fix 7h overdue", at(ecb("2026-11-27"), 3*24*time.Hour+7*time.Hour), ecb("2026-11-27"), true},
		{"ECB Maundy Thursday over Easter", at(ecb("2026-04-02"), 5*24*time.Hour+5*time.Hour), ecb("2026-04-02"), false},
		{"ECB Maundy Thursday, Tuesday's fix 7h overdue", at(ecb("2026-04-02"), 5*24*time.Hour+7*time.Hour), ecb("2026-04-02"), true},
		{"ECB Christmas Eve over Christmas", at(ecb("2026-12-24"), 4*24*time.Hour+5*time.Hour), ecb("2026-12-24"), false},
		{"ECB standby row follows TARGET", at(leg("ecb", "", "2026-11-27", day("2026-11-27").Add(16*time.Hour)), 3*24*time.Hour), leg("ecb", "", "2026-11-27", day("2026-11-27").Add(16*time.Hour)), false},
		{"peg on an ECB currency follows TARGET", at(leg("frankfurter+fx-peg", "ECB", "2026-11-27", day("2026-11-27").Add(16*time.Hour)), 3*24*time.Hour), leg("frankfurter+fx-peg", "ECB", "2026-11-27", day("2026-11-27").Add(16*time.Hour)), false},
		{"peg on another bank's currency, Monday's row 7h overdue", at(leg("frankfurter+fx-peg", "BCCCD", "2026-11-27", day("2026-11-27").Add(14*time.Hour)), 3*24*time.Hour+7*time.Hour), leg("frankfurter+fx-peg", "BCCCD", "2026-11-27", day("2026-11-27").Add(14*time.Hour)), true},
		{"peg on a blend currency, Saturday's row 7h overdue", at(leg("frankfurter+fx-peg", "", "2026-11-27", day("2026-11-27").Add(14*time.Hour)), 31*time.Hour), leg("frankfurter+fx-peg", "", "2026-11-27", day("2026-11-27").Add(14*time.Hour)), true},
		{"USD peg is never stale", at(leg("fx-peg", "", "2026-11-20", day("2026-11-20")), 120*time.Hour), leg("fx-peg", "", "2026-11-20", day("2026-11-20")), false},
		{"no basis: the hourly-vendor rule applies alone", at(hourly, 100*time.Hour), hourly, false},
		{"central bank Friday over the weekend", at(bank("2026-11-27"), 3*24*time.Hour+5*time.Hour), bank("2026-11-27"), false},
		{"central bank Friday, Monday's row 7h overdue", at(bank("2026-11-27"), 3*24*time.Hour+7*time.Hour), bank("2026-11-27"), true},
		{"central bank Wednesday, Thursday's row 5h overdue", at(bank("2026-11-25"), 29*time.Hour), bank("2026-11-25"), false},
		{"central bank Wednesday, Thursday's row 7h overdue", at(bank("2026-11-25"), 31*time.Hour), bank("2026-11-25"), true},
	}
	for _, tc := range cases {
		if got := fxDailyStale(tc.e, tc.leg); got != tc.want {
			t.Errorf("%s: stale = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestTARGETCalendar(t *testing.T) {
	for y, want := range map[int]string{2024: "2024-03-31", 2025: "2025-04-20", 2026: "2026-04-05", 2027: "2027-03-28"} {
		if got := easterSunday(y).Format(time.DateOnly); got != want {
			t.Errorf("easterSunday(%d) = %s, want %s", y, got, want)
		}
	}
	for d, want := range map[string]bool{
		"2026-04-03": false, "2026-04-06": false, "2026-04-07": true, "2026-05-01": false, "2026-12-25": false,
		"2026-12-26": false, "2027-01-01": false, "2026-11-28": false, "2026-11-30": true,
	} {
		day, _ := time.Parse(time.DateOnly, d)
		if got := targetBusinessDay(day); got != want {
			t.Errorf("targetBusinessDay(%s) = %v, want %v", d, got, want)
		}
	}
}
