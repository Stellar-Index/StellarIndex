package forex

import (
	"context"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/Stellar-Index/StellarIndex/internal/obs"
	"github.com/Stellar-Index/StellarIndex/internal/sources/external/frankfurter"
)

// TestFrankfurterProvider_HomeBanksRetriedAfterFailure: a failed providers list leaves no home-bank map cached, so the next
// refresh asks again instead of checking pegs without a home bank for the life of the process.
func TestFrankfurterProvider_HomeBanksRetriedAfterFailure(t *testing.T) {
	t.Parallel()
	ecb, _ := os.ReadFile("testdata/frankfurter_ecb_eur.json")
	provs, _ := os.ReadFile("../frankfurter/testdata/v2_providers.json")
	listCalls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/rates":
			_, _ = w.Write(rangeBody(t))
		case "/providers/ECB/rates":
			_, _ = w.Write(ecb)
		case "/providers":
			if listCalls++; listCalls == 1 {
				http.Error(w, "unavailable", http.StatusServiceUnavailable)
				return
			}
			_, _ = w.Write(provs)
		}
	}))
	t.Cleanup(srv.Close)
	p, err := NewFrankfurterProvider(FrankfurterOptions{V2: frankfurter.NewV2().WithBase(srv.URL), Policies: testPolicies()})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	p.spacing, p.now = 0, func() time.Time { return now }
	if _, _, err := p.LatestUSDRates(context.Background()); err != nil {
		t.Fatal(err)
	}
	if p.home != nil {
		t.Fatalf("home banks after a failed list = %v, want nil", p.home)
	}
	now = now.Add(dailyRefetchEvery + time.Minute)
	if _, _, err := p.LatestUSDRates(context.Background()); err != nil {
		t.Fatal(err)
	}
	if listCalls != 2 || len(p.home) == 0 {
		t.Errorf("providers list calls = %d, home banks = %v; want a retry that fills them", listCalls, p.home)
	}
}

// TestFrankfurterProvider_UnwitnessedPeg: a peg with too few witnesses to be refuted reads -1 on the witness gauge and is listed.
func TestFrankfurterProvider_UnwitnessedPeg(t *testing.T) {
	p, _, _ := newTestFrankfurter(t, time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC), time.Time{})
	if _, _, err := p.LatestUSDRates(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := p.UnwitnessedPegs(); !slices.Contains(got, "KYD") {
		t.Errorf("UnwitnessedPegs() = %v, want KYD (no witnesses in the test policy)", got)
	}
	lone := SourcePolicy{Ticker: "XQQ", Kind: PolicyPeg, PegAnchor: "USD", PegTickerUnits: "2", PegAnchorUnits: "1"}
	if p.pegDeparted(lone, "2026-11-27", Resolved{Rate: big.NewRat(2, 1)}) {
		t.Error("an unwitnessed peg departed")
	}
	if v := testutil.ToFloat64(obs.FXPegWitnessDeparted.WithLabelValues("XQQ")); v != -1 {
		t.Errorf("witness gauge = %v, want -1", v)
	}
	if !PegWitnessed([]string{"2", "2"}, nil) || !PegWitnessed(nil, []string{"2", "2", "2"}) || PegWitnessed([]string{"2"}, []string{"2", "x"}) {
		t.Error("PegWitnessed: want two home observations or three others")
	}
}

// TestFrankfurterProvider_ProviderSeriesStaleAfterFiveDays: a provider-policy ticker resolves up to exactly five days after its
// series' newest observation and is withheld at six, with the reason named.
func TestFrankfurterProvider_ProviderSeriesStaleAfterFiveDays(t *testing.T) {
	t.Parallel()
	p, _, _ := newTestFrankfurter(t, time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC), time.Time{})
	if err := p.refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, day := range []string{"2026-11-26", "2026-12-01"} { // BDL's newest observation date, and exactly five days on
		resolved, unresolved := p.resolvedAt(day, resolveLive)
		if _, ok := resolved["LBP"]; !ok {
			t.Errorf("%s: LBP unresolved %v, want it resolved", day, unresolved)
		}
	}
	resolved, unresolved := p.resolvedAt("2026-12-02", resolveLive)
	if _, ok := resolved["LBP"]; ok || !slices.Contains(unresolved, "LBP: "+errProviderStale.Error()) {
		t.Errorf("six days on: LBP resolved=%v unresolved=%v, want withheld as %q", ok, unresolved, errProviderStale)
	}
}

// TestObservations_RecordBaseAndNewestContributor: the ECB series read in its EUR base is logged as EUR-base provider cells,
// and a blend cell carries its newest non-excluded contributor's date.
func TestObservations_RecordBaseAndNewestContributor(t *testing.T) {
	t.Parallel()
	ecb := observations([]frankfurter.Rate{{Date: "2026-11-27", Base: "EUR", Quote: "USD", Rate: "1.0957"}}, "ECB")
	if len(ecb) != 1 || ecb[0].Series != SeriesProvider || ecb[0].Provider != "ECB" || ecb[0].Base != "EUR" || ecb[0].ObsDate != "2026-11-27" {
		t.Errorf("ECB cells = %+v, want one EUR-base provider cell", ecb)
	}
	blend := observations([]frankfurter.Rate{{Date: "2026-11-29", Base: "USD", Quote: "LBP", Rate: "89500", Providers: []frankfurter.ProviderObservation{
		{Key: "BDL", ObsDate: "2026-11-27", Rate: "89500"},
		{Key: "XYZ", ObsDate: "2026-11-28", Rate: "91000", Excluded: true},
		{Key: "IMF", ObsDate: "2026-11-26", Rate: "89500"},
	}}}, "")
	if blend[0].Series != SeriesBlend || blend[0].Base != "USD" || blend[0].ObsDate != "2026-11-27" || len(blend) != 4 {
		t.Errorf("blend cells = %+v, want the blend dated by BDL's 2026-11-27, the excluded 11-28 ignored", blend)
	}
}

// TestWorker_WithExactText: rows the primary wrote carry its text; a standby's row does not.
func TestWorker_WithExactText(t *testing.T) {
	t.Parallel()
	p, _, _ := newTestFrankfurter(t, time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC), time.Time{})
	rates, published, err := p.LatestUSDRates(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	w := (&Worker{}).WithPrimary(p)
	batch := []FXQuote{
		{Bucket: published, Ticker: "EUR", RateUSD: rates["EUR"], Source: FrankfurterSource},
		{Bucket: published, Ticker: "EUR", RateUSD: rates["EUR"], Source: "ecb"},
	}
	w.withExactText(batch)
	if batch[0].RateUSDText != "0.912658574427" || batch[1].RateUSDText != "" {
		t.Errorf("texts = %q / %q, want the primary row only", batch[0].RateUSDText, batch[1].RateUSDText)
	}
}

// TestFrankfurterProvider_ExactTextBehindEachFloat: the provider pairs a float it returned with its decimal text, and nothing
// else.
func TestFrankfurterProvider_ExactTextBehindEachFloat(t *testing.T) {
	t.Parallel()
	p, _, _ := newTestFrankfurter(t, time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC), time.Time{})
	rates, published, err := p.LatestUSDRates(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if text, ok := p.ExactUSDRate("eur", published, rates["EUR"]); !ok || text != "0.912658574427" {
		t.Errorf("EUR exact = %q %v, want the resolved text 0.912658574427", text, ok)
	}
	if _, ok := p.ExactUSDRate("EUR", published, rates["EUR"]*1.01); ok {
		t.Error("a changed float was paired with the published text")
	}
}
