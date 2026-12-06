package timescale

import (
	"testing"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/aggregate/freeze"
)

func TestLapsedCloseTime(t *testing.T) {
	now := time.Date(2030, 1, 2, 12, 0, 0, 0, time.UTC)
	fired := now.Add(-30 * time.Hour)
	holdEnd := now.Add(-24 * time.Hour)
	for name, tc := range map[string]struct {
		ladder freeze.State
		want   time.Time
	}{
		"lapsed a day ago closes at its hold end plus grace": {
			freeze.State{FiredAt: fired, HoldUntil: holdEnd}, holdEnd.Add(freeze.DefaultLadderGrace),
		},
		"still inside its hold closes now":       {freeze.State{FiredAt: fired, HoldUntil: now.Add(time.Minute)}, now},
		"inside the grace closes now":            {freeze.State{FiredAt: fired, HoldUntil: now.Add(-time.Minute)}, now},
		"escalated closes now":                   {freeze.State{FiredAt: fired, HoldUntil: holdEnd, Escalated: true}, now},
		"no ladder closes now":                   {freeze.State{}, now},
		"a hold end before the fire is not used": {freeze.State{FiredAt: now.Add(-time.Hour), HoldUntil: holdEnd}, now},
	} {
		if got := lapsedCloseTime(tc.ladder, now); !got.Equal(tc.want) {
			t.Errorf("%s: closed at %v, want %v", name, got, tc.want)
		}
	}
}
