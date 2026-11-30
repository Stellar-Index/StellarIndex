package external

import (
	"slices"
	"testing"
)

// TestFXSources_Pinned: the FX source class decides which fx_quotes and fx_fixings rows a reference snap admits: the hourly
// vendor, its trade-feed FX peer, the ECB standby and the daily primary's live, history and peg labels.
func TestFXSources_Pinned(t *testing.T) {
	want := []string{"ecb", "exchangeratesapi", "frankfurter", "frankfurter-historical", "fx-peg", "massive"}
	if got := FXSources(); !slices.Equal(got, want) {
		t.Fatalf("FXSources() = %v, want %v", got, want)
	}
	for _, s := range []string{"frankfurter", "frankfurter-historical", "fx-peg"} {
		if m := Registry[s]; m.Credit == "" || m.IncludeInVWAP || m.AmountDecimals != 6 {
			t.Errorf("%s: %+v, want a credited, non-VWAP FX row at 6 decimals", s, m)
		}
	}
}
