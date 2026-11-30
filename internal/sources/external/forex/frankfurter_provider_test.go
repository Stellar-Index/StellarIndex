package forex

import (
	"context"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/sources/external/frankfurter"
)

const testCitation = "test citation"

func testPolicies() []SourcePolicy {
	from := time.Date(1999, 1, 1, 0, 0, 0, 0, time.UTC)
	row := func(p SourcePolicy) SourcePolicy {
		p.EffectiveFrom, p.Citation = from, testCitation
		return p
	}
	return []SourcePolicy{
		row(SourcePolicy{Ticker: "EUR", Kind: PolicyProvider, ProviderKey: "ECB"}),
		row(SourcePolicy{Ticker: "HKD", Kind: PolicyProvider, ProviderKey: "ECB"}),
		row(SourcePolicy{Ticker: "LBP", Kind: PolicyProvider, ProviderKey: "BDL", SettleHours: 24}),
		row(SourcePolicy{Ticker: "KYD", Kind: PolicyPeg, PegAnchor: "USD", PegTickerUnits: "1", PegAnchorUnits: "1.2"}),
		row(SourcePolicy{Ticker: "MOP", Kind: PolicyPeg, PegAnchor: "HKD", PegTickerUnits: "1.03", PegAnchorUnits: "1"}),
		row(SourcePolicy{Ticker: "GBP", Kind: PolicyBlend, SettleHours: 24}),
		row(SourcePolicy{Ticker: "JMD", Kind: PolicyWithhold}),
	}
}

type fakeObsWriter struct {
	fetches []ObservationFetch
	cells   int
}

func (w *fakeObsWriter) RecordFXObservations(_ context.Context, f ObservationFetch, cells []Observation) (int, error) {
	w.fetches = append(w.fetches, f)
	w.cells += len(cells)
	return len(cells), nil
}

// rangeBody is the captured expand=providers fixture plus a GBP blend row, so the blend path has a cell.
func rangeBody(t *testing.T) []byte {
	t.Helper()
	b, err := os.ReadFile("../frankfurter/testdata/v2_rates_range_providers.json")
	if err != nil {
		t.Fatal(err)
	}
	return []byte(strings.Replace(string(b), "[", `[{"date":"2026-11-27","base":"USD","quote":"GBP","rate":0.76244},`, 1))
}

func newTestFrankfurter(t *testing.T, now time.Time, switchAt time.Time) (*FrankfurterProvider, *fakeObsWriter, *[]string) {
	t.Helper()
	ecb, err := os.ReadFile("testdata/frankfurter_ecb_eur.json")
	if err != nil {
		t.Fatal(err)
	}
	provs, err := os.ReadFile("../frankfurter/testdata/v2_providers.json")
	if err != nil {
		t.Fatal(err)
	}
	var hits []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits = append(hits, r.URL.Path+"?"+r.URL.RawQuery)
		switch r.URL.Path {
		case "/rates":
			_, _ = w.Write(rangeBody(t))
		case "/providers/ECB/rates":
			_, _ = w.Write(ecb)
		case "/providers":
			_, _ = w.Write(provs)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	writer := &fakeObsWriter{}
	p, err := NewFrankfurterProvider(FrankfurterOptions{V2: frankfurter.NewV2().WithBase(srv.URL), Policies: testPolicies(), SwitchAt: switchAt, Writer: writer})
	if err != nil {
		t.Fatal(err)
	}
	p.spacing, p.now = 0, func() time.Time { return now }
	return p, writer, &hits
}

// TestFrankfurterProvider_SwitchClampStaysInsideTheBindsAtWindow: at a switch three days after a fix, the clamped binds_at of
// that fix would break fx_fixings' binds_at <= bar_end + 72 h check and fail the ticker's whole batch; it is left out, and every
// candidate of every ticker stays inside the window.
func TestFrankfurterProvider_SwitchClampStaysInsideTheBindsAtWindow(t *testing.T) {
	t.Parallel()
	switchAt := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	p, _, _ := newTestFrankfurter(t, switchAt.Add(time.Hour), switchAt)
	eur, _, err := p.FixingCandidates(context.Background(), "EUR", switchAt.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(eur) != 1 || !eur[0].BarEnd.Equal(time.Date(2026, 11, 27, 16, 0, 0, 0, time.UTC)) || !eur[0].BindsAt.Equal(switchAt.Add(-FixingBindLag)) {
		t.Errorf("EUR candidates = %+v, want only the 27th's fix, binding from switch_at less the lag", eur)
	}
	for _, ticker := range []string{"EUR", "GBP", "HKD", "KYD", "LBP", "MOP"} {
		bars, _, _ := p.FixingCandidates(context.Background(), ticker, switchAt.Add(time.Hour))
		for _, b := range bars {
			if b.BindsAt.Before(b.BarStart) || b.BindsAt.After(b.BarEnd.Add(72*time.Hour)) {
				t.Errorf("%s bar %v-%v binds at %v, outside fx_fixings' window", ticker, b.BarStart, b.BarEnd, b.BindsAt)
			}
		}
	}
}

func TestFrankfurterProvider_LatestResolvesUnderPolicy(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	p, writer, hits := newTestFrankfurter(t, now, time.Time{})
	rates, published, err := p.LatestUSDRates(context.Background())
	if err != nil {
		t.Fatalf("LatestUSDRates: %v", err)
	}
	if !published.Equal(time.Date(2026, 11, 27, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("publishedAt = %v, want the newest blend value date", published)
	}
	for ticker, want := range map[string]float64{"KYD": 0.833333333333, "LBP": 89500, "GBP": 0.76244, "EUR": 0.912658574427} {
		if got := rates[ticker]; got != want {
			t.Errorf("%s = %v, want %v", ticker, got, want)
		}
	}
	if _, ok := rates["JMD"]; ok {
		t.Error("withheld JMD served")
	}
	if !strings.Contains((*hits)[0], "quotes=EUR%2CGBP%2CHKD%2CKYD%2CLBP%2CMOP") || !strings.Contains((*hits)[1], "base=EUR") {
		t.Errorf("requests = %v, want the blend over served tickers and ECB in its EUR base", *hits)
	}
	if len(writer.fetches) != 2 || writer.fetches[0].HTTPStatus != 200 || writer.cells == 0 {
		t.Errorf("observation log = %+v cells %d, want both fetches logged", writer.fetches, writer.cells)
	}
	if _, _, err := p.LatestUSDRates(context.Background()); err != nil || len(*hits) != 3 {
		t.Errorf("second call within the refetch spacing made %d requests (err %v), want the cached window", len(*hits), err)
	}
}

func TestFrankfurterProvider_DailyFixingSchedule(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	switchAt := time.Date(2026, 11, 27, 0, 0, 0, 0, time.UTC)
	p, _, _ := newTestFrankfurter(t, now, switchAt)
	day := func(d int, h int) time.Time { return time.Date(2026, 11, d, h, 0, 0, 0, time.UTC) }

	eur, _, err := p.FixingCandidates(context.Background(), "EUR", now)
	if err != nil || len(eur) != 2 {
		t.Fatalf("EUR candidates = %+v, %v; want the two ECB dates", eur, err)
	}
	// 1/1.0975 has no finite decimal: 12 places. The 26th's fix predates the switch, so it binds from the bucket ending at the
	// switch: switch_at less the fixing lag.
	if b := eur[0]; b.CloseText != "0.911161731207" || !b.BarEnd.Equal(day(26, 16)) || !b.BindsAt.Equal(switchAt.Add(-FixingBindLag)) ||
		b.Provider != "ECB" || b.Source != FrankfurterSource || b.Grain != GrainDay {
		t.Errorf("EUR 26th = %+v", b)
	}
	if b := eur[1]; !b.BindsAt.Equal(day(27, 16)) {
		t.Errorf("EUR 27th binds at %v, want its 16:00Z fix", b.BindsAt)
	}

	lbp, _, _ := p.FixingCandidates(context.Background(), "LBP", now)
	if len(lbp) != 1 || lbp[0].CloseText != "89500" || !lbp[0].BindsAt.Equal(day(28, 0)) || lbp[0].Provider != "BDL" {
		t.Errorf("LBP = %+v, want BDL's 26th, binding 24h after its bar end", lbp)
	}
	mop, _, _ := p.FixingCandidates(context.Background(), "MOP", now)
	// The anchor is the served HKD rate (12 places), so MOP = 1.03 × that, exactly.
	hkd, _ := new(big.Rat).SetString(RateText(new(big.Rat).Quo(big.NewRat(85774, 10000), big.NewRat(10957, 10000))))
	want := RateText(new(big.Rat).Mul(big.NewRat(103, 100), hkd))
	if len(mop) != 2 || mop[1].CloseText != want || mop[1].Source != FrankfurterSource+"+"+PegSource || mop[1].Provider != "ECB" {
		t.Errorf("MOP = %+v, want 1.03 × HKD on the ECB schedule, carrying the anchor's provider", mop)
	}
	kyd, _, _ := p.FixingCandidates(context.Background(), "KYD", now)
	last := kyd[len(kyd)-1]
	if last.CloseText != "0.833333333333" || !last.BarStart.Equal(day(29, 0)) || !last.BindsAt.Equal(day(29, 0)) {
		t.Errorf("KYD newest = %+v, want tomorrow's peg row binding from its start", last)
	}
	gbp, _, _ := p.FixingCandidates(context.Background(), "GBP", now)
	if len(gbp) != 0 {
		t.Errorf("GBP blend of the 27th written before binds_at − 1h: %+v", gbp)
	}
	if jmd, _, _ := p.FixingCandidates(context.Background(), "JMD", now); len(jmd) != 0 {
		t.Errorf("withheld JMD has bars: %+v", jmd)
	}
}

func TestSourcePolicy_ValidateAndPegExact(t *testing.T) {
	t.Parallel()
	p := SourcePolicy{Ticker: "XPF", Kind: PolicyPeg, PegAnchor: "EUR", PegTickerUnits: "1000", PegAnchorUnits: "8.38"}
	if err := p.Validate(); err == nil {
		t.Error("peg without a citation validated")
	}
	p.Citation = testCitation
	r, err := p.PegRate()
	if err != nil || r.RatString() != "50000/419" {
		t.Errorf("XPF peg = %v, %v; want 50000/419", r, err)
	}
	p.PegAnchorUnits = "0"
	if err := p.Validate(); err == nil {
		t.Error("peg with zero anchor units validated")
	}
	for in, want := range map[string]string{"15/4": "3.75", "5/6": "0.833333333333", "89500": "89500", "1/8": "0.125"} {
		r, _ := new(big.Rat).SetString(in)
		if got := RateText(r); got != want {
			t.Errorf("RateText(%s) = %s, want %s", in, got, want)
		}
	}
}

func TestPegWitnessCheck(t *testing.T) {
	t.Parallel()
	peg := big.NewRat(375, 100)
	cases := []struct {
		name           string
		home, others   []string
		departed, warn bool
	}{
		{"at peg", []string{"3.75", "3.75"}, []string{"3.75", "3.7501", "3.7499"}, false, false},
		{"home off one day", []string{"3.75", "3.80"}, nil, false, true},
		{"home off two days", []string{"3.80", "3.81"}, nil, true, true},
		{"two others far off", nil, []string{"3.90", "3.90"}, false, true},
		{"three others median far off", nil, []string{"3.75", "3.90", "3.90"}, true, true},
		{"witness past 0.5% only", nil, []string{"3.775"}, false, true},
	}
	for _, c := range cases {
		departed, warn := PegWitnessCheck(peg, c.home, c.others)
		if departed != c.departed || warn != c.warn {
			t.Errorf("%s: departed=%v warn=%v, want %v %v", c.name, departed, warn, c.departed, c.warn)
		}
	}
}

func TestCurrencyNamesTable_CoversEveryPolicyTicker(t *testing.T) {
	t.Parallel()
	names := CurrencyNamesTable()
	if names["KYD"] != "Cayman Islands Dollar" || names["USD"] != "US Dollar" || len(names) < 100 {
		t.Errorf("names table = %d rows, KYD %q", len(names), names["KYD"])
	}
	seen := map[string]string{}
	for code, name := range names {
		if strings.TrimSpace(name) == "" {
			t.Errorf("%s has an empty name", code)
		}
		if other, dup := seen[name]; dup {
			t.Errorf("%s and %s share the name %q", code, other, name)
		}
		seen[name] = code
	}
}
