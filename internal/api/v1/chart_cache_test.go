package v1_test

import (
	"io"
	"math/big"
	"net/http"
	"strings"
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

	assertSharedGrain(t, ts.URL, store)

	getChart(t, ts.URL+holedChartQ+"&price_type=market_cap")
	reads = len(store.pointCalls)
	resp := mustGet(t, ts.URL+holedChartQ+"&price_type=market_cap")
	if resp.Header.Get("X-Stellarindex-Cache") == "HIT" || len(store.pointCalls) == reads {
		t.Errorf("market_cap replayed (%d more store reads), want it built every time", len(store.pointCalls)-reads)
	}
}

// assertSharedGrain: 1y at 1m is coarsened to the 15m it shares with 1y at 15m, so the second is a byte-identical replay; 1y at
// 1h is served on its own grain and builds.
func assertSharedGrain(t *testing.T, base string, store *chartOHLCStore) {
	t.Helper()
	const yearQ = "/v1/chart?asset=native&quote=fiat:USD&timeframe=1y&granularity="
	read := func(gran string) (*http.Response, string) {
		resp := mustGet(t, base+yearQ+gran)
		defer func() { _ = resp.Body.Close() }()
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		return resp, string(body)
	}
	_, coarsened := read("1m")
	if !strings.Contains(coarsened, `"granularity":"15m"`) {
		t.Fatalf("1y at 1m not served at 15m: %s", coarsened)
	}
	reads := len(store.pointCalls)
	resp, body := read("15m")
	if resp.Header.Get("X-Stellarindex-Cache") != "HIT" || body != coarsened || len(store.pointCalls) != reads {
		t.Errorf("1y at 15m: cache=%q, %d store reads, same body %t; want a byte-identical replay of 1y at 1m",
			resp.Header.Get("X-Stellarindex-Cache"), len(store.pointCalls)-reads, body == coarsened)
	}
	resp, body = read("1h")
	if resp.Header.Get("X-Stellarindex-Cache") == "HIT" || len(store.pointCalls) == reads || !strings.Contains(body, `"granularity":"1h"`) {
		t.Errorf("1y at 1h shared the 15m entry (cache=%q), want its own build", resp.Header.Get("X-Stellarindex-Cache"))
	}
}
