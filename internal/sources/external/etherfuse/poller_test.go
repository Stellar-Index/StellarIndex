package etherfuse

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/Stellar-Index/StellarIndex/internal/canonical"
	"github.com/Stellar-Index/StellarIndex/internal/obs"
	"github.com/Stellar-Index/StellarIndex/internal/rwa"
	"github.com/Stellar-Index/StellarIndex/internal/sources/external"
)

const issuer = "GCRYUGD5NVARGXT56XEZI5CIFCQETYHAPQQTHO2O3IQZTHDH4LATMYWC"

func boundBonds() map[string]Bond {
	out := map[string]Bond{}
	for _, b := range rwa.IssuerNAVBindings(SourceName) {
		out[b.Symbol] = Bond{Identity: b.Code + "-" + b.Issuer, Currency: b.Currency}
	}
	return out
}

func poll(t *testing.T, body string, bonds map[string]Bond) []string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/lookup/stablebonds" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	p, err := NewPoller(bonds)
	if err != nil {
		t.Fatal(err)
	}
	p.Endpoint = srv.URL
	_, rows, err := p.PollOnce(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, u := range rows {
		out = append(out, u.Asset.String()+" "+u.Quote.String()+" "+u.Price.BigInt().String()+" "+u.Timestamp.Format(time.RFC3339))
	}
	return out
}

func TestSourceNameMatchesTheBindingsAndRegistry(t *testing.T) {
	if SourceName != rwa.IssuerNAVSourceEtherfuse || !external.Registered(SourceName) {
		t.Fatalf("SourceName %q: rwa says %q, registered %v", SourceName, rwa.IssuerNAVSourceEtherfuse, external.Registered(SourceName))
	}
}

// TestPollOnce_Fixture: each bound live bond is one row in its own currency at its exact text, dated calculatedAt; the
// matured KTB (and the unbound, matured MEX) yield nothing although the API still lists a price; the Stellar supply the
// issuer reports is recorded as a metric beside ours.
func TestPollOnce_Fixture(t *testing.T) {
	body, err := os.ReadFile("testdata/stablebonds.json")
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Join(poll(t, string(body), boundBonds()), "\n")
	want := strings.Join([]string{
		"raw:CETES fiat:MXN 119422600 2026-11-29T20:19:30Z",
		"raw:EUROB fiat:EUR 103380600 2026-11-29T20:19:30Z",
		"raw:USTRY fiat:USD 108201400 2026-11-29T20:19:30Z",
	}, "\n")
	if got != want {
		t.Errorf("rows:\n%s\nwant:\n%s", got, want)
	}
	if v := testutil.ToFloat64(obs.IssuerNAVReportedSupply.WithLabelValues(SourceName, "EUROB")); v != 151.5 {
		t.Errorf("reported EUROB supply = %v, want 151.5", v)
	}
}

// TestPollOnce_ForeignIdentitySkipped: a bond whose stellar tokenIdentifier no longer names the bound CODE-issuer is not
// recorded under the binding.
func TestPollOnce_ForeignIdentitySkipped(t *testing.T) {
	body := `{"calculatedAt":"2026-11-29T20:19:30Z","stablebonds":[{"symbol":"CETES","bondCurrency":"MXN","tokenPriceDecimal":"1.19",
	  "blockchains":[{"blockchain":"stellar","tokenIdentifier":"CETES-GAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAWHF","totalSupply":"1"}],"endOfLifeAt":null}]}`
	if got := poll(t, body, map[string]Bond{"CETES": {Identity: "CETES-" + issuer, Currency: "MXN"}}); len(got) != 0 {
		t.Errorf("rows = %v, want none for a foreign identity", got)
	}
}

// fixtureAt is the captured response's calculatedAt.
var fixtureAt = time.Date(2026, 11, 29, 20, 19, 30, 0, time.UTC)

func fixture(t *testing.T) string {
	t.Helper()
	body, err := os.ReadFile("testdata/stablebonds.json")
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

// servedPoller is a poller over a server that answers whatever *body holds at request time, clocked at fixtureAt.
func servedPoller(t *testing.T, body *string) *Poller {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(*body)) }))
	t.Cleanup(srv.Close)
	p, err := NewPoller(boundBonds())
	if err != nil {
		t.Fatal(err)
	}
	p.Endpoint, p.Now = srv.URL, func() time.Time { return fixtureAt }
	return p
}

func symbolsOf(rows []canonical.OracleUpdate) string {
	var out []string
	for _, u := range rows {
		out = append(out, u.Asset.Code+"="+u.Price.BigInt().String())
	}
	return strings.Join(out, ",")
}

func refused(reason string) float64 {
	return testutil.ToFloat64(obs.ExternalPollerRefusedEntriesTotal.WithLabelValues(SourceName, reason))
}

// TestPollOnce_FutureCalculatedAtRefused: a response dated more than five minutes ahead of the clock is refused whole, so a
// future row never reaches storage to mask the real ones; within the skew it is read.
func TestPollOnce_FutureCalculatedAtRefused(t *testing.T) {
	body := fixture(t)
	p := servedPoller(t, &body)
	p.Now = func() time.Time { return fixtureAt.Add(-MaxClockSkew - time.Second) }
	if _, rows, err := p.PollOnce(context.Background(), nil); !errors.Is(err, ErrMalformedResponse) || len(rows) != 0 {
		t.Errorf("future calculatedAt: rows %v err %v, want refused as malformed", rows, err)
	}
	p.Now = func() time.Time { return fixtureAt.Add(-MaxClockSkew + time.Second) }
	if _, rows, err := p.PollOnce(context.Background(), nil); err != nil || len(rows) != 3 {
		t.Errorf("within skew: rows %v err %v, want 3", rows, err)
	}
}

// TestPollOnce_MalformedBondIsolated: one bound bond with a null price, another with too many decimals, beside a good one:
// the bad two are counted and skipped, the good one is recorded; only when every bound bond fails is the poll an error.
func TestPollOnce_MalformedBondIsolated(t *testing.T) {
	body := strings.Replace(fixture(t), `"tokenPriceDecimal": "1.033806"`, `"tokenPriceDecimal": null`, 1)
	body = strings.Replace(body, `"tokenPriceDecimal": "1.082014"`, `"tokenPriceDecimal": "1.0820141234"`, 1)
	p := servedPoller(t, &body)
	before := refused(external.RefusedNAVMalformed)
	_, rows, err := p.PollOnce(context.Background(), nil)
	if err != nil || symbolsOf(rows) != "CETES=119422600" {
		t.Errorf("rows %s err %v, want only CETES", symbolsOf(rows), err)
	}
	if got := refused(external.RefusedNAVMalformed) - before; got != 2 {
		t.Errorf("nav_malformed refusals = %v, want 2", got)
	}
	body = strings.Replace(body, `"tokenPriceDecimal": "1.194226"`, `"tokenPriceDecimal": "abc"`, 1)
	if _, _, err := p.PollOnce(context.Background(), nil); !errors.Is(err, ErrEveryBondFailed) {
		t.Errorf("every bond bad: err %v, want ErrEveryBondFailed", err)
	}
}

// TestPollOnce_StepGuard: a 100x slip on the next poll is refused and counted, and does not become the previous NAV, so
// the following legitimate small move is recorded.
func TestPollOnce_StepGuard(t *testing.T) {
	body := fixture(t)
	p := servedPoller(t, &body)
	if _, rows, err := p.PollOnce(context.Background(), nil); err != nil || len(rows) != 3 {
		t.Fatalf("first poll: rows %v err %v", rows, err)
	}
	before := refused(external.RefusedNAVStep)
	body = strings.Replace(fixture(t), `"tokenPriceDecimal": "1.194226"`, `"tokenPriceDecimal": "119.4226"`, 1)
	_, rows, err := p.PollOnce(context.Background(), nil)
	if err != nil || strings.Contains(symbolsOf(rows), "CETES") || len(rows) != 2 {
		t.Errorf("100x slip: rows %s err %v, want CETES refused, the others kept", symbolsOf(rows), err)
	}
	if got := refused(external.RefusedNAVStep) - before; got != 1 {
		t.Errorf("nav_step refusals = %v, want 1", got)
	}
	body = strings.Replace(fixture(t), `"tokenPriceDecimal": "1.194226"`, `"tokenPriceDecimal": "1.194500"`, 1)
	if _, rows, err := p.PollOnce(context.Background(), nil); err != nil || !strings.Contains(symbolsOf(rows), "CETES=119450000") {
		t.Errorf("small move after a refusal: rows %s err %v, want CETES recorded", symbolsOf(rows), err)
	}
}

// TestPollOnce_NAVAgeTracksPriceChange: every bound series starts at zero, so one that never publishes ages from the
// epoch; the matured KTB drops out; a price unchanged across polls keeps its first instant although calculatedAt moves.
func TestPollOnce_NAVAgeTracksPriceChange(t *testing.T) {
	age := func(sym string) float64 {
		return testutil.ToFloat64(obs.IssuerNAVAsOfUnix.WithLabelValues(SourceName, sym))
	}
	obs.IssuerNAVAsOfUnix.DeleteLabelValues(SourceName, "GILTS")
	body := fixture(t)
	p := servedPoller(t, &body)
	// GILTS is bound but absent from the fixture: only the startup initialisation can have written it.
	if !obs.IssuerNAVAsOfUnix.DeleteLabelValues(SourceName, "GILTS") {
		t.Error("GILTS has no NAV-age series before any poll, want one initialised at 0")
	}
	if _, _, err := p.PollOnce(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if obs.IssuerNAVAsOfUnix.DeleteLabelValues(SourceName, "KTB") {
		t.Error("matured KTB still carries a NAV-age series")
	}
	later := fixtureAt.Add(2 * time.Hour)
	body = strings.Replace(fixture(t), "2026-11-29T20:19:30.722064508+00:00", later.Format(time.RFC3339), 1)
	body = strings.Replace(body, `"tokenPriceDecimal": "1.194226"`, `"tokenPriceDecimal": "1.194300"`, 1)
	p.Now = func() time.Time { return later }
	if _, _, err := p.PollOnce(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if got := age("EUROB"); got != float64(fixtureAt.Unix()) {
		t.Errorf("frozen EUROB age stamp = %v, want its first instant %d", got, fixtureAt.Unix())
	}
	if got := age("CETES"); got != float64(later.Unix()) {
		t.Errorf("moved CETES age stamp = %v, want %d", got, later.Unix())
	}
}
