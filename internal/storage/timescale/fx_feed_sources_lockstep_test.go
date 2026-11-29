package timescale

import (
	"maps"
	"slices"
	"testing"

	"github.com/Stellar-Index/StellarIndex/internal/sources/external/forex"
)

// TestFXFeedSources_LockstepWithForex: the store keeps its own copy of the labels the forex worker writes (storage may not
// import the source packages), so it is pinned here to the worker's constants.
func TestFXFeedSources_LockstepWithForex(t *testing.T) {
	t.Parallel()
	daily := []string{forex.FrankfurterSource, forex.HistoricalSource, forex.PegSource}
	feed := append([]string{fxQuotesSourceLabel, forex.ECBProvider{}.Name()}, daily...)
	slices.Sort(daily)
	slices.Sort(feed)
	if got := slices.Sorted(maps.Keys(fxFeedSources)); !slices.Equal(got, feed) {
		t.Errorf("fxFeedSources = %v, want %v", got, feed)
	}
	if got := slices.Sorted(maps.Keys(fxDailySources)); !slices.Equal(got, daily) {
		t.Errorf("fxDailySources = %v, want %v", got, daily)
	}
}
