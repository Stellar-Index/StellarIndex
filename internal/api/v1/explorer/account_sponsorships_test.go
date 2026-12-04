package explorer

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/entryhistory"
	"github.com/Stellar-Index/StellarIndex/internal/storage/clickhouse"
)

type sponsorshipsReader struct {
	*capReader
	wm           uint32
	floor        uint32
	arrangements []clickhouse.SponsorshipArrangement
	resume       clickhouse.SponsorshipKey
	totals       map[string]clickhouse.SponsorshipTotals
	state        clickhouse.AccountState
	lastSide     string
	lastInForce  bool
	lastAfter    clickhouse.SponsorshipKey
	lastLimit    int
}

func (r *sponsorshipsReader) EntryHistoryWatermark(context.Context) (uint32, error) {
	return r.wm, nil
}

func (r *sponsorshipsReader) EntryHistoryFloor(context.Context) (uint32, error) {
	return r.floor, nil
}

func (r *sponsorshipsReader) AccountSponsorships(_ context.Context, _, side string, inForce bool,
	after clickhouse.SponsorshipKey, _ uint32, limit int,
) ([]clickhouse.SponsorshipArrangement, clickhouse.SponsorshipKey, error) {
	r.lastSide, r.lastInForce, r.lastAfter, r.lastLimit = side, inForce, after, limit
	return r.arrangements, r.resume, nil
}

func (r *sponsorshipsReader) SponsorshipTotals(_ context.Context, _, side string, _ uint32) (clickhouse.SponsorshipTotals, error) {
	return r.totals[side], nil
}

func (r *sponsorshipsReader) AccountStateCached(context.Context, string) (clickhouse.AccountState, bool, error) {
	return r.state, true, nil
}

var (
	spTrustlineKey = clickhouse.SponsorshipKey{Sponsor: aecSponsor, Sponsored: validTestAccount, Kind: "trustline", KeyID: "USD-" + aecIssuer}
	spDataKey      = clickhouse.SponsorshipKey{Sponsor: aecSponsor, Sponsored: validTestAccount, Kind: "data", KeyID: "name.with.dots"}
)

func spEv(ledger uint32, tx, event string) clickhouse.SponsorshipEventRow {
	return clickhouse.SponsorshipEventRow{Ledger: ledger, CloseTime: time.Unix(1_700_000_000, 0).UTC(), TxHash: tx, Event: event}
}

func newSponsorshipsReader(wm uint32) *sponsorshipsReader {
	return &sponsorshipsReader{
		capReader: &capReader{probe: &deadlineProbe{}}, wm: wm, floor: entryhistory.GenesisDeriveFloor,
		arrangements: []clickhouse.SponsorshipArrangement{
			{SponsorshipKey: spTrustlineKey, Reserves: 1, Events: []clickhouse.SponsorshipEventRow{
				spEv(100, "a", entryhistory.SponsorshipStarted), spEv(120, "b", entryhistory.SponsorshipRevoked), spEv(130, "c", entryhistory.SponsorshipStarted),
			}},
			{SponsorshipKey: spDataKey, Reserves: 1, Events: []clickhouse.SponsorshipEventRow{spEv(140, "d", entryhistory.SponsorshipStarted)}},
		},
		totals: map[string]clickhouse.SponsorshipTotals{
			clickhouse.SponsorshipSideSponsored: {InForce: 2, InForceReserves: 2, Started: 3, Revoked: 1},
			clickhouse.SponsorshipSideSponsor:   {Started: 1, Ended: 1},
		},
		state: clickhouse.AccountState{Exists: true, NumSponsored: 2, LastModifiedLedger: 150, AsOfLedger: wm},
	}
}

func callAccountSponsorships(t *testing.T, reader ExplorerReader, q url.Values, limit int) (int, AccountSponsorshipsView) {
	t.Helper()
	var view AccountSponsorshipsView
	h := newProbeHandler(reader, nil)
	h.ParseLimit = func(http.ResponseWriter, *http.Request, int, int) (int, bool) { return limit, true }
	h.WriteJSONAt = func(w http.ResponseWriter, v any, _, _ bool, _ time.Time) {
		view = v.(AccountSponsorshipsView)
		w.WriteHeader(http.StatusOK)
	}
	h.WriteJSON = func(w http.ResponseWriter, v any, _ bool) {
		view = v.(AccountSponsorshipsView)
		w.WriteHeader(http.StatusOK)
	}
	r := httptest.NewRequest(http.MethodGet, "/v1/accounts/x/sponsorships?"+q.Encode(), nil)
	r.SetPathValue("g_strkey", validTestAccount)
	rec := httptest.NewRecorder()
	h.AccountSponsorships(rec, r)
	return rec.Code, view
}

func TestAccountSponsorships_ShortPageCarriesTheReadersResumeKey(t *testing.T) {
	reader := newSponsorshipsReader(200)
	reader.arrangements = reader.arrangements[:1]
	reader.resume = spDataKey
	code, view := callAccountSponsorships(t, reader, url.Values{"direction": {"sponsored"}}, 5)
	if code != http.StatusOK || len(view.Arrangements) != 1 {
		t.Fatalf("status %d, %d arrangements; want 200 with the one found", code, len(view.Arrangements))
	}
	if view.NextCursor != sponsorshipCursor(spDataKey) {
		t.Fatalf("next_cursor = %q, want the resume key so the client keeps paging", view.NextCursor)
	}
}

func TestAccountSponsorships_PageEpisodesAndProof(t *testing.T) {
	reader := newSponsorshipsReader(200)
	code, view := callAccountSponsorships(t, reader, url.Values{"direction": {"sponsored"}}, 1)
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200", code)
	}
	if reader.lastSide != clickhouse.SponsorshipSideSponsored || !reader.lastInForce || reader.lastLimit != 2 || reader.lastAfter.IsSet() {
		t.Fatalf("reader call = side %q in force %v limit %d after %+v", reader.lastSide, reader.lastInForce, reader.lastLimit, reader.lastAfter)
	}
	if view.Direction != "sponsored" || view.State != "in_force" || view.ThroughLedger != 200 || len(view.Arrangements) != 1 {
		t.Fatalf("view = %+v", view)
	}
	a := view.Arrangements[0]
	if !a.InForce || a.KeyID != spTrustlineKey.KeyID || len(a.Episodes) != 2 {
		t.Fatalf("arrangement = %+v, want the in-force trustline with two episodes", a)
	}
	if e := a.Episodes[0]; e.Started == nil || e.Started.Ledger != 100 || e.Ended == nil || e.Ended.Ledger != 120 || e.EndEvent != "revoked" {
		t.Fatalf("episode 0 = %+v", e)
	}
	if e := a.Episodes[1]; e.Started == nil || e.Started.Ledger != 130 || e.Ended != nil || e.EndEvent != "" {
		t.Fatalf("episode 1 = %+v", e)
	}
	if view.NextCursor != sponsorshipCursor(spTrustlineKey) {
		t.Fatalf("next_cursor = %q", view.NextCursor)
	}
	if view.Totals.Sponsored.InForce != 2 || view.Totals.Sponsoring.InForce != 0 {
		t.Fatalf("totals = %+v", view.Totals)
	}
	if p := view.Proof; p.Match == nil || !*p.Match || p.NumSponsored != 2 || p.DerivedSponsored != 2 || p.AccountLedger != 150 {
		t.Fatalf("proof = %+v, want a match", p)
	}
	if !strings.Contains(view.CoverageNote, "agree with") {
		t.Fatalf("coverage_note = %q", view.CoverageNote)
	}
}

func TestAccountSponsorships_CursorKeepsDotsInKeyID(t *testing.T) {
	reader := newSponsorshipsReader(200)
	code, _ := callAccountSponsorships(t, reader, url.Values{"cursor": {sponsorshipCursor(spDataKey)}, "state": {"all"}}, 25)
	if code != http.StatusOK || reader.lastAfter != spDataKey || reader.lastInForce {
		t.Fatalf("status %d after %+v in force %v, want the data key with its dotted name and every state", code, reader.lastAfter, reader.lastInForce)
	}
	if code, _ := callAccountSponsorships(t, reader, url.Values{"cursor": {"nodots"}}, 25); code != http.StatusBadRequest {
		t.Fatalf("malformed cursor status = %d, want 400", code)
	}
}

func TestAccountSponsorships_ProofNotComparableAndMismatch(t *testing.T) {
	reader := newSponsorshipsReader(200)
	reader.state.LastModifiedLedger = 250
	_, view := callAccountSponsorships(t, reader, nil, 25)
	if view.Proof.Match != nil || !strings.Contains(view.CoverageNote, "not comparable") {
		t.Fatalf("entry modified after the watermark: proof = %+v note %q", view.Proof, view.CoverageNote)
	}
	reader.state.LastModifiedLedger = 150
	reader.state.AsOfLedger = 180
	reader.state.NumSponsored = 3
	_, view = callAccountSponsorships(t, reader, nil, 25)
	if view.Proof.Match != nil || !strings.Contains(view.CoverageNote, "not comparable") {
		t.Fatalf("cached entry read before the watermark: proof = %+v note %q", view.Proof, view.CoverageNote)
	}
	reader.state.AsOfLedger = 200
	_, view = callAccountSponsorships(t, reader, nil, 25)
	if view.Proof.Match == nil || *view.Proof.Match || !strings.Contains(view.CoverageNote, "DISAGREE") {
		t.Fatalf("counter drift: proof = %+v note %q", view.Proof, view.CoverageNote)
	}
	if reader.lastSide != clickhouse.SponsorshipSideSponsor || view.Direction != "sponsoring" {
		t.Fatalf("default direction = %q over side %q", view.Direction, reader.lastSide)
	}
}

// A derive that began above genesis misses every arrangement in force since before it: the counters cannot be
// blamed, and the in-force totals are a lower bound that names the floor.
func TestAccountSponsorships_FloorAboveGenesisIsALowerBound(t *testing.T) {
	for _, floor := range []uint32{120, 0} {
		reader := newSponsorshipsReader(200)
		reader.floor = floor
		reader.state.NumSponsored = 3
		_, view := callAccountSponsorships(t, reader, nil, 25)
		if view.Proof.Match != nil || strings.Contains(view.CoverageNote, "DISAGREE") || !strings.Contains(view.CoverageNote, "lower bound") {
			t.Fatalf("floor %d: proof = %+v note %q", floor, view.Proof, view.CoverageNote)
		}
	}
	reader := newSponsorshipsReader(200)
	reader.floor = 120
	if _, view := callAccountSponsorships(t, reader, nil, 25); !strings.Contains(view.CoverageNote, "ledger 120") {
		t.Fatalf("note does not name the floor: %q", view.CoverageNote)
	}
}

func TestAccountSponsorships_NotBuiltAndBadParams(t *testing.T) {
	if code, _ := callAccountSponsorships(t, newSponsorshipsReader(0), nil, 25); code != http.StatusServiceUnavailable {
		t.Fatalf("unbuilt status = %d, want 503", code)
	}
	reader := newSponsorshipsReader(200)
	for _, q := range []url.Values{{"direction": {"both"}}, {"state": {"ended"}}} {
		if code, _ := callAccountSponsorships(t, reader, q, 25); code != http.StatusBadRequest {
			t.Fatalf("%v status = %d, want 400", q, code)
		}
	}
}

// barrierSponsorshipsReader holds every read until all four have started, so a serial handler times out.
type barrierSponsorshipsReader struct {
	*sponsorshipsReader
	started    sync.WaitGroup
	panicState bool
}

func (r *barrierSponsorshipsReader) barrier() error {
	r.started.Done()
	all := make(chan struct{})
	go func() { r.started.Wait(); close(all) }()
	select {
	case <-all:
		return nil
	case <-time.After(2 * time.Second):
		return errors.New("reads ran one at a time")
	}
}

func (r *barrierSponsorshipsReader) AccountSponsorships(ctx context.Context, account, side string, inForce bool,
	after clickhouse.SponsorshipKey, wm uint32, limit int,
) ([]clickhouse.SponsorshipArrangement, clickhouse.SponsorshipKey, error) {
	return r.sponsorshipsReader.AccountSponsorships(ctx, account, side, inForce, after, wm, limit)
}

func (r *barrierSponsorshipsReader) SponsorshipTotals(ctx context.Context, account, side string, wm uint32) (clickhouse.SponsorshipTotals, error) {
	if err := r.barrier(); err != nil {
		return clickhouse.SponsorshipTotals{}, err
	}
	return r.sponsorshipsReader.SponsorshipTotals(ctx, account, side, wm)
}

func (r *barrierSponsorshipsReader) AccountStateCached(ctx context.Context, account string) (clickhouse.AccountState, bool, error) {
	if err := r.barrier(); err != nil {
		return clickhouse.AccountState{}, false, err
	}
	if r.panicState {
		panic("account state exploded")
	}
	return r.sponsorshipsReader.AccountStateCached(ctx, account)
}

func newBarrierSponsorshipsReader(panicState bool) *barrierSponsorshipsReader {
	r := &barrierSponsorshipsReader{sponsorshipsReader: newSponsorshipsReader(200), panicState: panicState}
	r.started.Add(3)
	return r
}

func TestAccountSponsorships_ReadsRunConcurrentlyAndAPanicIsA500(t *testing.T) {
	code, view := callAccountSponsorships(t, newBarrierSponsorshipsReader(false), url.Values{"direction": {"sponsored"}}, 25)
	if code != http.StatusOK || len(view.Arrangements) != 2 || view.Totals.Sponsored.InForce != 2 || view.Proof.Match == nil || !*view.Proof.Match {
		t.Fatalf("status/arrangements/in-force/match = %d/%d/%d/%v, want 200 with both arrangements and a matching proof",
			code, len(view.Arrangements), view.Totals.Sponsored.InForce, view.Proof.Match != nil)
	}
	if code, _ := callAccountSponsorships(t, newBarrierSponsorshipsReader(true), nil, 25); code != http.StatusInternalServerError {
		t.Fatalf("panicking read: status = %d, want 500", code)
	}
}

// The arrangements read probes every partition of the events table, so a side with no event must not run it; a side
// whose only events are endings (its starts predate the derive floor) still has arrangements to page.
func TestAccountSponsorships_PagesArrangementsOnlyWhenTheSideHasEvents(t *testing.T) {
	for name, tc := range map[string]struct {
		totals clickhouse.SponsorshipTotals
		paged  bool
	}{
		"no event":     {clickhouse.SponsorshipTotals{}, false},
		"only started": {clickhouse.SponsorshipTotals{InForce: 1, Started: 1}, true},
		"only revoked": {clickhouse.SponsorshipTotals{Revoked: 1}, true},
		"only ended":   {clickhouse.SponsorshipTotals{Ended: 1}, true},
	} {
		r := newSponsorshipsReader(200)
		r.totals = map[string]clickhouse.SponsorshipTotals{
			clickhouse.SponsorshipSideSponsor:   tc.totals,
			clickhouse.SponsorshipSideSponsored: {InForce: 2, InForceReserves: 2, Started: 3, Revoked: 1},
		}
		code, view := callAccountSponsorships(t, r, url.Values{"direction": {"sponsoring"}}, 25)
		if code != http.StatusOK {
			t.Fatalf("%s: status = %d, want 200", name, code)
		}
		if paged := r.lastLimit != 0; paged != tc.paged {
			t.Errorf("%s: arrangements read ran = %v, want %v", name, paged, tc.paged)
		}
		if !tc.paged && (len(view.Arrangements) != 0 || view.NextCursor != "") {
			t.Errorf("%s: %d arrangements, cursor %q, want an empty last page", name, len(view.Arrangements), view.NextCursor)
		}
		if view.Totals.Sponsored.InForce != 2 || view.Totals.Sponsoring != SponsorshipTotalsView(tc.totals) {
			t.Errorf("%s: totals = %+v, want both sides reported", name, view.Totals)
		}
	}
}
