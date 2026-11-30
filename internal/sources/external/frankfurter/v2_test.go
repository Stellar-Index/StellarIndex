package frankfurter

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// fixtureServer serves testdata files by request path and records each query string.
func fixtureServer(t *testing.T, routes map[string]string) (*V2, *[]string) {
	t.Helper()
	var queries []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		queries = append(queries, r.URL.Path+"?"+r.URL.RawQuery)
		name, ok := routes[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		body, err := os.ReadFile(filepath.Join("testdata", name))
		if err != nil {
			t.Errorf("fixture %s: %v", name, err)
		}
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)
	return NewV2().WithBase(srv.URL), &queries
}

func TestV2ProviderRates_KeepsUpstreamDecimalTextExactly(t *testing.T) {
	t.Parallel()
	v, queries := fixtureServer(t, map[string]string{"/providers/BDL/rates": "v2_provider_bdl_rates.json"})
	from := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	got, err := v.ProviderRates(context.Background(), "BDL", RangeQuery{From: from, To: from.AddDate(0, 0, 7), Quotes: []string{"LBP"}})
	if err != nil {
		t.Fatalf("ProviderRates: %v", err)
	}
	if len(got) != 4 || got[0].Rate != "89500.0" || got[0].Date != "2026-11-20" || got[3].Date != "2026-11-26" {
		t.Fatalf("BDL series = %+v, want 4 days of the text 89500.0 from 2026-11-20", got)
	}
	if want := "/providers/BDL/rates?base=USD&from=2026-11-20&quotes=LBP&to=2026-11-27"; (*queries)[0] != want {
		t.Errorf("request = %s, want %s", (*queries)[0], want)
	}
}

func TestV2Rates_DecodesProviderObservations(t *testing.T) {
	t.Parallel()
	v, queries := fixtureServer(t, map[string]string{"/rates": "v2_rates_range_providers.json"})
	from := time.Date(2026, 11, 26, 0, 0, 0, 0, time.UTC)
	got, err := v.Rates(context.Background(), RangeQuery{From: from, To: from.AddDate(0, 0, 1), Quotes: []string{"EUR", "KYD", "LBP"}, Providers: true})
	if err != nil {
		t.Fatalf("Rates: %v", err)
	}
	if want := "/rates?base=USD&expand=providers&from=2026-11-26&quotes=EUR%2CKYD%2CLBP&to=2026-11-27"; (*queries)[0] != want {
		t.Errorf("request = %s, want %s", (*queries)[0], want)
	}
	if len(got) != 6 {
		t.Fatalf("records = %d, want 6", len(got))
	}
	eur := got[3]
	if eur.Quote != "EUR" || eur.Date != "2026-11-27" || eur.Rate != "0.91163" || len(eur.Providers) != 6 {
		t.Fatalf("EUR 11-27 = %+v", eur)
	}
	// The blend's value date is the requested day; each provider carries the day it published.
	if p := eur.Providers[0]; p.Key != "BDL" || p.ObsDate != "2026-11-26" || p.Rate != "0.91124" || p.Excluded {
		t.Errorf("BDL entry = %+v, want its 2026-11-26 observation, included", p)
	}
	if p := eur.Providers[4]; p.Key != "CBG" || !p.Excluded {
		t.Errorf("CBG entry = %+v, want excluded", p)
	}
	if kyd := got[4]; kyd.Quote != "KYD" || kyd.Rate != "0.8372" || kyd.Providers != nil {
		t.Errorf("KYD without providers = %+v", kyd)
	}
	if lbp := got[5]; lbp.Rate != "90131" || lbp.Providers[0].Rate != "89500" {
		t.Errorf("LBP = %+v, want blend 90131 and BDL 89500", lbp)
	}
}

func TestV2Latest_IdentityAndMixedValueDates(t *testing.T) {
	t.Parallel()
	v, queries := fixtureServer(t, map[string]string{"/rates": "v2_rates_latest.json"})
	got, err := v.Latest(context.Background(), nil)
	if err != nil {
		t.Fatalf("Latest: %v", err)
	}
	if (*queries)[0] != "/rates?base=USD" {
		t.Errorf("request = %s, want /rates?base=USD", (*queries)[0])
	}
	dates := map[string]string{}
	for _, r := range got {
		dates[r.Quote] = r.Date + " " + r.Rate
	}
	for quote, want := range map[string]string{"USD": "2026-11-29 1.0", "KYD": "2026-11-27 0.8372", "SAR": "2026-11-29 3.75", "ADA": "2026-11-28 6.8695"} {
		if dates[quote] != want {
			t.Errorf("%s = %q, want %q", quote, dates[quote], want)
		}
	}
}

func TestV2ProvidersAndCurrencies_Decode(t *testing.T) {
	t.Parallel()
	v, _ := fixtureServer(t, map[string]string{"/providers": "v2_providers.json", "/currencies": "v2_currencies.json"})
	provs, err := v.Providers(context.Background())
	if err != nil {
		t.Fatalf("Providers: %v", err)
	}
	if len(provs) != 2 || provs[1].Key != "ECB" || provs[1].PivotCurrency != "EUR" || provs[0].RateType != "official rate" ||
		provs[0].DataURL != "https://www.bdl.gov.lb/currentrate.php" {
		t.Fatalf("providers = %+v", provs)
	}
	curs, err := v.Currencies(context.Background())
	if err != nil {
		t.Fatalf("Currencies: %v", err)
	}
	if len(curs) != 4 || curs[2].Code != "KYD" || curs[2].Name != "Cayman Islands Dollar" || curs[0].Type != "crypto" {
		t.Fatalf("currencies = %+v", curs)
	}
}

func TestV2_RefusesBadRecordsAndFlagsRateLimit(t *testing.T) {
	t.Parallel()
	cases := map[string]string{
		"zero rate":      `[{"date":"2026-11-27","base":"USD","quote":"EUR","rate":0}]`,
		"negative rate":  `[{"date":"2026-11-27","base":"USD","quote":"EUR","rate":-1.5}]`,
		"other base":     `[{"date":"2026-11-27","base":"EUR","quote":"USD","rate":1.09}]`,
		"bad date":       `[{"date":"27/11/2026","base":"USD","quote":"EUR","rate":0.9}]`,
		"bad provider":   `[{"date":"2026-11-27","base":"USD","quote":"EUR","rate":0.9,"providers":[{"key":"ECB","date":"2026-11-27","rate":0}]}]`,
		"lowercase code": `[{"date":"2026-11-27","base":"USD","quote":"eur","rate":0.9}]`,
	}
	for name, body := range cases {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(body)) }))
		_, err := NewV2().WithBase(srv.URL).Latest(context.Background(), nil)
		srv.Close()
		if err == nil {
			t.Errorf("%s: decoded without error", name)
		}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTooManyRequests) }))
	defer srv.Close()
	if _, err := NewV2().WithBase(srv.URL).Latest(context.Background(), nil); !errors.Is(err, ErrRateLimited) {
		t.Errorf("429: err = %v, want ErrRateLimited", err)
	}
	if _, err := NewV2().ProviderRates(context.Background(), "../x", RangeQuery{}); err == nil {
		t.Error("path-traversing provider key accepted")
	}
}

func TestExactDecimal(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"89500.0": "89500.0", "0.91163": "0.91163", "90131": "90131", "1.0": "1.0",
		"1.2e-05": "0.000012", "1E+5": "100000", "3.75e0": "3.75", "2.5e-1": "0.25",
	} {
		got, err := ExactDecimal(in)
		if err != nil || got != want {
			t.Errorf("ExactDecimal(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{"0", "-1", "0.0", "1/2", "abc", "", "-1e3"} {
		if got, err := ExactDecimal(in); err == nil {
			t.Errorf("ExactDecimal(%q) = %q, want an error", in, got)
		}
	}
}
