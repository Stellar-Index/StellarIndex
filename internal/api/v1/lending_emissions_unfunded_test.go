package v1_test

import (
	"net/http"
	"testing"
	"time"

	v1 "github.com/Stellar-Index/StellarIndex/internal/api/v1"
	"github.com/Stellar-Index/StellarIndex/internal/sources/blend"
	"github.com/Stellar-Index/StellarIndex/internal/storage/clickhouse"
	"github.com/Stellar-Index/StellarIndex/internal/storage/timescale"
)

// TestLendingPoolEmissions_UnfundedCreditIsNeverValued: a pool whose backstop is in backfill (Backfill = true, as the v2.1
// backstop's entry is) serves its credited streams' token rates but no USD and no APR, each naming unfunded_credit, on
// both the reserve (pool-side) and the backstop streams.
func TestLendingPoolEmissions_UnfundedCreditIsNeverValued(t *testing.T) {
	future := uint64(time.Now().Add(time.Hour).Unix()) //nolint:gosec // test clock
	st := emissionStreams(t, future)
	st.Instance = &clickhouse.PoolInstance{Backstop: blend.MainnetBackstopV21}
	st.Backstop = []clickhouse.BackstopEmission{{Data: clickhouse.EmissionData{EPS: 5, Expiration: future, LastTime: 1}}}
	backfill := true
	st.BackstopBackfill = &backfill
	ex := &stubEmissionsExplorer{stubExplorerReader: &stubExplorerReader{}, state: st}
	got := getEmissions(t, v1.New(v1.Options{Explorer: ex, Lending: &stubEmissionClaimReader{}}), blend.MainnetPoolV21Fixed, http.StatusOK)

	live := got.Reserves[1]
	if live.TokensPerDay != "77760000000000000" || live.USDPerDay != nil || strOrNil(live.USDReason) != "unfunded_credit" ||
		live.EmissionsAPR != nil || strOrNil(live.EmissionsAPRReason) != "unfunded_credit" {
		t.Errorf("reserve stream = %+v", live)
	}
	if b := got.Backstop[0]; b.USDPerDay != nil || strOrNil(b.USDReason) != "unfunded_credit" {
		t.Errorf("backstop stream = %+v", b)
	}
}

// TestLendingPoolEmissions_UnreadBackfillIsNeverValued: a Blend backstop whose Backfill flag is not read is not assumed
// funded; its streams name backfill_unread.
func TestLendingPoolEmissions_UnreadBackfillIsNeverValued(t *testing.T) {
	future := uint64(time.Now().Add(time.Hour).Unix()) //nolint:gosec // test clock
	st := emissionStreams(t, future)
	st.Instance = &clickhouse.PoolInstance{Backstop: blend.MainnetBackstop}
	st.BackstopBackfill = nil
	ex := &stubEmissionsExplorer{stubExplorerReader: &stubExplorerReader{}, state: st}
	got := getEmissions(t, v1.New(v1.Options{Explorer: ex, Lending: &stubEmissionClaimReader{}}), blend.MainnetPoolV21Fixed, http.StatusOK)
	if live := got.Reserves[1]; live.USDPerDay != nil || strOrNil(live.USDReason) != "backfill_unread" ||
		strOrNil(live.EmissionsAPRReason) != "backfill_unread" {
		t.Errorf("reserve stream = %+v", live)
	}
}

// TestLendingEmissionsHistoryUSD_UnfundedCreditIsNeverValued: the same pool's history (and so the emissions rollup, which
// stores exactly this body) values none of its streams, even with BLND priced every hour.
func TestLendingEmissionsHistoryUSD_UnfundedCreditIsNeverValued(t *testing.T) {
	lr := &usdEmisLending{stubBLNTLendingReader: v2Lending(), hourly: timescale.LendingEmissionsHistory{
		Schedule: []timescale.EmissionScheduleEvent{
			{TokenID: 1, At: emisHour(-1), EPS: mustAmount(t, "10000000000"), Expiration: mustAmount(t, "18446744073709551615")},
		},
		Alloc: []timescale.EmissionAllocBucket{{Start: emisHour(2), Events: 1, BackstopShare: mustAmount(t, "7000000000"), PoolShare: mustAmount(t, "3000000000")}},
	}}
	token := emisSAC(t, blndAssetID)
	srv, _ := emisUSDServer(t, lr, token, map[time.Time]string{emisHour(0): "0.5", emisHour(2): "1"}, v1.Options{})
	st := emissionStreams(t, 1)
	st.EmissionToken = token
	st.Instance = &clickhouse.PoolInstance{Backstop: blend.MainnetBackstopV21}
	backfill := true
	st.BackstopBackfill = &backfill
	srv.Explorer = emisHistExplorer{
		stubEmissionsExplorer: &stubEmissionsExplorer{stubExplorerReader: &stubExplorerReader{}, state: st},
		closed:                map[uint32]time.Time{emisAtTip: time.Now().UTC()},
	}
	got, _ := getEmissionsHistory(t, srv, blend.MainnetPoolV21Fixed, emisHistQuery, http.StatusOK)

	if line := got.Reserves.Streams[0]; !usdNull(line.USD, "unfunded_credit") {
		t.Errorf("schedule usd = %+v", line.USD)
	}
	if ba := got.BackstopAlloc.USD; ba == nil || ba.BackstopEmissionsUSD != nil || ba.PoolEmissionsUSD != nil {
		t.Errorf("alloc usd = %+v", ba)
	}
}
