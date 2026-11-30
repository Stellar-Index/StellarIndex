package v1_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	v1 "github.com/Stellar-Index/StellarIndex/internal/api/v1"
	"github.com/Stellar-Index/StellarIndex/internal/sources/blend"
	"github.com/Stellar-Index/StellarIndex/internal/storage/clickhouse"
)

// archiveReserve marks one reserve of the rates fixture as served from a TTL-archived entry last written at ledger.
func archiveReserve(f protocolsFixture, pool, asset string, ledger uint32) {
	st := f.explorer.pools[pool]
	st.Reserves = slices.Clone(st.Reserves)
	for i := range st.Reserves {
		if st.Reserves[i].Asset == asset {
			// The ResData entry was written later than the archived ResConfig: the marker names the config's write.
			st.Reserves[i].Archived, st.Reserves[i].Ledger = true, ledger+500
			st.Reserves[i].ArchivedEntries, st.Reserves[i].ArchivedLedger = []string{clickhouse.ArchivedReserveConfig}, ledger
		}
	}
	f.explorer.pools[pool] = st
}

// rawReserves is a pool's /reserves body with each reserve row kept as the bytes the route wrote.
type rawReserves struct {
	TVLUSD     *string                    `json:"tvl_usd"`
	LowerBound bool                       `json:"lower_bound"`
	Omitted    []string                   `json:"omitted_reserves"`
	PoolConfig map[string]any             `json:"pool_config"`
	Reserves   []json.RawMessage          `json:"reserves"`
	byAsset    map[string]json.RawMessage `json:"-"`
}

func getRawReserves(t *testing.T, srv *v1.Server, pool string) rawReserves {
	t.Helper()
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/lending/pools/"+pool+"/reserves", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body)
	}
	var env struct{ Data rawReserves }
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatal(err)
	}
	env.Data.byAsset = map[string]json.RawMessage{}
	for _, r := range env.Data.Reserves {
		var row struct{ Asset string }
		if err := json.Unmarshal(r, &row); err != nil {
			t.Fatal(err)
		}
		env.Data.byAsset[row.Asset] = r
	}
	return env.Data
}

func rowFields(t *testing.T, raw json.RawMessage) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

// TestLendingArchivedReserve_CountedAndMarked: a reserve served from an archived entry enters the pool and protocol totals exactly
// as a live one does, carries archived and last_write_ledger, is not excluded, and a live row's bytes are unchanged.
func TestLendingArchivedReserve_CountedAndMarked(t *testing.T) {
	live := newProtocolsServer(t, protocolsCase{clean: true})
	arch := newProtocolsServer(t, protocolsCase{clean: true})
	archiveReserve(arch, arch.activePool, arch.xlmSAC, 12_345)

	liveStats, _ := getProtocols(t, live.srv)
	archStats, _ := getProtocols(t, arch.srv)
	l, a := liveStats[0], archStats[0]
	if strOrNil(a.TotalSuppliedUSD) != strOrNil(l.TotalSuppliedUSD) || strOrNil(a.TotalBorrowedUSD) != strOrNil(l.TotalBorrowedUSD) ||
		strOrNil(a.AvailableUSD) != strOrNil(l.AvailableUSD) || a.LowerBound != l.LowerBound || a.ReserveCount != l.ReserveCount {
		t.Errorf("archived totals %+v, want the live totals %+v", a, l)
	}
	if hasProtocolExclusion(a.Excluded, "reserve", arch.activePool, arch.xlmSAC, clickhouse.ReserveArchived) || len(a.Excluded) != 0 {
		t.Errorf("excluded = %+v, want nothing", a.Excluded)
	}

	lv, av := getRawReserves(t, live.srv, live.activePool), getRawReserves(t, arch.srv, arch.activePool)
	if strOrNil(av.TVLUSD) != strOrNil(lv.TVLUSD) || av.LowerBound != lv.LowerBound || len(av.Omitted) != 0 {
		t.Errorf("archived pool tvl=%v lower_bound=%v omitted=%v, want tvl %v", strOrNil(av.TVLUSD), av.LowerBound, av.Omitted, strOrNil(lv.TVLUSD))
	}
	row := rowFields(t, av.byAsset[arch.xlmSAC])
	if row["archived"] != true || row["last_write_ledger"] != float64(12_345) || row["supplied_usd"] != rowFields(t, lv.byAsset[live.xlmSAC])["supplied_usd"] {
		t.Errorf("archived row = %v, want archived at 12345 with the live row's supplied_usd", row)
	}
	if e, _ := row["archived_entries"].([]any); len(e) != 1 || e[0] != "reserve_config" {
		t.Errorf("archived_entries = %v, want [reserve_config]", row["archived_entries"])
	}
	if !bytes.Equal(av.byAsset[arch.otherToken], lv.byAsset[live.otherToken]) {
		t.Errorf("live row changed:\n got %s\nwant %s", av.byAsset[arch.otherToken], lv.byAsset[live.otherToken])
	}
	if _, ok := rowFields(t, lv.byAsset[live.xlmSAC])["archived"]; ok {
		t.Error("a live row carries archived")
	}
}

// TestLendingArchivedReserve_NeverRanksAsAYield: an archived reserve's APR is its last-touch stored rate, so its rate row is not
// obtainable and neither side ranks.
func TestLendingArchivedReserve_NeverRanksAsAYield(t *testing.T) {
	f := newProtocolsServer(t, protocolsCase{clean: true})
	archiveReserve(f, f.activePool, f.xlmSAC, 12_345)
	body, resp := getRates(t, httpTestServer(t, f.srv).URL, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	row, ok := findRate(body.Data.Rates, f.activePool, f.xlmSAC)
	if !ok || row.Obtainable || !slices.Contains(row.Exclusions, "reserve_archived") || row.SupplyAPR == nil {
		t.Fatalf("archived rate row = %+v, want its APR served but not obtainable (reserve_archived)", row)
	}
	for _, side := range []v1.LendingSideYield{row.Yield.Supply, row.Yield.Borrow} {
		if side.Rankable || !slices.Contains(side.RankableReasons, "reserve_archived") {
			t.Errorf("side = %+v, want unrankable for reserve_archived", side)
		}
	}
	frozen, _ := findRate(body.Data.Rates, f.frozenPool, f.xlmSAC)
	if slices.Contains(frozen.Exclusions, "reserve_archived") {
		t.Errorf("live row = %+v, want no archived exclusion", frozen)
	}
}

// TestLendingArchivedReserve_StalePriceStillExcludes: archival does not override the price rules.
func TestLendingArchivedReserve_StalePriceStillExcludes(t *testing.T) {
	f := newProtocolsServer(t, protocolsCase{clean: true, staleAssets: map[string]bool{"native": true}})
	archiveReserve(f, f.activePool, f.xlmSAC, 12_345)
	stats, _ := getProtocols(t, f.srv)
	if !hasProtocolExclusion(stats[0].Excluded, "reserve", f.activePool, f.xlmSAC, "price_stale") || !stats[0].LowerBound {
		t.Errorf("excluded = %+v, want the archived reserve excluded as price_stale", stats[0].Excluded)
	}
	if hasProtocolExclusion(stats[0].Excluded, "reserve", f.activePool, f.xlmSAC, clickhouse.ReserveArchived) {
		t.Errorf("excluded = %+v, want no reserve_archived", stats[0].Excluded)
	}
}

// TestLendingArchivedReserve_ArchivedInstance: the pool config read from an archived instance is served with the marker.
func TestLendingArchivedReserve_ArchivedInstance(t *testing.T) {
	f := newProtocolsServer(t, protocolsCase{clean: true})
	st := f.explorer.pools[f.activePool]
	st.Instance = &clickhouse.PoolInstance{Config: blend.PoolConfig{Status: 1}, Ledger: 777, Archived: true}
	f.explorer.pools[f.activePool] = st
	archiveReserve(f, f.activePool, f.xlmSAC, 12_345)
	archiveReserve(f, f.activePool, f.otherToken, 12_000)
	got := getRawReserves(t, f.srv, f.activePool)
	pc := got.PoolConfig
	if pc == nil || pc["archived"] != true || pc["last_write_ledger"] != float64(777) || pc["status_label"] != "active" {
		t.Errorf("pool_config = %v, want the archived instance's config at 777", pc)
	}
	for asset, raw := range got.byAsset {
		if rowFields(t, raw)["archived"] != true {
			t.Errorf("%s not marked archived under an archived instance", asset)
		}
	}
}

// TestLendingPoolBackstop_ArchivedEntriesServedWithMarker: an archived PoolBalance and pool instance are served with their
// last-write ledgers instead of pool_instance_unavailable.
func TestLendingPoolBackstop_ArchivedEntriesServedWithMarker(t *testing.T) {
	v2 := blend.PoolV2
	ex := &stubBackstopExplorer{stubExplorerReader: &stubExplorerReader{}, state: clickhouse.LendingBackstopState{
		Instance: &clickhouse.PoolInstance{Config: blend.PoolConfig{BstopRate: 2_000_000}, Backstop: mkBackstopID, Ledger: 50, Archived: true},
		Token:    "CBLENDLPTOKEN",
		Tiers:    []clickhouse.BackstopTierState{{Balance: &clickhouse.BackstopBalance{Shares: bigInt(t, "90"), Tokens: bigInt(t, "100"), Q4W: bigInt(t, "0")}, Archived: true, Ledger: 60}},
	}}
	srv := v1.New(v1.Options{Explorer: ex, Lending: &stubLendingReader{version: &v2}})
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/lending/pools/"+mkCStrkey(t, 4)+"/backstop", nil))
	var body struct {
		Data struct {
			Available        bool             `json:"available"`
			InstanceArchived bool             `json:"pool_instance_archived"`
			InstanceLedger   uint32           `json:"pool_instance_last_write_ledger"`
			Tiers            []map[string]any `json:"tiers"`
		}
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	d := body.Data
	if !d.Available || !d.InstanceArchived || d.InstanceLedger != 50 || len(d.Tiers) != 1 {
		t.Fatalf("view = %+v", d)
	}
	if tr := d.Tiers[0]; tr["tokens"] != "100" || tr["archived"] != true || tr["last_write_ledger"] != float64(60) {
		t.Errorf("tier = %v, want the archived balance at 60", tr)
	}
}
