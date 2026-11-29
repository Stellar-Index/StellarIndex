package etherfuse

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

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
