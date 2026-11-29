package spiko

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/Stellar-Index/StellarIndex/internal/canonical"
	"github.com/Stellar-Index/StellarIndex/internal/obs"
	"github.com/Stellar-Index/StellarIndex/internal/rwa"
	"github.com/Stellar-Index/StellarIndex/internal/sources/external"
)

func TestSourceNameMatchesTheBindingsAndRegistry(t *testing.T) {
	if SourceName != rwa.IssuerNAVSourceSpiko || !external.Registered(SourceName) {
		t.Fatalf("SourceName %q: rwa says %q, registered %v", SourceName, rwa.IssuerNAVSourceSpiko, external.Registered(SourceName))
	}
	if len(rwa.IssuerNAVBindings(SourceName)) != 9 {
		t.Errorf("spiko bindings = %d, want the 9 Stellar share classes", len(rwa.IssuerNAVBindings(SourceName)))
	}
}

func fixtureServer(t *testing.T, calls *atomic.Int32, byClass map[string]string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Query().Get("startDay") == "" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"_tag":"HttpApiDecodeError","message":"Missing key startDay"}`))
			return
		}
		body, ok := byClass[strings.TrimPrefix(r.URL.Path, "/net-asset-values/")]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv
}

// TestPollOnce_EUTBLFixture: every NAV day in force becomes one row at its exact decimal text, dated its valuation day; the
// known NAV for a day after today (published on the Friday for the Sunday) is held back until that day.
func TestPollOnce_EUTBLFixture(t *testing.T) {
	body, err := os.ReadFile("testdata/EUTBL.json")
	if err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	srv := fixtureServer(t, &calls, map[string]string{"EUTBL": string(body)})
	p, err := NewPoller(map[string]string{"EUTBL": "EUR"})
	if err != nil {
		t.Fatal(err)
	}
	p.Endpoint = srv.URL
	p.Now = func() time.Time { return time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC) }
	_, rows, err := p.PollOnce(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 5 {
		t.Fatalf("rows = %d, want the 5 days on or before 2026-11-28", len(rows))
	}
	last := rows[len(rows)-1]
	if last.Asset.String() != "raw:EUTBL" || last.Quote.String() != "fiat:EUR" || last.Decimals != Decimals ||
		last.Price.BigInt().String() != "106378500" || !last.Timestamp.Equal(time.Date(2026, 11, 26, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("last row = %+v", last)
	}
	if rows[2].Price.BigInt().String() != "106363000" {
		t.Errorf("1.06363 scaled = %s, want exact 106363000", rows[2].Price.BigInt())
	}
}

// TestPollOnce_CurrencyChangeFailsTheClass: a class answering in another currency than its binding is not recorded under it,
// and a failure of every class is the poll's error; one class failing beside a good one is logged, not fatal.
func TestPollOnce_CurrencyChangeFailsTheClass(t *testing.T) {
	gbp := `[{"day":"2026-11-27T00:00:00.000Z","amount":{"value":"1.03","currency":"GBP"},"updatedAt":"2026-11-27T17:00:00Z"}]`
	eur := `[{"day":"2026-11-27","amount":{"value":1.018432,"currency":"EUR"},"updatedAt":"2026-11-27T17:00:00Z"}]`
	var calls atomic.Int32
	srv := fixtureServer(t, &calls, map[string]string{"eurSAFO": eur, "chfSAFO": gbp})
	p, _ := NewPoller(map[string]string{"eurSAFO": "EUR", "chfSAFO": "CHF"})
	p.Endpoint = srv.URL
	p.Now = func() time.Time { return time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC) }
	_, rows, err := p.PollOnce(context.Background(), nil)
	if err != nil || len(rows) != 1 || rows[0].Asset.Code != "eurSAFO" || rows[0].Price.BigInt().String() != "101843200" {
		t.Fatalf("rows = %+v err %v, want only eurSAFO (a bare JSON number, scaled from its text)", rows, err)
	}
	only, _ := NewPoller(map[string]string{"chfSAFO": "CHF"})
	only.Endpoint = srv.URL
	if _, _, err := only.PollOnce(context.Background(), nil); err == nil || !strings.Contains(err.Error(), "currency") {
		t.Errorf("err = %v, want the currency change", err)
	}
}

// TestPollOnce_StepGuardWithinTheSeries: a day 100x off its predecessor is refused and counted and never becomes the
// previous NAV, so the next day, a small move from the last accepted one, is recorded; the NAV-age gauge never reads a
// day after the clock.
func TestPollOnce_StepGuardWithinTheSeries(t *testing.T) {
	series := `[{"day":"2026-11-23","amount":{"value":"1.0181","currency":"EUR"}},
	  {"day":"2026-11-24","amount":{"value":"101.82","currency":"EUR"}},
	  {"day":"2026-11-25","amount":{"value":"1.0183","currency":"EUR"}}]`
	var calls atomic.Int32
	srv := fixtureServer(t, &calls, map[string]string{"eurSAFO": series})
	p, _ := NewPoller(map[string]string{"eurSAFO": "EUR"})
	p.Endpoint = srv.URL
	p.Now = func() time.Time { return time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC) }
	step := obs.ExternalPollerRefusedEntriesTotal.WithLabelValues(SourceName, external.RefusedNAVStep)
	before := testutil.ToFloat64(step)
	_, rows, err := p.PollOnce(context.Background(), nil)
	if err != nil || len(rows) != 2 || rows[0].Price.BigInt().String() != "101810000" || rows[1].Price.BigInt().String() != "101830000" {
		t.Fatalf("rows = %+v err %v, want the 23rd and 25th only", rows, err)
	}
	if got := testutil.ToFloat64(step) - before; got != 1 {
		t.Errorf("nav_step refusals = %v, want 1", got)
	}
	if got := testutil.ToFloat64(obs.IssuerNAVAsOfUnix.WithLabelValues(SourceName, "eurSAFO")); got != float64(time.Date(2026, 11, 25, 0, 0, 0, 0, time.UTC).Unix()) {
		t.Errorf("NAV age stamp = %v, want the 25th", got)
	}
}

// TestObserveNAVAge_IgnoresFutureRows: a row dated after now never stamps the gauge, so it cannot read as fresh.
func TestObserveNAVAge_IgnoresFutureRows(t *testing.T) {
	now := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	mk := func(at time.Time) canonical.OracleUpdate {
		u, err := external.NAVUpdate(external.NAVRow{Source: SourceName, Symbol: "UKTBL", Currency: "GBP", Value: "1.03", AsOf: at, Seed: "S-" + at.Format("20060102")}, Decimals)
		if err != nil {
			t.Fatal(err)
		}
		return u
	}
	past, future := now.Add(-36*time.Hour), now.Add(72*time.Hour)
	external.ObserveNAVAge(SourceName, []canonical.OracleUpdate{mk(past), mk(future)}, now)
	if got := testutil.ToFloat64(obs.IssuerNAVAsOfUnix.WithLabelValues(SourceName, "UKTBL")); got != float64(past.Unix()) {
		t.Errorf("gauge = %v, want the past row's %d", got, past.Unix())
	}
}

func TestNAVUpdate_RefusesPrecisionItCannotHold(t *testing.T) {
	_, err := external.NAVUpdate(external.NAVRow{Source: SourceName, Symbol: "EUTBL", Currency: "EUR", Value: "1.0000000001", AsOf: time.Now(), Seed: "x"}, Decimals)
	if err == nil {
		t.Error("a NAV with 10 fractional digits was truncated into 8")
	}
}
