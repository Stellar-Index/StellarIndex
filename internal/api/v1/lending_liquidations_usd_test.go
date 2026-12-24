package v1_test

import (
	"context"
	"net/http"
	"testing"
	"time"

	v1 "github.com/Stellar-Index/StellarIndex/internal/api/v1"
	"github.com/Stellar-Index/StellarIndex/internal/canonical"
	"github.com/Stellar-Index/StellarIndex/internal/storage/timescale"
)

// liqWindowReader serves only the points inside the [from, to) it is asked for, as the store does.
type liqWindowReader struct {
	*stubHistoryReader
}

func (r liqWindowReader) HistoryPointsInRange(_ context.Context, _ canonical.Pair, _ string, from, to time.Time, _ int) ([]v1.HistoryPoint, error) {
	var out []v1.HistoryPoint
	for _, p := range r.points {
		if !p.Bucket.Before(from) && (to.IsZero() || p.Bucket.Before(to)) {
			out = append(out, p)
		}
	}
	return out, nil
}

// TestLendingPoolLiquidations_ReadReachesOldestFill: on a page whose fills are ten days apart, each is valued at its own time's price, so
// the page's one read must start before the oldest fill and end after the newest, whichever comes first in the page.
func TestLendingPoolLiquidations_ReadReachesOldestFill(t *testing.T) {
	deep, vol := mkCStrkey(t, 4), "1000"
	at := []time.Time{time.Now().UTC().Add(-72 * time.Hour).Truncate(time.Second), time.Now().UTC().Add(-312 * time.Hour).Truncate(time.Second)}
	price, want := []string{"0.50", "0.25"}, []string{"50.00", "25.00"}
	var pts []v1.HistoryPoint
	var fills []timescale.LendingLiquidationFill
	for i, ts := range at {
		pts = append([]v1.HistoryPoint{{Bucket: ts.Add(-2 * time.Hour).Truncate(time.Hour), VWAP: price[i], VolumeUSD: &vol, Sources: []string{"soroswap"}}}, pts...)
		fills = append(fills, timescale.LendingLiquidationFill{
			LendingEventPos: timescale.LendingEventPos{Ts: ts, Ledger: uint32(100 - i), TxHash: []string{liqTxA, liqTxB}[i]},
			User:            mkCStrkey(t, 6), Filler: mkCStrkey(t, 7), FillPercent: "100", HasAmounts: true,
			Lot: map[string]string{deep: "1000000000"}, Bid: map[string]string{deep: "1000000000"},
		})
	}
	for name, order := range map[string][]int{"newest first": {0, 1}, "oldest first": {1, 0}} {
		t.Run(name, func(t *testing.T) {
			ts := startHTTPTest(t, v1.New(v1.Options{
				Explorer: liqRouteExplorer{&stubExplorerReader{}}, VerifiedCurrencies: newTestCatalogue(t),
				Lending: &stubLiquidationReader{fills: []timescale.LendingLiquidationFill{fills[order[0]], fills[order[1]]}},
				History: liqWindowReader{&stubHistoryReader{points: pts, twapPoints: pts}},
			}).Handler())
			status, body := fetch(t, ts.URL+"/v1/lending/pools/"+liqTestPool+"/liquidations?limit=2")
			if status != http.StatusOK {
				t.Fatalf("status %d: %s", status, body)
			}
			got, _ := decodeMap(t, body)["data"].(map[string]any)["liquidations"].([]any)
			if len(got) != 2 {
				t.Fatalf("liquidations = %v, want 2", got)
			}
			for i, row := range got {
				if f := row.(map[string]any); f["lot_usd"] != want[order[i]] || f["bid_usd"] != want[order[i]] {
					t.Errorf("fill %d: lot_usd %v bid_usd %v, want %s", i, f["lot_usd"], f["bid_usd"], want[order[i]])
				}
			}
		})
	}
}
