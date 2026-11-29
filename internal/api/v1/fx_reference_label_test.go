package v1_test

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	v1 "github.com/Stellar-Index/StellarIndex/internal/api/v1"
	"github.com/Stellar-Index/StellarIndex/internal/storage/timescale"
)

// fxRefOptions wires a fiat/fiat cross only: no market for the pair, an EUR fixing and an EUR forex-snapshot entry, both
// observed at fxAt.
func fxRefOptions(fxAt time.Time, fixings *stubFXFixings) v1.Options {
	return v1.Options{
		Prices: &stubPriceReader{err: v1.ErrPriceNotFound},
		Currencies: &stubCurrenciesReader{snap: &v1.CurrenciesSnapshot{
			Currencies:  []v1.CurrencyEntry{{Ticker: "EUR", Name: "Euro", RateUSD: 0.92, UpdatedAt: fxAt}},
			PublishedAt: fxAt,
		}},
		FXFixings: fixings,
	}
}

// TestFiatCross_PriceTypeIsFXReference: a fiat/fiat answer is one provider's reference rate, not a volume-weighted average of
// trades, so every price surface that serves it says reference_rate (price_authority's word for it), never vwap.
func TestFiatCross_PriceTypeIsFXReference(t *testing.T) {
	now := time.Now().UTC()
	barEnd := now.Add(-timescale.FXFixingLag).Truncate(time.Hour)
	ts := startHTTPTest(t, v1.New(fxRefOptions(now, fixingsOf(hourlyFixing("EUR", "0.92", barEnd)))).Handler())
	for _, tc := range []struct {
		name, path string
		row        func([]byte) (v1.PriceSnapshot, error)
	}{
		{"price", "/v1/price?asset=fiat:EUR&quote=fiat:USD", singleRow},
		{"batch", "/v1/price/batch?asset_ids=fiat:EUR&quote=fiat:USD", batchRow},
		{"tip", "/v1/price/tip?asset=fiat:EUR&quote=fiat:USD", singleRow},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status, body := getBody(t, ts.URL+tc.path)
			if status != http.StatusOK {
				t.Fatalf("status = %d, want 200: %s", status, body)
			}
			row, err := tc.row([]byte(body))
			if err != nil {
				t.Fatalf("decode: %v: %s", err, body)
			}
			if row.PriceType != "reference_rate" {
				t.Errorf("price_type = %q, want reference_rate: an FX reference rate is not a trade-derived average", row.PriceType)
			}
		})
	}
}

// TestPriceTip_StaleFXSnapshotIsWithheld: the tip cannot flag staleness (flags.stale is always false there), so a forex
// snapshot older than the cross's age bound answers a named price-withheld 404, the reason /v1/price gives when no fixing
// binds within the same bound, never an unexplained not-found and never the old rate.
func TestPriceTip_StaleFXSnapshotIsWithheld(t *testing.T) {
	stale := time.Now().UTC().Add(-staleFXAge)
	ts := startHTTPTest(t, v1.New(fxRefOptions(stale, fixingsOf())).Handler())
	for _, path := range []string{
		"/v1/price/tip?asset=fiat:EUR&quote=fiat:USD",
		"/v1/price/tip/stream?asset=fiat:EUR&quote=fiat:USD",
		"/v1/price?asset=fiat:EUR&quote=fiat:USD",
	} {
		status, body := getBody(t, ts.URL+path)
		var problem struct{ Type, Reason string }
		_ = json.Unmarshal([]byte(body), &problem)
		if status != http.StatusNotFound || problem.Type != "https://api.stellarindex.io/errors/price-withheld" ||
			problem.Reason != "fx_leg_unavailable" {
			t.Errorf("%s: %d %s, want a price-withheld 404 with reason fx_leg_unavailable", path, status, body)
		}
	}
}

func singleRow(body []byte) (v1.PriceSnapshot, error) {
	var env struct {
		Data v1.PriceSnapshot `json:"data"`
	}
	err := json.Unmarshal(body, &env)
	return env.Data, err
}

func batchRow(body []byte) (v1.PriceSnapshot, error) {
	var env struct {
		Data []v1.PriceSnapshot `json:"data"`
	}
	if err := json.Unmarshal(body, &env); err != nil || len(env.Data) != 1 {
		return v1.PriceSnapshot{}, err
	}
	return env.Data[0], nil
}
