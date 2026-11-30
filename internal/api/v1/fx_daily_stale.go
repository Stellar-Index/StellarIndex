package v1

import (
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/storage/timescale"
)

// fxDailyStaleGrace is how far past its next expected publication a daily reference rate may still be bound before it is stale.
const fxDailyStaleGrace = 6 * time.Hour

// fxDailyStale reports whether a daily-primary leg bound at e is stale: the next publication on its publisher's calendar, which
// takes effect as long after this row as the two value dates are apart, is more than [fxDailyStaleGrace] overdue at e − lag. A USD
// peg is never stale. A cross peg carries its anchor's provider and follows that calendar: the ECB series, the ECB standby and
// a peg on an ECB currency publish on TARGET business days; another central bank's series, or a peg on one, on weekdays (no
// per-bank holiday calendar is kept, so its holiday reads stale); the blend, or a peg on a blend or USD-peg anchor, every
// calendar day. A pure function of e and the row, so every region agrees. Legs without a basis (the hourly vendor) are judged
// by [fxFixingStale] alone.
func fxDailyStale(e time.Time, leg fxLeg) bool {
	if leg.basis == nil || leg.Source == fxPegSource {
		return false
	}
	day := leg.basis.valueDate
	var next time.Time
	switch {
	case leg.Provider == fxECBProvider || leg.Source == fxECBSource:
		next = nextTARGETDay(day)
	case leg.Provider != "":
		next = nextWeekday(day)
	default:
		next = day.AddDate(0, 0, 1)
	}
	return e.Add(-timescale.FXFixingLag).Sub(leg.Effective()) > next.Sub(day)+fxDailyStaleGrace
}

// nextWeekday is the first Monday-to-Friday day after day.
func nextWeekday(day time.Time) time.Time {
	next := day.AddDate(0, 0, 1)
	for next.Weekday() == time.Saturday || next.Weekday() == time.Sunday {
		next = next.AddDate(0, 0, 1)
	}
	return next
}

// Source and provider labels the daily calendar keys on (forex.PegSource, the ECB standby, the ECB provider series).
const (
	fxPegSource   = "fx-peg"
	fxECBSource   = "ecb"
	fxECBProvider = "ECB"
)

// nextTARGETDay is the first TARGET business day after day.
func nextTARGETDay(day time.Time) time.Time {
	next := day.AddDate(0, 0, 1)
	for !targetBusinessDay(next) {
		next = next.AddDate(0, 0, 1)
	}
	return next
}

// targetBusinessDay reports whether the ECB publishes reference rates on day: a weekday other than 1 January, Good Friday, Easter
// Monday, 1 May, 25 and 26 December.
func targetBusinessDay(day time.Time) bool {
	if wd := day.Weekday(); wd == time.Saturday || wd == time.Sunday {
		return false
	}
	y, m, d := day.Date()
	if (m == time.January && d == 1) || (m == time.May && d == 1) || (m == time.December && (d == 25 || d == 26)) {
		return false
	}
	easter := easterSunday(y)
	date := time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
	return !date.Equal(easter.AddDate(0, 0, -2)) && !date.Equal(easter.AddDate(0, 0, 1))
}

// easterSunday is the Gregorian Easter Sunday of year y (the anonymous Gregorian algorithm).
func easterSunday(y int) time.Time {
	a, b, c := y%19, y/100, y%100
	d, e := b/4, b%4
	g := (b - (b+8)/25 + 1) / 3
	h := (19*a + b - d - g + 15) % 30
	i, k := c/4, c%4
	l := (32 + 2*e + 2*i - h - k) % 7
	m := (a + 11*h + 22*l) / 451
	n := h + l - 7*m + 114
	return time.Date(y, time.Month(n/31), n%31+1, 0, 0, 0, 0, time.UTC)
}
