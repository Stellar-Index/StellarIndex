package v1_test

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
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
	srv := v1.New(v1.Options{Explorer: ex, Lending: &stubEmissionClaimReader{}, CompletenessReader: verifiedHistory("blend_emitter")})
	got := getEmissions(t, srv, blend.MainnetPoolV21Fixed, http.StatusOK)

	live := got.Reserves[1]
	if live.TokensPerDay != "77760000000000000" || live.USDPerDay != nil || strOrNil(live.USDReason) != "unfunded_credit" ||
		live.EmissionsAPR != nil || strOrNil(live.EmissionsAPRReason) != "unfunded_credit" {
		t.Errorf("reserve stream = %+v", live)
	}
	if b := got.Backstop[0]; b.USDPerDay != nil || strOrNil(b.USDReason) != "unfunded_credit" {
		t.Errorf("backstop stream = %+v", b)
	}
}

// TestLendingPoolEmissions_NoDropIsKnownOnlyFromCoverage: a set flag is unfunded_credit only when blend_emitter is
// verified from its genesis and holds no drop to the backstop. A coverage gap, or no drop reader, is backfill_unread; a
// recorded drop is funded; a failed drop read is backfill_unread.
func TestLendingPoolEmissions_NoDropIsKnownOnlyFromCoverage(t *testing.T) {
	future := uint64(time.Now().Add(time.Hour).Unix()) //nolint:gosec // test clock
	st := emissionStreams(t, future)
	st.Instance = &clickhouse.PoolInstance{Backstop: blend.MainnetBackstopV21}
	backfill := true
	st.BackstopBackfill = &backfill
	gap := verifiedHistory("blend_emitter")
	gap.snaps[0].ProjectionVerifiedFrom = 200 // verified only after its genesis (100)
	reader := func(dropped bool, err error) v1.LendingReader {
		return &stubEmissionClaimReader{stubBLNTLendingReader: stubBLNTLendingReader{stubLendingReader: stubLendingReader{
			dropped: map[string]bool{blend.MainnetBackstopV21: dropped}, dropErr: err,
		}}}
	}
	for _, tc := range []struct {
		name string
		lr   v1.LendingReader
		cov  *stubCompletenessReader
		want string
	}{
		{"covered, no drop", reader(false, nil), verifiedHistory("blend_emitter"), "unfunded_credit"},
		{"coverage gap", reader(false, nil), gap, "backfill_unread"},
		{"no verdict", reader(false, nil), &stubCompletenessReader{}, "backfill_unread"},
		{"no drop reader", noDropLending{reader(false, nil)}, verifiedHistory("blend_emitter"), "backfill_unread"},
		{"covered, dropped", reader(true, nil), verifiedHistory("blend_emitter"), ""},
		{"drop read failed", reader(false, errors.New("pg down")), verifiedHistory("blend_emitter"), "backfill_unread"},
	} {
		ex := &stubEmissionsExplorer{stubExplorerReader: &stubExplorerReader{}, state: st}
		rec := httptest.NewRecorder()
		v1.New(v1.Options{Explorer: ex, Lending: tc.lr, CompletenessReader: tc.cov}).Handler().ServeHTTP(rec,
			httptest.NewRequest(http.MethodGet, "/v1/lending/pools/"+blend.MainnetPoolV21Fixed+"/emissions", nil))
		var body struct{ Data v1.LendingEmissionsView }
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &body) != nil {
			t.Fatalf("%s: status %d: %s", tc.name, rec.Code, rec.Body)
		}
		got := strOrNil(live(body.Data).USDReason)
		if tc.want == "" && got != "unfunded_credit" && got != "backfill_unread" {
			got = "" // funded: the stub serves no price, so any other reason is the price's
		}
		if got != tc.want {
			t.Errorf("%s: usd_reason %q, want %q", tc.name, got, tc.want)
		}
	}
}

func live(v v1.LendingEmissionsView) v1.LendingReserveEmissionView { return v.Reserves[1] }

// noDropLending hides the stub's drop reader: a store that records no emitter events.
type noDropLending struct{ v1.LendingReader }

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

// emisFlipServer is the hourly history of a Blend V2 pool over 00:00-03:00 with BLND priced each hour and the backstop's
// Backfill flag set until flip (zero: set throughout).
func emisFlipServer(t *testing.T, flip time.Time) (*v1.Server, *usdEmisLending) {
	t.Helper()
	lr := &usdEmisLending{stubBLNTLendingReader: v2Lending(), hourly: timescale.LendingEmissionsHistory{
		Schedule: []timescale.EmissionScheduleEvent{
			{TokenID: 1, At: emisHour(-1), EPS: mustAmount(t, "10000000000"), Expiration: mustAmount(t, "18446744073709551615")},
		},
		Alloc: []timescale.EmissionAllocBucket{{Start: emisHour(2), Events: 1, BackstopShare: mustAmount(t, "7000000000"), PoolShare: mustAmount(t, "3000000000")}},
	}}
	token := emisSAC(t, blndAssetID)
	srv, _ := emisUSDServer(t, lr, token, map[time.Time]string{emisHour(0): "1", emisHour(1): "1", emisHour(2): "1"}, v1.Options{})
	st := emissionStreams(t, 1)
	st.EmissionToken, st.Instance = token, &clickhouse.PoolInstance{Backstop: blend.MainnetBackstop}
	set, cleared := true, false
	flips := []clickhouse.BackstopBackfillChange{{CloseTime: emisHour(-30), Value: &set}}
	st.BackstopBackfill = &set
	if !flip.IsZero() {
		flips, st.BackstopBackfill = append(flips, clickhouse.BackstopBackfillChange{CloseTime: flip, Value: &cleared}), &cleared
	}
	srv.Explorer = emisHistExplorer{
		stubEmissionsExplorer: &stubEmissionsExplorer{stubExplorerReader: &stubExplorerReader{}, state: st, flips: flips},
		closed:                map[uint32]time.Time{emisAtTip: time.Now().UTC()},
	}
	return srv, lr
}

// TestLendingEmissionsHistoryUSD_BackfillJudgedPerBucket: a request spanning the flag's clearing values each bucket by the
// flag in force in it: the hours holding the set flag are unfunded_credit, the hour after it is priced, and the line's
// total is that hour's USD, a lower bound.
func TestLendingEmissionsHistoryUSD_BackfillJudgedPerBucket(t *testing.T) {
	srv, _ := emisFlipServer(t, emisHour(1.5))
	got, _ := getEmissionsHistory(t, srv, blend.MainnetPoolV21Fixed, emisHistQuery, http.StatusOK)
	line := got.Reserves.Streams[0]
	if len(line.Points) != 3 {
		t.Fatalf("points = %+v", line.Points)
	}
	for j, want := range []string{"unfunded_credit", "unfunded_credit", ""} {
		u := line.Points[j].USD
		if want != "" && !usdNull(u, want) || want == "" && (u.AmountUSD == nil || u.USDReason != nil) {
			t.Errorf("point %d usd = %+v, want %q", j, u, want)
		}
	}
	if line.USD.AmountUSD == nil || *line.USD.AmountUSD != *line.Points[2].USD.AmountUSD || !line.USD.LowerBound {
		t.Errorf("line usd = %+v, want the funded hour's USD as a lower bound", line.USD)
	}
	if ba := got.BackstopAlloc.USD; ba == nil || ba.BackstopEmissionsUSD == nil || ba.USDReason != nil {
		t.Errorf("alloc usd = %+v, want the 02:00 allocation priced", ba)
	}
}

// TestLendingEmissionsHistoryUSD_DroppedBackfillIsFunded: a backstop the emitter's drop has paid (as V2's was at its
// swap) was funded for its backfill hours, so a set flag does not refuse them.
func TestLendingEmissionsHistoryUSD_DroppedBackfillIsFunded(t *testing.T) {
	srv, lr := emisFlipServer(t, time.Time{})
	if got, _ := getEmissionsHistory(t, srv, blend.MainnetPoolV21Fixed, emisHistQuery, http.StatusOK); !usdNull(got.Reserves.Streams[0].USD, "unfunded_credit") {
		t.Fatalf("undropped schedule usd = %+v, want unfunded_credit", got.Reserves.Streams[0].USD)
	}
	lr.dropped = map[string]bool{blend.MainnetBackstop: true}
	got, _ := getEmissionsHistory(t, srv, blend.MainnetPoolV21Fixed, emisHistQuery, http.StatusOK)
	if u := got.Reserves.Streams[0].USD; u.AmountUSD == nil || u.USDReason != nil {
		t.Errorf("dropped schedule usd = %+v, want priced", u)
	}
}

// TestLendingEmissionsRollup_BackfillJudgedPerDay: each stored day takes the backstop's Backfill flag in force that day,
// never today's, and only the streams paid from the backstop's emissions take it. The flag is set through day 0 and
// cleared during day 1 (so day 1 holds credit too), and reads cleared now: day 0's and day 1's schedule and day 0's
// allocation are stored as unfunded credit with no USD, day 2's schedule is priced, a claim on day 0 (BLND that moved)
// stays priced, and a re-run over the cleared flag rewrites none of the days before the flip.
func TestLendingEmissionsRollup_BackfillJudgedPerDay(t *testing.T) {
	srv, store, pool := blendV2RollupServer(t)
	set, cleared := true, false
	st := emissionStreams(t, 1)
	st.EmissionToken, st.BackstopBackfill = emisSAC(t, blndAssetID), &cleared
	st.Instance = &clickhouse.PoolInstance{Backstop: blend.MainnetBackstopV21}
	srv.Explorer = emisHistExplorer{
		stubEmissionsExplorer: &stubEmissionsExplorer{stubExplorerReader: &stubExplorerReader{}, state: st, flips: []clickhouse.BackstopBackfillChange{
			{CloseTime: emisAt(-30, 0), Value: &set}, {CloseTime: emisAt(1, 12), Value: &cleared},
		}},
		closed: map[uint32]time.Time{emisAtTip: time.Now().UTC()},
	}
	rollOnce(t, srv, store)
	unfunded := func(day int, stream, line string) {
		t.Helper()
		if d := store.row(t, pool, emisDay(day), stream, line); d.AmountUSD != nil || strOrNil(d.USDReason) != "unfunded_credit" || d.Amount == "0" {
			t.Errorf("day %d %s before the flip: %+v, want its tokens stored with no USD, unfunded_credit", day, stream, d)
		}
	}
	unfunded(0, "reserve_schedule", "1")
	unfunded(1, "reserve_schedule", "1")
	unfunded(0, "backstop_alloc_backstop", "")
	if d := store.row(t, pool, emisDay(2), "reserve_schedule", "1"); d.AmountUSD == nil || d.USDReason != nil {
		t.Errorf("day 2 schedule after the flip: %+v, want priced", d)
	}
	if d := store.row(t, pool, emisDay(0), "pool_claims", ""); d.AmountUSD == nil || d.USDReason != nil || d.Amount != "40000000" {
		t.Errorf("day 0 claims under a set flag: %+v, want priced: a claim is BLND that moved", d)
	}
	before := store.row(t, pool, emisDay(0), "reserve_schedule", "1")
	if again := rollOnce(t, srv, store); again.Written != 0 {
		t.Errorf("re-run wrote %d rows", again.Written)
	}
	if d := store.row(t, pool, emisDay(0), "reserve_schedule", "1"); strOrNil(d.USDReason) != "unfunded_credit" || d.Amount != before.Amount {
		t.Errorf("day 0 after a re-run: %+v", d)
	}
}

// TestLendingEmissionsRollup_FailedDropReadIsNotStored: a day whose set flag meets a failed drop read is degraded, never
// stored as backfill_unread; once the read succeeds the day is stored with its verdict.
func TestLendingEmissionsRollup_FailedDropReadIsNotStored(t *testing.T) {
	srv, store, pool := blendV2RollupServer(t)
	set := true
	st := emissionStreams(t, 1)
	st.EmissionToken, st.BackstopBackfill = emisSAC(t, blndAssetID), &set
	st.Instance = &clickhouse.PoolInstance{Backstop: blend.MainnetBackstopV21}
	srv.Explorer = emisHistExplorer{
		stubEmissionsExplorer: &stubEmissionsExplorer{
			stubExplorerReader: &stubExplorerReader{}, state: st,
			flips: []clickhouse.BackstopBackfillChange{{CloseTime: emisAt(-30, 0), Value: &set}},
		},
		closed: map[uint32]time.Time{emisAtTip: time.Now().UTC()},
	}
	lr := srv.Lending.(*windowEmisLending)
	lr.dropErr = errors.New("pg down")
	if got := rollOnce(t, srv, store); got.Degraded == 0 || len(store.day(pool, emisDay(0))) != 0 {
		t.Fatalf("stats %+v, %d day-0 rows; want the day degraded and unwritten", got, len(store.day(pool, emisDay(0))))
	}
	lr.dropErr = nil
	rollOnce(t, srv, store)
	if d := store.row(t, pool, emisDay(0), "reserve_schedule", "1"); strOrNil(d.USDReason) != "unfunded_credit" {
		t.Errorf("day 0 after the read recovers: %+v, want unfunded_credit", d)
	}
}
