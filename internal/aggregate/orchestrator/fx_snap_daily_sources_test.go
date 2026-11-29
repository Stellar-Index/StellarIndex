package orchestrator

import (
	"testing"
	"time"
)

// TestFXSnapRejection_DailyPrimarySourcesStayOut: fx_quotes rows a history backfill labelled frankfurter-historical exist today;
// under the hourly primary a snap from them, alone or joined to a peg, is refused by the source-class rule.
func TestFXSnapRejection_DailyPrimarySourcesStayOut(t *testing.T) {
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	for _, src := range []string{"frankfurter-historical", "frankfurter", "fx-peg", "frankfurter-historical+fx-peg"} {
		if got := fxSnapRejection(now, now.Add(-time.Hour), src, 76*time.Hour); got == "" {
			t.Errorf("fxSnapRejection(%q) admitted the snap", src)
		}
	}
	if got := fxSnapRejection(now, now.Add(-time.Hour), "massive", 76*time.Hour); got != "" {
		t.Errorf("massive snap refused: %s", got)
	}
}

// TestFXSnapRejection_EasterGap: over Easter the newest daily fix is Thursday's, 95 h old on Monday afternoon. A daily primary row
// is not stale until 124 h; an hourly row still is at 76 h.
func TestFXSnapRejection_EasterGap(t *testing.T) {
	thu := time.Date(2026, 4, 2, 16, 0, 0, 0, time.UTC)
	mon := time.Date(2026, 4, 6, 15, 0, 0, 0, time.UTC)
	for _, src := range []string{"frankfurter", "frankfurter+fx-peg"} {
		if got := fxSnapRejection(mon, thu, src, 76*time.Hour); got == "fx_stale" {
			t.Errorf("%s: Thursday's fix refused as stale on Easter Monday", src)
		}
		if got := fxSnapRejection(thu.Add(125*time.Hour), thu, src, 76*time.Hour); got != "fx_stale" {
			t.Errorf("%s at 125 h = %q, want fx_stale", src, got)
		}
	}
	for _, src := range []string{"massive", "ecb", "massive+fx-peg"} {
		if got := fxSnapRejection(mon, thu, src, 76*time.Hour); got != "fx_stale" {
			t.Errorf("%s at 95 h = %q, want fx_stale (the 76 h limit is unchanged)", src, got)
		}
	}
}
