package v1_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	v1 "github.com/Stellar-Index/StellarIndex/internal/api/v1"
	"github.com/Stellar-Index/StellarIndex/internal/domain"
	"github.com/Stellar-Index/StellarIndex/internal/storage/timescale"
)

// dailyFXFixings is stubFXFixings behind the daily primary's read policy, with fx_source_policy rows.
type dailyFXFixings struct {
	stubFXFixings
	active   bool
	policies []domain.FXSourcePolicy
}

func (f *dailyFXFixings) FXReadPolicy() timescale.FXReadPolicy {
	if f.active {
		return timescale.FXReadPolicyFor("frankfurter")
	}
	return timescale.FXReadPolicy{}
}

func (f *dailyFXFixings) FXSourcePolicies(context.Context) ([]domain.FXSourcePolicy, error) {
	return f.policies, nil
}

func dailyFixing(ticker, rate string, day time.Time, provider string) timescale.FXFixingBinding {
	return timescale.FXFixingBinding{
		FXFixing: timescale.FXFixing{
			Ticker: ticker, Grain: timescale.FXGrainDay, BarStart: day, BarEnd: day.Add(16 * time.Hour), BindsAt: day.Add(16 * time.Hour),
			RateUSD: rate, Source: "frankfurter", Provider: provider,
		},
		Resolution: timescale.FXResolutionDaily,
	}
}

func fxPolicy(ticker, kind, rateKind, confidence string) domain.FXSourcePolicy {
	return domain.FXSourcePolicy{
		Ticker: ticker, EffectiveFrom: time.Date(1999, 1, 1, 0, 0, 0, 0, time.UTC), Kind: kind,
		RateKind: rateKind, Confidence: confidence, Citation: "test",
	}
}

type basisRow struct {
	FXValueDate  *string `json:"fx_value_date"`
	FXRateKind   *string `json:"fx_rate_kind"`
	FXConfidence *string `json:"fx_confidence"`
	FXResolution string  `json:"fx_resolution"`
}

// TestPriceClosedFX_DailyRatesCarryTheirBasis: under the daily primary every closed fiat answer names the value date, rate kind
// and confidence of the rate it rests on (a cross takes the older date and the disputed flag of either leg); a currency the
// policy withholds, or no policy row covers, is withheld even though a fixing binds; under the hourly vendor none of the three
// fields appears.
func TestPriceClosedFX_DailyRatesCarryTheirBasis(t *testing.T) {
	day := time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, -1)
	if time.Now().UTC().Before(day.Add(16*time.Hour + timescale.FXFixingLag)) {
		day = day.AddDate(0, 0, -1)
	}
	fixings := &dailyFXFixings{
		stubFXFixings: *fixingsOf(
			dailyFixing("EUR", "0.9104", day, "ECB"),
			dailyFixing("CDF", "2840.5", day.AddDate(0, 0, -1), "BCCCD"),
			dailyFixing("JMD", "158.1", day, ""),
			dailyFixing("GBP", "0.7902", day, "ECB"), // no policy row covers it
		),
		active: true,
		policies: []domain.FXSourcePolicy{
			fxPolicy("EUR", "provider", "reference", "normal"),
			fxPolicy("CDF", "provider", "reference", "disputed"),
			fxPolicy("JMD", "withhold", "reference", "normal"),
		},
	}
	srv := v1.New(v1.Options{
		Prices:     closedLegReader("0.3", time.Now().UTC().Truncate(time.Minute)),
		Currencies: panickingCurrencies{},
		FXFixings:  fixings,
	})
	ts := startHTTPTest(t, srv.Handler())

	read := func(path string) basisRow {
		t.Helper()
		status, env, body := getCross(t, ts.URL+path)
		if status != http.StatusOK {
			t.Fatalf("%s: status %d: %s", path, status, body)
		}
		var row basisRow
		if err := json.Unmarshal(env.Data, &row); err != nil {
			t.Fatal(err)
		}
		return row
	}
	want := func(path string, row basisRow, date, kind, confidence string) {
		t.Helper()
		if row.FXValueDate == nil || *row.FXValueDate != date || row.FXRateKind == nil || *row.FXRateKind != kind ||
			row.FXConfidence == nil || *row.FXConfidence != confidence || row.FXResolution != timescale.FXResolutionDaily {
			t.Errorf("%s: basis %+v, want %s/%s/%s daily", path, row, date, kind, confidence)
		}
	}
	d, older := day.Format(time.DateOnly), day.AddDate(0, 0, -1).Format(time.DateOnly)
	want("EUR in USD", read("/v1/price?asset=fiat:EUR&quote=fiat:USD"), d, "reference", "normal")
	want("XLM in EUR", read("/v1/price?asset=native&quote=fiat:EUR"), d, "reference", "normal")
	want("EUR in CDF", read("/v1/price?asset=fiat:EUR&quote=fiat:CDF"), older, "reference", "disputed")

	for _, path := range []string{"/v1/price?asset=fiat:JMD&quote=fiat:USD", "/v1/price?asset=native&quote=fiat:GBP"} {
		status, body := getBody(t, ts.URL+path)
		if status != http.StatusNotFound || !strings.Contains(body, "FX leg unavailable") {
			t.Errorf("%s: want a withheld FX leg, got %d: %s", path, status, body)
		}
	}

	// The tip under the daily primary converts at the newest committed reference rate and carries the same label; a withheld
	// currency is withheld there too, and the live snapshot (panickingCurrencies) is never read.
	tipWant := func(path, date, kind, confidence string) {
		t.Helper()
		row := read(path)
		if row.FXValueDate == nil || *row.FXValueDate != date || row.FXRateKind == nil || *row.FXRateKind != kind ||
			row.FXConfidence == nil || *row.FXConfidence != confidence {
			t.Errorf("%s: basis %+v, want %s/%s/%s", path, row, date, kind, confidence)
		}
	}
	tipWant("/v1/price/tip?asset=fiat:EUR&quote=fiat:USD", d, "reference", "normal")
	tipWant("/v1/price/tip?asset=native&quote=fiat:EUR", d, "reference", "normal")
	tipWant("/v1/price/tip?asset=fiat:EUR&quote=fiat:CDF", older, "reference", "disputed")
	for _, path := range []string{"/v1/price/tip?asset=fiat:JMD&quote=fiat:USD", "/v1/price/tip?asset=native&quote=fiat:JMD"} {
		if status, body := getBody(t, ts.URL+path); status != http.StatusNotFound {
			t.Errorf("%s: want JMD withheld on the tip, got %d: %s", path, status, body)
		}
	}

	fixings.active = false
	hourly := v1.New(v1.Options{
		Prices:     closedLegReader("0.3", time.Now().UTC().Truncate(time.Minute)),
		Currencies: panickingCurrencies{},
		FXFixings:  fixings,
	})
	hts := startHTTPTest(t, hourly.Handler())
	_, _, body := getCross(t, hts.URL+"/v1/price?asset=fiat:JMD&quote=fiat:USD")
	for _, k := range []string{"fx_value_date", "fx_rate_kind", "fx_confidence"} {
		if strings.Contains(body, k) {
			t.Errorf("hourly-vendor rule: %s on the wire: %s", k, body)
		}
	}
}

// TestSources_ListsTheDailyFXPrimaryOnlyFromTheSwitch: before forex.switch_at /v1/sources lists no daily-primary label, so its
// output is what it was under the hourly vendor; from the switch it lists them.
func TestSources_ListsTheDailyFXPrimaryOnlyFromTheSwitch(t *testing.T) {
	for _, active := range []bool{false, true} {
		srv := v1.New(v1.Options{FXFixings: &dailyFXFixings{stubFXFixings: *fixingsOf(), active: active}})
		ts := startHTTPTest(t, srv.Handler())
		status, body := getBody(t, ts.URL+"/v1/sources")
		if status != http.StatusOK {
			t.Fatalf("active=%v: status %d: %s", active, status, body)
		}
		for _, name := range []string{`"frankfurter"`, `"frankfurter-historical"`, `"fx-peg"`} {
			if strings.Contains(body, `"name":`+name) != active {
				t.Errorf("active=%v: %s listed = %v", active, name, !active)
			}
		}
	}
}
