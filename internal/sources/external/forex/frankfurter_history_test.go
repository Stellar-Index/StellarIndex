package forex

import (
	"math/big"
	"testing"

	"github.com/Stellar-Index/StellarIndex/internal/sources/external/frankfurter"
)

// TestECBCrossCheck_ToleratesTheAPIRounding: the API's rebased, rounded ECB entry (8.6015 / 1.0975 = 7.837357…, shown as
// 7.8374) passes; an entry 0.02% away does not.
func TestECBCrossCheck_ToleratesTheAPIRounding(t *testing.T) {
	ecb := []frankfurter.Rate{
		{Date: "2026-11-26", Base: "EUR", Quote: "HKD", Rate: "8.6015"},
		{Date: "2026-11-26", Base: "EUR", Quote: "USD", Rate: "1.0975"},
	}
	blend := func(entry string) []frankfurter.Rate {
		return []frankfurter.Rate{{
			Date: "2026-11-27", Base: "USD", Quote: "HKD", Rate: "7.84",
			Providers: []frankfurter.ProviderObservation{{Key: "ECB", ObsDate: "2026-11-26", Rate: entry}, {Key: "HKMA", ObsDate: "2026-11-27", Rate: "9"}},
		}}
	}
	if n, off := ECBCrossCheck(blend("7.8374"), ecb); n != 1 || len(off) != 0 {
		t.Errorf("rounded entry: checked %d off %v, want 1 and none", n, off)
	}
	if n, off := ECBCrossCheck(blend("7.8390"), ecb); n != 1 || len(off) != 1 {
		t.Errorf("0.02%% entry: checked %d off %v, want it flagged", n, off)
	}
}

// TestHistoryFromECB_CrossesExactlyAndResolvesPegs: ECB tickers are crossed from ECB's EUR base exactly (never from the
// API's rounded USD rebasing), pegs follow their anchor, and a ticker the ECB series cannot serve gets no row.
func TestHistoryFromECB_CrossesExactlyAndResolvesPegs(t *testing.T) {
	recs := []frankfurter.Rate{
		{Date: "2026-11-26", Base: "EUR", Quote: "HKD", Rate: "8.6015"},
		{Date: "2026-11-26", Base: "EUR", Quote: "USD", Rate: "1.0975"},
		{Date: "2026-11-26", Base: "EUR", Quote: "GBP", Rate: "0.83755"},
	}
	got := map[string]HistoryRow{}
	for _, r := range HistoryFromECB(recs, testPolicies()) {
		got[r.Ticker] = r
	}
	hkd := new(big.Rat).Quo(big.NewRat(86015, 10000), big.NewRat(10975, 10000))
	want := map[string]HistoryRow{
		"EUR": {Date: "2026-11-26", Ticker: "EUR", Rate: RateText(new(big.Rat).Inv(big.NewRat(10975, 10000))), Source: HistoricalSource},
		"HKD": {Date: "2026-11-26", Ticker: "HKD", Rate: RateText(hkd), Source: HistoricalSource},
		"KYD": {Date: "2026-11-26", Ticker: "KYD", Rate: RateText(big.NewRat(5, 6)), Source: PegSource},
	}
	hkdServed, _ := new(big.Rat).SetString(RateText(hkd))
	want["MOP"] = HistoryRow{
		Date: "2026-11-26", Ticker: "MOP", Source: HistoricalSource + "+" + PegSource,
		Rate: RateText(new(big.Rat).Mul(big.NewRat(103, 100), hkdServed)),
	}
	if len(got) != len(want) {
		t.Fatalf("rows %v, want exactly %v (GBP is blend, LBP a home bank, JMD withheld)", got, want)
	}
	for tk, w := range want {
		if got[tk] != w {
			t.Errorf("%s = %+v, want %+v", tk, got[tk], w)
		}
	}
	if got["EUR"].Rate == "0.91116" {
		t.Error("EUR took the API's rounded USD rebasing")
	}
}
