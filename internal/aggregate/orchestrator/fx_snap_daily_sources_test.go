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
