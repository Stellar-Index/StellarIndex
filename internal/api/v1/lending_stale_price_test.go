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

// Which reserve prices the stale-price fixture's reader marks stale.
const (
	staleNone = iota
	staleOne  // the middle reserve only
	staleAll
)

// stalePricePool is one pool with three reserves, over a lake watermark closed lakeAge ago: A (1 token supplied, 0.5
// borrowed, at $2), B (500 supplied, 100 borrowed, at $3) and C (8 supplied, 5 borrowed, at $1).
func stalePricePool(t *testing.T, lakeAge time.Duration, which int) (pool string, assets []string, srv *v1.Server) {
	t.Helper()
	pool = mkCStrkey(t, 40)
	assets = []string{mkCStrkey(t, 41), mkCStrkey(t, 42), mkCStrkey(t, 43)}
	reserve := func(asset string, supplied, borrowed int64) clickhouse.BlendReserveState {
		return clickhouse.BlendReserveState{
			Pool: pool, Asset: asset, Decimals: 7, DecimalsFound: true,
			Metrics: blend.ReserveMetrics{SuppliedUnderlying: big.NewInt(supplied), BorrowedUnderlying: big.NewInt(borrowed)},
		}
	}
	stale := map[string]bool{}
	for i, a := range assets {
		stale[a] = which == staleAll || (which == staleOne && i == 1)
	}
	srv = v1.New(v1.Options{
		Explorer: &stubExplorerReader{reserves: []clickhouse.BlendReserveState{
			reserve(assets[0], 10_000_000, 5_000_000), reserve(assets[1], 5_000_000_000, 1_000_000_000), reserve(assets[2], 80_000_000, 50_000_000),
		}},
		Lending:       &stubLendingReader{assets: assets, pools: []timescale.BlendPoolSummary{{Pool: pool}}},
		Prices:        &assetKeyedPriceReader{usd: map[string]string{assets[0]: "2", assets[1]: "3", assets[2]: "1"}, stale: stale},
		LakeWatermark: &wmStub{ledger: 63_500_000, closedAt: time.Now().Add(-lakeAge)},
	})
	return pool, assets, srv
}

// A stale reserve price is disclosed on its row and leaves the row out of tvl_usd, which is then a lower bound, even when
// nothing is left to sum. flags.stale is the lake's, or the pool's whole valuation resting on stale prices.
func TestLendingPoolReserves_StalePriceIsExcludedNotEnvelopeStale(t *testing.T) {
	cases := []struct {
		name              string
		lakeAge           time.Duration
		which             int
		wantStale, wantLB bool
		wantTVL           string
	}{
		{"fresh lake, fresh prices", 0, staleNone, false, false, "1510.00"},
		{"fresh lake, one of three prices stale", 0, staleOne, false, true, "10.00"},
		{"fresh lake, every price stale", 0, staleAll, true, true, "<nil>"},
		{"stale lake", 10 * time.Minute, staleNone, true, false, "1510.00"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pool, assets, srv := stalePricePool(t, tc.lakeAge, tc.which)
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
				wantStale := tc.which == staleAll || (tc.which == staleOne && rv.Asset == assets[1])
				if rv.PriceStale != wantStale || rv.PriceUSD == nil || rv.SuppliedUSD == nil {
					t.Errorf("row %+v: want its display-only USD and price served with price_stale=%v", rv, wantStale)
				}
			}
		})
	}
}

// The pool list's summary and envelope follow the reserves view: a stale-priced reserve is out of every USD figure, which
// is then a lower bound even when null, and flags.stale fires for a stale lake or a wholly stale-priced pool.
func TestLendingPools_StalePriceIsExcludedNotEnvelopeStale(t *testing.T) {
	cases := []struct {
		name      string
		lakeAge   time.Duration
		which     int
		wantStale bool
		check     func(s *v1.LendingPoolSummary) bool
	}{
		{"fresh lake, one stale", 0, staleOne, false, func(s *v1.LendingPoolSummary) bool {
			return strOrNil(s.TVLUSD) == "10.00" && s.LowerBound && strOrNil(s.BorrowedUSD) == "6.00" && s.BorrowedLowerBound &&
				s.PricedReserveCount == 2 && s.UtilizationPct != nil && *s.UtilizationPct == 60
		}},
		{"stale lake, one stale", 10 * time.Minute, staleOne, true, func(s *v1.LendingPoolSummary) bool {
			return strOrNil(s.TVLUSD) == "10.00" && s.LowerBound && s.BorrowedLowerBound
		}},
		{"fresh lake, every price stale", 0, staleAll, true, func(s *v1.LendingPoolSummary) bool {
			return s.TVLUSD == nil && s.LowerBound && s.BorrowedUSD == nil && s.BorrowedLowerBound && s.PricedReserveCount == 0
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, _, srv := stalePricePool(t, tc.lakeAge, tc.which)
			l := pollPoolsList(t, httpTestServer(t, srv).URL, noPending)
			if l.flags.Stale != tc.wantStale {
				t.Errorf("flags.stale = %v, want %v", l.flags.Stale, tc.wantStale)
			}
			if len(l.rows) != 1 || l.rows[0].Summary == nil {
				t.Fatalf("rows = %+v", l.rows)
			}
			if s := l.rows[0].Summary; s.ReserveCount != 3 || !tc.check(s) {
				t.Errorf("summary = %+v (tvl %s, borrowed %s)", s, strOrNil(s.TVLUSD), strOrNil(s.BorrowedUSD))
			}
		})
	}
}

// protocolsEnvelope reads /v1/lending/protocols with its flags.
func protocolsEnvelope(t *testing.T, base string) ([]v1.LendingProtocolStats, v1.Flags) {
	t.Helper()
	resp := mustGet(t, base+"/v1/lending/protocols")
	var body struct {
		Data  []v1.LendingProtocolStats `json:"data"`
		Flags v1.Flags                  `json:"flags"`
	}
	mustDecode(t, resp, &body)
	if len(body.Data) != 2 {
		t.Fatalf("%d protocols, want 2", len(body.Data))
	}
	return body.Data, body.Flags
}

// Protocol totals leave a stale-priced reserve out and name it price_stale; the envelope is not stale. Rates rows and top
// accounts read the same reserve view and keep treating its price as stale.
func TestLendingProtocols_StalePriceIsExcludedNotEnvelopeStale(t *testing.T) {
	f := newProtocolsServer(t, protocolsCase{clean: true, staleAssets: map[string]bool{"native": true}})
	base := httpTestServer(t, f.srv).URL
	stats, flags := protocolsEnvelope(t, base)
	if flags.Stale {
		t.Error("flags.stale = true for one stale reserve price over a current lake")
	}
	blendStats := stats[0]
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

// Every price the response serves stale (each reserve and both protocol tokens): the totals are null lower bounds naming each
// reserve, and the envelope is stale. One fresh token price alone keeps the envelope fresh: every stale price is on its object.
func TestLendingProtocols_EveryPriceStaleIsStale(t *testing.T) {
	ids := newRatesFixture(t) // the fixture's asset ids, to mark each reserve's price stale
	reserves := map[string]bool{"native": true, ids.otherToken: true, ids.usdc: true, blntAssetID: true}
	f := newProtocolsServer(t, protocolsCase{clean: true, staleAssets: reserves})
	if _, flags := protocolsEnvelope(t, httpTestServer(t, f.srv).URL); flags.Stale {
		t.Error("flags.stale = true with the BLND price fresh")
	}
	all := map[string]bool{blndAssetID: true}
	for k := range reserves {
		all[k] = true
	}
	f = newProtocolsServer(t, protocolsCase{clean: true, staleAssets: all})
	stats, flags := protocolsEnvelope(t, httpTestServer(t, f.srv).URL)
	if !flags.Stale {
		t.Error("flags.stale = false with every price stale")
	}
	b := stats[0]
	if b.TotalSuppliedUSD != nil || b.TotalBorrowedUSD != nil || b.AvailableUSD != nil || !b.LowerBound {
		t.Errorf("blend totals %s/%s/%s lower_bound=%v, want null lower bounds", strOrNil(b.TotalSuppliedUSD),
			strOrNil(b.TotalBorrowedUSD), strOrNil(b.AvailableUSD), b.LowerBound)
	}
	for _, pool := range []string{f.activePool, f.frozenPool} {
		for _, rv := range getReserves(t, f.srv, pool).Reserves {
			if rv.PriceUSD != nil && !hasProtocolExclusion(b.Excluded, "reserve", pool, rv.Asset, "price_stale") {
				t.Errorf("reserve %s/%s not named price_stale: %+v", pool, rv.Asset, b.Excluded)
			}
		}
	}
}

// supplied_usd ordering ranks a stale-priced row with the unpriced rows: after every row valued at a fresh price.
func TestLendingRates_StalePriceSortsAsUnpriced(t *testing.T) {
	f := newProtocolsServer(t, protocolsCase{clean: true, staleAssets: map[string]bool{"native": true}})
	rates, _ := getRates(t, httpTestServer(t, f.srv).URL, "?sort=supplied_usd")
	rows := rates.Data.Rates
	seenUnranked, stale := false, 0
	for _, r := range rows {
		ranked := r.SuppliedUSD != nil && !r.PriceStale
		if r.PriceStale {
			stale++
		}
		if ranked && seenUnranked {
			t.Fatalf("a fresh-valued row sorts after a stale or unpriced one: %+v", rows)
		}
		seenUnranked = seenUnranked || !ranked
	}
	if stale == 0 {
		t.Fatalf("fixture has no stale-priced row: %+v", rows)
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
