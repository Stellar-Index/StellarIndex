package external

import (
	"slices"
	"testing"
)

// TestFXSources_Pinned: the FX source class decides which fx_quotes and fx_fixings rows a reference snap admits. A daily-primary
// source joins it only with the switch that writes it, so until then the set is exactly the hourly vendor, its trade-feed FX
// peer and the ECB standby.
func TestFXSources_Pinned(t *testing.T) {
	if got, want := FXSources(), []string{"ecb", "exchangeratesapi", "massive"}; !slices.Equal(got, want) {
		t.Fatalf("FXSources() = %v, want %v", got, want)
	}
	for _, s := range []string{"frankfurter", "frankfurter-historical", "fx-peg"} {
		if IsFXSource(s) {
			t.Errorf("IsFXSource(%q) = true before the daily primary writes it", s)
		}
	}
}
