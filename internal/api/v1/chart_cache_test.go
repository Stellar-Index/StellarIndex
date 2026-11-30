package v1_test

import (
	"math/big"
	"net/http"
	"testing"

	v1 "github.com/Stellar-Index/StellarIndex/internal/api/v1"
	"github.com/Stellar-Index/StellarIndex/internal/canonical"
	"github.com/Stellar-Index/StellarIndex/internal/storage/timescale"
)

// TestChartCache_ReplaysAPriceSeriesNotAMarketCap: through the real handler a repeated price series is replayed without a
// read, while market_cap, which judges liquidity and supply as they stand, reads every time.
func TestChartCache_ReplaysAPriceSeriesNotAMarketCap(t *testing.T) {
	usdc := installUSDCSACRegistry(t)
	sup := &stubSupplyLooker{}
	for n := 41; n >= 0; n-- {
		sup.daily = append(sup.daily, timescale.SupplyDayPoint{Bucket: holedDay(n), Circulating: big.NewInt(1_000_0000000)})
	}
	store := holedFlagshipStore()
	ts := httpTestServer(t, v1.New(v1.Options{
		Clock:              holedClock,
		History:            store,
		Supply:             sup,
		USDPeggedClassics:  []canonical.Asset{usdc},
		VerifiedCurrencies: newTestCatalogue(t),
	}))

	first := mustGet(t, ts.URL+holedChartQ)
	reads := len(store.pointCalls)
	second := mustGet(t, ts.URL+holedChartQ+"&b=buildnonce")
	if first.StatusCode != http.StatusOK || second.StatusCode != http.StatusOK {
		t.Fatalf("status %d / %d, want 200", first.StatusCode, second.StatusCode)
	}
	if got := second.Header.Get("X-Stellarindex-Cache"); got != "HIT" || len(store.pointCalls) != reads {
		t.Errorf("repeat read: cache=%q, %d more store reads; want a replay with none", got, len(store.pointCalls)-reads)
	}

	getChart(t, ts.URL+holedChartQ+"&price_type=market_cap")
	reads = len(store.pointCalls)
	resp := mustGet(t, ts.URL+holedChartQ+"&price_type=market_cap")
	if resp.Header.Get("X-Stellarindex-Cache") == "HIT" || len(store.pointCalls) == reads {
		t.Errorf("market_cap replayed (%d more store reads), want it built every time", len(store.pointCalls)-reads)
	}
}
