package v1_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	v1 "github.com/Stellar-Index/StellarIndex/internal/api/v1"
	"github.com/Stellar-Index/StellarIndex/internal/obs"
)

// prewarmProtocols GETs /v1/lending/protocols as the API's own loopback self-prewarm does.
func prewarmProtocols(t *testing.T, base string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, base+"/v1/lending/protocols", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("User-Agent", "stellarindex-prewarm/1")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("prewarm status = %d", resp.StatusCode)
	}
}

// getProtocolsStale is one reader's GET and its flags.stale.
func getProtocolsStale(t *testing.T, base string) bool {
	t.Helper()
	resp := mustGet(t, base+"/v1/lending/protocols")
	var body struct {
		Flags struct {
			Stale bool `json:"stale"`
		} `json:"flags"`
	}
	mustDecode(t, resp, &body)
	return body.Flags.Stale
}

// TestLendingProtocols_PrewarmKeepsReaderFresh — the route sees too few readers to refresh its own entry. Each prewarm pass
// rebuilds the entry the handler reads, even while it is fresh, and awaits any expired pool entry it embeds, so a reader
// between passes is served that entry, without a build, and fresh.
func TestLendingProtocols_PrewarmKeepsReaderFresh(t *testing.T) {
	f := newProtocolsServer(t, protocolsCase{clean: true})
	var now atomic.Int64
	now.Store(time.Now().UnixNano())
	f.srv.SetLendingClockForTest(func() time.Time { return time.Unix(0, now.Load()) })
	base := httpTestServer(t, f.srv).URL
	advance := func(d time.Duration) { now.Add(int64(d)) }

	prewarmProtocols(t, base)
	// The next pass lands just inside the entry's TTL; a reader then arrives past TTL+grace of the first fill.
	advance(59 * time.Second)
	prewarmProtocols(t, base)
	advance(36 * time.Second)
	reads := f.explorer.backstopReads.Load()
	if getProtocolsStale(t, base) {
		t.Error("reader served stale between prewarm passes")
	}
	if got := f.explorer.backstopReads.Load(); got != reads {
		t.Errorf("reader's request built the body (%d backstop reads), not the prewarm's entry", got-reads)
	}
	// The pool entries were last filled 120 s ago, past their TTL+grace: the pass awaits their refresh rather than embed them.
	advance(25 * time.Second)
	prewarmProtocols(t, base)
	advance(time.Second)
	if getProtocolsStale(t, base) {
		t.Error("prewarm rebuild embedded stale pool entries")
	}
}

// TestLendingProtocols_LowerBoundAloneIsNotDegraded — every read succeeds and a reserve has no USD price: the totals are a
// lower bound naming it, and the response is cacheable and never counted as degraded.
func TestLendingProtocols_LowerBoundAloneIsNotDegraded(t *testing.T) {
	const route = "/v1/lending/protocols"
	before := testutil.ToFloat64(obs.APIFlaggedResponsesTotal.WithLabelValues(route, "degraded"))
	f := newProtocolsServer(t, protocolsCase{clean: true, unpricedOther: true})
	rec := httptest.NewRecorder()
	f.srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, route, nil))
	if rec.Code != http.StatusOK || rec.Header().Get("Cache-Control") == "no-store" {
		t.Fatalf("status %d cache-control %q, want a healthy 200", rec.Code, rec.Header().Get("Cache-Control"))
	}
	if got := testutil.ToFloat64(obs.APIFlaggedResponsesTotal.WithLabelValues(route, "degraded")) - before; got != 0 {
		t.Errorf("degraded responses = %v, want 0", got)
	}
	var body struct {
		Data []v1.LendingProtocolStats `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || len(body.Data) == 0 {
		t.Fatalf("body %s: %v", rec.Body, err)
	}
	if st := body.Data[0]; !st.LowerBound || !hasProtocolExclusion(st.Excluded, "reserve", f.activePool, f.otherToken, "no_usd_value") ||
		!hasProtocolExclusion(st.Excluded, "reserve", f.frozenPool, f.otherToken, "no_usd_value") {
		t.Errorf("blend = %+v", st)
	}
}

// TestLendingProtocols_DegradedReasonIsPartialRead — a failed pool read, beside an unpriced reserve, is counted as
// partial_read, never other.
func TestLendingProtocols_DegradedReasonIsPartialRead(t *testing.T) {
	const route = "/v1/lending/protocols"
	reasons := []string{obs.DegradedPartialRead, obs.DegradedSourceStale, obs.DegradedRefreshFailed, obs.DegradedOther}
	before := map[string]float64{}
	for _, r := range reasons {
		before[r] = testutil.ToFloat64(obs.APIDegradedResponsesTotal.WithLabelValues(route, r))
	}
	f := newProtocolsServer(t, protocolsCase{})
	// Served in-process: the metrics middleware counts after the handler returns, which a client can outrun.
	rec := httptest.NewRecorder()
	f.srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, route, nil))
	if rec.Code != http.StatusOK || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("status %d cache-control %q, want a degraded 200", rec.Code, rec.Header().Get("Cache-Control"))
	}
	for _, r := range reasons {
		got := testutil.ToFloat64(obs.APIDegradedResponsesTotal.WithLabelValues(route, r)) - before[r]
		if want := map[bool]float64{true: 1}[r == obs.DegradedPartialRead]; got != want {
			t.Errorf("degraded responses with reason %q = %v, want %v", r, got, want)
		}
	}
}
