package aggregate

import (
	"math/big"
	"testing"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/cachekeys"
	"github.com/Stellar-Index/StellarIndex/internal/canonical"
)

// ServedCoverage follows the route that priced the composite: a truncated leg on a route the router did not serve does not mark it,
// one on the served route does (latest covered_from), and an unknown served leg makes it unknown.
func TestServedCoverage_FollowsTheServedRoute(t *testing.T) {
	asset := func(code string) canonical.Asset {
		a, err := canonical.NewCryptoAsset(code)
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	a, b, c, d := asset("BTC"), asset("ETH"), asset("USDT"), asset("XLM")
	t1 := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
	t2 := t1.Add(time.Minute)
	complete := &cachekeys.WindowCoverage{}
	trunc := func(at time.Time) *cachekeys.WindowCoverage {
		return &cachekeys.WindowCoverage{Truncated: true, CoveredFrom: at}
	}
	for _, tc := range []struct {
		name        string
		ab, bc, ad  *cachekeys.WindowCoverage
		wantTrunc   bool
		wantFrom    time.Time
		wantUnknown bool
	}{
		{"unserved route truncated", complete, complete, trunc(t2), false, time.Time{}, false},
		{"served leg truncated", trunc(t1), trunc(t2), trunc(t2), true, t2, false},
		{"served leg unknown", complete, nil, complete, false, time.Time{}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			edges, err := BuildEdges([]Quote{
				{Pair: canonical.Pair{Base: a, Quote: b}, Price: big.NewRat(2, 1), Confidence: 0.9, Coverage: tc.ab},
				{Pair: canonical.Pair{Base: b, Quote: c}, Price: big.NewRat(3, 1), Confidence: 0.9, Coverage: tc.bc},
				{Pair: canonical.Pair{Base: a, Quote: d}, Price: big.NewRat(1, 1), Confidence: 0.5, Coverage: tc.ad},
				{Pair: canonical.Pair{Base: d, Quote: c}, Price: big.NewRat(5, 1), Confidence: 0.5, Coverage: complete},
			})
			if err != nil {
				t.Fatal(err)
			}
			composite, _, _, _, _, _, _, err := CombineRoutes(edges, a, c, 2, 0)
			if err != nil || composite.Cmp(big.NewRat(6, 1)) != 0 {
				t.Fatalf("composite = %v (%v), want 6 via the 0.9 route", composite, err)
			}
			got := ServedCoverage(edges, a, c, 2, 0, composite)
			switch {
			case tc.wantUnknown:
				if got != nil {
					t.Errorf("coverage = %+v, want unknown", got)
				}
			case got == nil || got.Truncated != tc.wantTrunc || !got.CoveredFrom.Equal(tc.wantFrom):
				t.Errorf("coverage = %+v, want truncated=%v from %s", got, tc.wantTrunc, tc.wantFrom)
			}
		})
	}
}
