package v1_test

import (
	"math/big"
	"net/http"
	"testing"
	"time"

	v1 "github.com/Stellar-Index/StellarIndex/internal/api/v1"
	"github.com/Stellar-Index/StellarIndex/internal/sources/blend"
	"github.com/Stellar-Index/StellarIndex/internal/storage/clickhouse"
	"github.com/Stellar-Index/StellarIndex/internal/storage/timescale"
)

// stalePricePool is one pool with a fresh-priced reserve (1 token supplied, 0.5 borrowed, at $2) and a stale-priced one
// (500 supplied, 100 borrowed, at $3), over a lake watermark closed lakeAge ago.
func stalePricePool(t *testing.T, lakeAge time.Duration, staleSecond bool) (pool, fresh, stale string, srv *v1.Server) {
	t.Helper()
	pool, fresh, stale = mkCStrkey(t, 40), mkCStrkey(t, 41), mkCStrkey(t, 42)
	reserve := func(asset string, supplied, borrowed int64) clickhouse.BlendReserveState {
		return clickhouse.BlendReserveState{
			Pool: pool, Asset: asset, Decimals: 7, DecimalsFound: true,
			Metrics: blend.ReserveMetrics{SuppliedUnderlying: big.NewInt(supplied), BorrowedUnderlying: big.NewInt(borrowed)},
		}
	}
	srv = v1.New(v1.Options{
		Explorer: &stubExplorerReader{reserves: []clickhouse.BlendReserveState{
			reserve(fresh, 10_000_000, 5_000_000), reserve(stale, 5_000_000_000, 1_000_000_000),
		}},
		Lending:       &stubLendingReader{assets: []string{fresh, stale}, pools: []timescale.BlendPoolSummary{{Pool: pool}}},
		Prices:        &assetKeyedPriceReader{usd: map[string]string{fresh: "2", stale: "3"}, stale: map[string]bool{stale: staleSecond}},
		LakeWatermark: &wmStub{ledger: 63_500_000, closedAt: time.Now().Add(-lakeAge)},
	})
	return pool, fresh, stale, srv
}

// A stale reserve price no longer marks the pool's data stale: the row keeps its price and price_stale, and tvl_usd leaves the
// row out as a lower bound. A stale lake still marks it stale.
func TestLendingPoolReserves_StalePriceIsExcludedNotEnvelopeStale(t *testing.T) {
	cases := []struct {
		name               string
		lakeAge            time.Duration
		stalePrice         bool
		wantStale, wantLB  bool
		wantTVL, wantPrice string
	}{
		{"fresh lake, fresh prices", 0, false, false, false, "1502.00", "3"},
		{"fresh lake, one stale price", 0, true, false, true, "2.00", "3"},
		{"stale lake", 10 * time.Minute, false, true, false, "1502.00", "3"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pool, _, stale, srv := stalePricePool(t, tc.lakeAge, tc.stalePrice)
			resp := mustGet(t, httpTestServer(t, srv).URL+"/v1/lending/pools/"+pool+"/reserves")
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status = %d", resp.StatusCode)
			}
			var body struct {
				Data  v1.LendingPoolReservesView `json:"data"`
				Flags v1.Flags                   `json:"flags"`
			}
			mustDecode(t, resp, &body)
			if body.Flags.Stale != tc.wantStale {
				t.Errorf("flags.stale = %v, want %v", body.Flags.Stale, tc.wantStale)
			}
			if strOrNil(body.Data.TVLUSD) != tc.wantTVL || body.Data.LowerBound != tc.wantLB {
				t.Errorf("tvl_usd = %s lower_bound = %v, want %s %v", strOrNil(body.Data.TVLUSD), body.Data.LowerBound, tc.wantTVL, tc.wantLB)
			}
			for _, rv := range body.Data.Reserves {
				if rv.Asset != stale {
					continue
				}
				if rv.PriceStale != tc.stalePrice || strOrNil(rv.PriceUSD) != tc.wantPrice || strOrNil(rv.SuppliedUSD) != "1500.00" {
					t.Errorf("stale-priced row = %+v, want its display-only $1500.00 at price 3 with price_stale=%v", rv, tc.stalePrice)
				}
			}
		})
	}
}

// The pool list's summary and envelope follow the reserves view: a stale-priced reserve is out of every USD figure, and
// only a stale lake marks the list stale.
func TestLendingPools_StalePriceIsExcludedNotEnvelopeStale(t *testing.T) {
	for name, lakeAge := range map[string]time.Duration{"fresh lake": 0, "stale lake": 10 * time.Minute} {
		t.Run(name, func(t *testing.T) {
			_, _, _, srv := stalePricePool(t, lakeAge, true)
			l := pollPoolsList(t, httpTestServer(t, srv).URL, noPending)
			if l.flags.Stale != (lakeAge > 0) {
				t.Errorf("flags.stale = %v, want %v", l.flags.Stale, lakeAge > 0)
			}
			if len(l.rows) != 1 || l.rows[0].Summary == nil {
				t.Fatalf("rows = %+v", l.rows)
			}
			s := l.rows[0].Summary
			if strOrNil(s.TVLUSD) != "2.00" || !s.LowerBound || strOrNil(s.BorrowedUSD) != "1.00" || !s.BorrowedLowerBound ||
				s.PricedReserveCount != 1 || s.ReserveCount != 2 || s.UtilizationPct == nil || *s.UtilizationPct != 50 {
				t.Errorf("summary = %+v, want the fresh reserve alone as lower bounds", s)
			}
		})
	}
}

// Protocol totals leave a stale-priced reserve out and name it price_stale; the envelope is not stale. Rates rows and top
// accounts read the same reserve view and keep treating its price as stale.
func TestLendingProtocols_StalePriceIsExcludedNotEnvelopeStale(t *testing.T) {
	f := newProtocolsServer(t, protocolsCase{clean: true, staleAssets: map[string]bool{"native": true}})
	base := httpTestServer(t, f.srv).URL
	resp := mustGet(t, base+"/v1/lending/protocols")
	var body struct {
		Data  []v1.LendingProtocolStats `json:"data"`
		Flags v1.Flags                  `json:"flags"`
	}
	mustDecode(t, resp, &body)
	if len(body.Data) != 2 || body.Flags.Stale {
		t.Fatalf("%d protocols, flags.stale = %v; want two entries and flags.stale false", len(body.Data), body.Flags.Stale)
	}
	blendStats := body.Data[0]
	if !blendStats.LowerBound || !hasProtocolExclusion(blendStats.Excluded, "reserve", f.activePool, f.xlmSAC, "price_stale") ||
		!hasProtocolExclusion(blendStats.Excluded, "reserve", f.frozenPool, f.xlmSAC, "price_stale") {
		t.Errorf("blend = %+v, want lower_bound and both XLM reserves excluded as price_stale", blendStats)
	}
	supplied, borrowed, skipped := new(big.Rat), new(big.Rat), 0
	for _, pool := range []string{f.activePool, f.frozenPool} {
		for _, rv := range getReserves(t, f.srv, pool).Reserves {
			if rv.PriceStale {
				skipped++
				continue
			}
			s, _ := new(big.Rat).SetString(strOrNil(rv.SuppliedUSD))
			b, _ := new(big.Rat).SetString(strOrNil(rv.BorrowedUSD))
			supplied.Add(supplied, s)
			borrowed.Add(borrowed, b)
		}
	}
	if skipped != 2 || strOrNil(blendStats.TotalSuppliedUSD) != supplied.FloatString(2) || strOrNil(blendStats.TotalBorrowedUSD) != borrowed.FloatString(2) {
		t.Errorf("totals %s/%s, want %s/%s over the %d fresh-priced rows", strOrNil(blendStats.TotalSuppliedUSD),
			strOrNil(blendStats.TotalBorrowedUSD), supplied.FloatString(2), borrowed.FloatString(2), skipped)
	}
	rates, _ := getRates(t, base, "")
	if r, ok := findRate(rates.Data.Rates, f.activePool, f.xlmSAC); !ok || !r.PriceStale || r.SuppliedUSD == nil {
		t.Errorf("rates XLM row = %+v, want its USD served with price_stale", r)
	}
}

// Top accounts value positions at the reserve view's price, so a stale reserve price still marks that response stale.
func TestLendingTopAccounts_StaleReservePriceStaysStale(t *testing.T) {
	pool, _, _, ex, _ := topAccountsFixture(t)
	for name, stale := range map[string]bool{"fresh price": false, "stale price": true} {
		srv := v1.New(v1.Options{
			Explorer: ex, Lending: &stubLendingReader{assets: ex.positions.Reserves},
			Prices: &stubPriceReader{
				snapshots: map[string]v1.PriceSnapshot{"native/fiat:USD": {Price: "2"}},
				stale:     map[string]bool{"native/fiat:USD": stale},
			},
		})
		if _, flags := getTopAccounts(t, srv, pool, "?side=supply", http.StatusOK); flags.Stale != stale {
			t.Errorf("%s: flags.stale = %v, want %v", name, flags.Stale, stale)
		}
	}
}
