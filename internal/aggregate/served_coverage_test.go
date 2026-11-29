package aggregate

import (
	"math/big"
	"math/rand"
	"testing"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/cachekeys"
	"github.com/Stellar-Index/StellarIndex/internal/canonical"
)

// ServedCoverage re-derives CombineRoutes' selection, so on random graphs whose every leg is complete it must always find a route
// that priced the served composite and call it complete; a nil here means the two selections drifted apart.
func TestServedCoverage_AgreesWithCombineRoutesSelection(t *testing.T) {
	var assets []canonical.Asset
	for _, code := range []string{"BTC", "ETH", "USDT", "XLM", "USDC"} {
		a, err := canonical.NewCryptoAsset(code)
		if err != nil {
			t.Fatal(err)
		}
		assets = append(assets, a)
	}
	rng := rand.New(rand.NewSource(7))
	confs := []float64{0.2, 0.5, 0.5, 0.9}
	checked := 0
	for i := 0; i < 2000; i++ {
		var quotes []Quote
		for a := 0; a < len(assets); a++ {
			for b := a + 1; b < len(assets); b++ {
				if rng.Intn(3) == 0 {
					continue
				}
				quotes = append(quotes, Quote{
					Pair:  canonical.Pair{Base: assets[a], Quote: assets[b]},
					Price: big.NewRat(int64(1+rng.Intn(50)), int64(1+rng.Intn(50))), Confidence: confs[rng.Intn(len(confs))],
					Coverage: &cachekeys.WindowCoverage{},
				})
			}
		}
		edges, err := BuildEdges(quotes)
		if err != nil {
			t.Fatal(err)
		}
		maxHops, minConf := 1+rng.Intn(3), confs[rng.Intn(len(confs))]
		composite, _, _, _, _, _, _, err := CombineRoutes(edges, assets[0], assets[1], maxHops, minConf)
		if err != nil {
			continue
		}
		checked++
		if got := ServedCoverage(edges, assets[0], assets[1], maxHops, minConf, composite); got == nil || got.Truncated {
			t.Fatalf("graph %d: ServedCoverage = %+v for served composite %v, want complete", i, got, composite)
		}
	}
	if checked < 500 {
		t.Fatalf("only %d graphs routed; the property is barely exercised", checked)
	}
}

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
