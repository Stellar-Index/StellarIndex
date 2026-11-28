package collateraljump

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"

	"github.com/Stellar-Index/StellarIndex/internal/canonical"
	"github.com/Stellar-Index/StellarIndex/internal/obs"
	"github.com/Stellar-Index/StellarIndex/internal/sources/blend"
	"github.com/Stellar-Index/StellarIndex/internal/storage/timescale"
)

const (
	ustryIssuer = "GCRYUGD5NVARGXT56XEZI5CIFCQETYHAPQQTHO2O3IQZTHDH4LATMYWC"
	ustrySAC    = "CBLV4ATSIWU67CFSQU2NVRKINQIKUZ2ODSZBUJTJ43VJVRSBTZYOPNUR"
	ustry       = "USTRY-" + ustryIssuer
)

func rat(s string) *big.Rat {
	r, ok := new(big.Rat).SetString(s)
	if !ok {
		panic(s)
	}
	return r
}

// sums is a window holding baseVol raw base units at price, carrying usd of USD volume; "" price is an empty window.
func sums(price, baseVol, usd string) timescale.PairWindowSums {
	if price == "" {
		return timescale.PairWindowSums{BaseLeg: new(big.Rat), QuoteLeg: new(big.Rat), USDVolume: new(big.Rat)}
	}
	b := rat(baseVol)
	return timescale.PairWindowSums{BaseLeg: b, QuoteLeg: new(big.Rat).Mul(b, rat(price)), USDVolume: rat(usd), Trades: 1}
}

func TestVWAPMoveRule(t *testing.T) {
	base := sums("1", "1000", "1000")
	cases := []struct {
		name     string
		routes   [][]legSums
		wantMove string // "" = no observation
		fires    bool
	}{
		{"jump up", [][]legSums{{{sums("1.2", "10", "12"), base}}}, "1/5", true},
		{"jump down", [][]legSums{{{sums("0.85", "10", "8.5"), base}}}, "-3/20", true},
		{"exactly 10% does not fire", [][]legSums{{{sums("1.1", "10", "11"), base}}}, "1/10", false},
		{"exactly -10% does not fire", [][]legSums{{{sums("0.9", "10", "9"), base}}}, "-1/10", false},
		{"just over 10% fires", [][]legSums{{{sums("1.1000001", "10", "11"), base}}}, "1000001/10000000", true},
		{"window below $1 is no observation", [][]legSums{{{sums("5", "0.1", "0.99"), base}}}, "", false},
		{"window exactly $1 observes", [][]legSums{{{sums("5", "0.2", "1"), base}}}, "4", true},
		{"no window trades is no observation", [][]legSums{{{sums("", "", ""), base}}}, "", false},
		{"missing 24h baseline is no observation", [][]legSums{{{sums("5", "10", "50"), sums("", "", "")}}}, "", false},
		// The oracle-moving print: one 0.0501 USTRY trade at 106.737283 USDC against a ~1.0574 trailing average.
		{
			"Feb-22 USTRY print fires",
			[][]legSums{{{sums("106.737283", "501000", "5.35"), sums("1.0574", "260000000", "27.73")}}},
			new(big.Rat).Sub(new(big.Rat).Quo(rat("106.737283"), rat("1.0574")), big.NewRat(1, 1)).RatString(), true,
		},
		// XLM up 20% against USDC while the asset's USD price is flat: the asset/XLM book falls by 1/1.2 and the legs cancel.
		{"XLM's own move cancels on the XLM route", [][]legSums{
			{{sums("", "", ""), sums("", "", "")}},
			{{sums("2.5", "100", "60"), sums("3", "10000", "6000")}, {sums("0.24", "1000", "240"), sums("0.2", "100000", "20000")}},
		}, "0", false},
		{"the larger route move wins", [][]legSums{
			{{sums("1.05", "10", "10.5"), base}},
			{{sums("1.5", "10", "3"), sums("1", "1000", "200")}, {sums("0.2", "1000", "200"), sums("0.2", "100000", "20000")}},
		}, "1/2", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			m, ok := vwapMove(c.routes)
			if c.wantMove == "" {
				if ok {
					t.Fatalf("got move %s, want no observation", m.RatString())
				}
				return
			}
			if !ok || m.RatString() != c.wantMove {
				t.Fatalf("move = %v (ok=%v), want %s", m, ok, c.wantMove)
			}
			if Fires(m) != c.fires {
				t.Fatalf("Fires(%s) = %v, want %v", m.RatString(), !c.fires, c.fires)
			}
		})
	}
}

type pairCall struct{ base, quote []string }

// The pinned on-chain quote sets: every leg is quoted in one of them.
var (
	usdcQuoteKeys = []string{usdcClassic, usdcSAC}
	xlmQuoteKeys  = []string{"native", canonical.XLMSacContractID}
)

// fakePrices serves legs and asserts every read's keys and time bounds against the evaluated window ending at windowEnd.
type fakePrices struct {
	t      *testing.T
	legs   map[string]legSums // "<first base key>|<first quote key>"
	err    error
	oracle *canonical.OracleUpdate
	calls  []pairCall
	end    time.Time // the evaluated window's end; zero is windowEnd
}

func (f *fakePrices) windowEnd() time.Time {
	if f.end.IsZero() {
		return windowEnd
	}
	return f.end
}

func (f *fakePrices) checkKeys(base, quote []string) {
	f.t.Helper()
	if !slices.Equal(quote, usdcQuoteKeys) && !slices.Equal(quote, xlmQuoteKeys) {
		f.t.Errorf("quote keys %v, want exactly %v or %v", quote, usdcQuoteKeys, xlmQuoteKeys)
	}
	if len(base) == 0 || slices.ContainsFunc(base, func(k string) bool { return strings.HasPrefix(k, "crypto:") || slices.Contains(quote, k) }) {
		f.t.Errorf("base keys %v: empty, off-chain, or overlapping the quote %v", base, quote)
	}
}

func (f *fakePrices) PairWindowSums(_ context.Context, base, quote []string, baselineStart, windowStart, end time.Time) (timescale.PairWindowSums, timescale.PairWindowSums, error) {
	f.t.Helper()
	f.checkKeys(base, quote)
	if !end.Equal(f.windowEnd()) || !windowStart.Equal(end.Add(-Window)) || !baselineStart.Equal(windowStart.Add(-Baseline)) {
		f.t.Errorf("bounds (%s, %s, %s), want the 24h before a 5-minute window ending %s", baselineStart, windowStart, end, f.windowEnd())
	}
	f.calls = append(f.calls, pairCall{base, quote})
	if f.err != nil {
		return timescale.PairWindowSums{}, timescale.PairWindowSums{}, f.err
	}
	l, ok := f.legs[base[0]+"|"+quote[0]]
	if !ok {
		return sums("", "", ""), sums("", "", ""), nil
	}
	return l.window, l.baseline, nil
}

func (f *fakePrices) LatestOracleObservationSince(_ context.Context, source string, base, quote []string, since time.Time) (*canonical.OracleUpdate, error) {
	f.t.Helper()
	f.checkKeys(base, quote)
	if source != "reflector-dex" || !slices.Equal(quote, usdcQuoteKeys) || !since.Equal(f.windowEnd().Add(-30*time.Minute)) {
		f.t.Errorf("oracle read (%s, quote %v, since %s), want reflector-dex in USDC since 30 min before %s", source, quote, since, f.windowEnd())
	}
	return f.oracle, nil
}

// fakeLending is one served Blend pool holding cfgs, one pool of an unknown factory and one non-BLNT-factory BLNT entry, both
// holding a collateral reserve that must not be observed.
type fakeLending struct {
	cfgs map[string]blend.ReserveConfig
}

const untrackedCollateral = "CUNTRACKEDAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"

func (f fakeLending) ListProtocolContracts(_ context.Context, source string) ([]timescale.ProtocolContract, error) {
	if source == blend.SourceName {
		return []timescale.ProtocolContract{{ContractID: "CPOOL", FactoryID: blend.MainnetPoolFactory}, {ContractID: "CSPAM", FactoryID: "CSOMEOTHERFACTORY"}}, nil
	}
	return []timescale.ProtocolContract{{ContractID: "CBLNTSPAM", FactoryID: "CSOMEOTHERFACTORY"}}, nil
}

func (f fakeLending) BlendReserveConfigs(_ context.Context, pool string) (map[string]blend.ReserveConfig, error) {
	if pool != "CPOOL" {
		return map[string]blend.ReserveConfig{untrackedCollateral: {CFactor: 9_000_000, Decimals: 7}}, nil
	}
	return f.cfgs, nil
}

func (fakeLending) BLNTReserveConfigMetadata(context.Context, string) (map[string][]byte, error) {
	return nil, nil
}

// gauge returns the jump gauge's value for (asset, rule) and whether the series exists.
func gauge(t *testing.T, asset, rule string) (float64, bool) {
	t.Helper()
	ch := make(chan prometheus.Metric, 64)
	obs.LendingCollateralPriceJump.Collect(ch)
	close(ch)
	for m := range ch {
		var pb dto.Metric
		if err := m.Write(&pb); err != nil {
			t.Fatal(err)
		}
		labels := map[string]string{}
		for _, l := range pb.GetLabel() {
			labels[l.GetName()] = l.GetValue()
		}
		if labels["asset"] == asset && labels["rule"] == rule {
			return pb.GetGauge().GetValue(), true
		}
	}
	return 0, false
}

var windowEnd = time.Date(2026, 2, 22, 0, 15, 0, 0, time.UTC)

func feb22Detector(prices *fakePrices) *Detector {
	d := New(fakeLending{cfgs: map[string]blend.ReserveConfig{
		ustrySAC: {CFactor: 9_000_000, Decimals: 7},
		usdcSAC:  {CFactor: 9_500_000, Decimals: 7},
		"CBORROWONLYAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA": {CFactor: 0, Decimals: 7},
	}}, prices, Options{})
	d.SetResolveSAC(func(_ context.Context, id string) (string, bool) {
		if id == ustrySAC {
			return ustry, true
		}
		return "", false
	})
	return d
}

func TestEvaluateWindow_Feb22FiresAndUSDCIsNumeraire(t *testing.T) {
	obs.LendingCollateralPriceJump.Reset()
	prices := &fakePrices{
		t:    t,
		legs: map[string]legSums{ustry + "|" + usdcClassic: {sums("106.737283", "501000", "5.35"), sums("1.0574", "260000000", "27.73")}},
		oracle: &canonical.OracleUpdate{
			Asset: mustAsset(ustrySAC), Quote: mustAsset(usdcSAC),
			Price: canonical.NewAmount(big.NewInt(10_674_000_000_000_000)), Decimals: 14, Timestamp: windowEnd.Add(-time.Minute),
		},
	}
	feb22Detector(prices).EvaluateWindow(context.Background(), windowEnd)

	v, ok := gauge(t, ustry, RuleVWAP)
	if !ok || v < 99.9 || v > 100 {
		t.Fatalf("USTRY %s = %v (present=%v), want ~+99.94", RuleVWAP, v, ok)
	}
	if v, ok := gauge(t, ustry, RuleOracle); !ok || v < 99.9 || v > 100 {
		t.Fatalf("USTRY %s = %v (present=%v), want ~+99.95 (round 106.74 vs 1.0574)", RuleOracle, v, ok)
	}
	if n := testutil.CollectAndCount(obs.LendingCollateralPriceJump); n != 2 {
		t.Fatalf("gauge has %d series, want 2: USDC is the numeraire and a c_factor-0 reserve is not collateral", n)
	}
	for _, c := range prices.calls {
		if slices.Contains(c.base, usdcClassic) && slices.Contains(c.quote, usdcClassic) {
			t.Fatalf("USDC was read against itself: %+v", c)
		}
	}
}

func TestEvaluateWindow_ThinNextWindowRemovesTheSeries(t *testing.T) {
	obs.LendingCollateralPriceJump.Reset()
	prices := &fakePrices{t: t, legs: map[string]legSums{ustry + "|" + usdcClassic: {sums("106.737283", "501000", "5.35"), sums("1.0574", "260000000", "27.73")}}}
	d := feb22Detector(prices)
	d.EvaluateWindow(context.Background(), windowEnd)
	if _, ok := gauge(t, ustry, RuleVWAP); !ok {
		t.Fatal("no observation on the firing window")
	}
	prices.legs = map[string]legSums{ustry + "|" + usdcClassic: {sums("", "", ""), sums("1.0574", "260000000", "27.73")}}
	prices.end = windowEnd.Add(Window)
	d.EvaluateWindow(context.Background(), prices.end)
	if v, ok := gauge(t, ustry, RuleVWAP); ok {
		t.Fatalf("a window with no trades left the series at %v; want it absent, not 0", v)
	}
}

func TestEvaluateWindow_ReadErrorCountsAndEmitsNothing(t *testing.T) {
	obs.LendingCollateralPriceJump.Reset()
	before := testutil.ToFloat64(obs.LendingCollateralPriceJumpReadErrorsTotal.WithLabelValues(obs.CollateralJumpStageVWAP))
	prices := &fakePrices{t: t, err: errors.New("pg down")}
	feb22Detector(prices).EvaluateWindow(context.Background(), windowEnd)
	after := testutil.ToFloat64(obs.LendingCollateralPriceJumpReadErrorsTotal.WithLabelValues(obs.CollateralJumpStageVWAP))
	if after-before != 1 {
		t.Fatalf("vwap read errors rose by %v, want 1 (one collateral asset read)", after-before)
	}
	if n := testutil.CollectAndCount(obs.LendingCollateralPriceJump); n != 0 {
		t.Fatalf("gauge has %d series after a failed read, want 0", n)
	}
}

func TestEvaluateWindow_XLMAliasForms(t *testing.T) {
	// A reserve names XLM by its SAC; the observation is keyed by native, and the read covers both on-chain forms.
	obs.LendingCollateralPriceJump.Reset()
	prices := &fakePrices{t: t, legs: map[string]legSums{"native|" + usdcClassic: {sums("0.24", "1000", "240"), sums("0.2", "100000", "20000")}}}
	d := New(fakeLending{cfgs: map[string]blend.ReserveConfig{canonical.XLMSacContractID: {CFactor: 9_000_000, Decimals: 7}}}, prices, Options{})
	d.EvaluateWindow(context.Background(), windowEnd)
	if v, ok := gauge(t, "native", RuleVWAP); !ok || v < 0.1999 || v > 0.2001 {
		t.Fatalf("native %s = %v (present=%v), want +0.20", RuleVWAP, v, ok)
	}
	if len(prices.calls) != 1 {
		t.Fatalf("XLM read %d pairs, want only XLM/USDC (no XLM-via-XLM route)", len(prices.calls))
	}
	base := prices.calls[0].base
	if !slices.Contains(base, "native") || !slices.Contains(base, canonical.XLMSacContractID) || slices.Contains(base, "crypto:XLM") {
		t.Fatalf("XLM base keys = %v, want native and its SAC, never the off-chain crypto:XLM ticker", base)
	}
}

// The detector's only seams are these reads: it cannot write trades, prices_1m, freezes, exclusions or webhooks through them.
func TestReaderSeamsAreReadOnly(t *testing.T) {
	want := map[string][]string{
		"LendingReader": {"BLNTReserveConfigMetadata", "BlendReserveConfigs", "ListProtocolContracts"},
		"PriceReader":   {"LatestOracleObservationSince", "PairWindowSums"},
	}
	for name, typ := range map[string]reflect.Type{
		"LendingReader": reflect.TypeFor[LendingReader](),
		"PriceReader":   reflect.TypeFor[PriceReader](),
	} {
		var got []string
		for i := range typ.NumMethod() {
			got = append(got, typ.Method(i).Name)
		}
		if strings.Join(got, ",") != strings.Join(want[name], ",") {
			t.Errorf("%s methods = %v, want exactly %v", name, got, want[name])
		}
	}
}

func TestWholeTokenPrice(t *testing.T) {
	if got := wholeTokenPrice(rat("2"), 7).RatString(); got != "2" {
		t.Errorf("7 decimals: %s, want 2", got)
	}
	// An 18-decimal token: 1 whole token = 10^18 raw; 2 USDC = 2e7 raw, so raw price 2e-11.
	if got := wholeTokenPrice(rat("2/100000000000"), 18).RatString(); got != "2" {
		t.Errorf("18 decimals: %s, want 2", got)
	}
	if got := wholeTokenPrice(rat("2000"), 4).RatString(); got != "2" {
		t.Errorf("4 decimals: %s, want 2", got)
	}
}

// A reserve's decimals scale our raw-unit baseline to whole tokens before Rule 2 compares a round: both reserves trade at 2 USDC
// per whole token and the round reads 2.4, so each is +20%; a missed or inverted scale is off by orders of magnitude.
func TestEvaluateWindow_OracleRoundScalesByReserveDecimals(t *testing.T) {
	cases := []struct {
		name, id      string
		decimals      uint32
		baseRaw, qRaw string // one whole-token baseline trade: base raw units, USDC raw units for 2 USDC
	}{
		{"18 decimals", "CAFJZQWSED6YAWZU3GWRTOCNPPCGBN32L7QV43XX5LZLFTK6JLN34DLN", 18, "1000000000000000000", "20000000"},
		{"4 decimals", "CD25MNVTZDL4Y3XBCPCJXGXATV5WUHHOWMYFF4YBEGU5FCPGMYTVG5JY", 4, "10000", "20000000"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			obs.LendingCollateralPriceJump.Reset()
			price := new(big.Rat).Quo(rat(c.qRaw), rat(c.baseRaw)).RatString()
			prices := &fakePrices{
				t:    t,
				legs: map[string]legSums{c.id + "|" + usdcClassic: {sums("", "", ""), sums(price, c.baseRaw, "2")}},
				oracle: &canonical.OracleUpdate{
					Asset: mustAsset(c.id), Quote: mustAsset(usdcSAC),
					Price: canonical.NewAmount(big.NewInt(240_000_000_000_000)), Decimals: 14, Timestamp: windowEnd.Add(-time.Minute),
				},
			}
			New(fakeLending{cfgs: map[string]blend.ReserveConfig{c.id: {CFactor: 9_000_000, Decimals: c.decimals}}}, prices, Options{}).
				EvaluateWindow(context.Background(), windowEnd)
			if v, ok := gauge(t, c.id, RuleOracle); !ok || v < 0.1999 || v > 0.2001 {
				t.Fatalf("%s = %v (present=%v), want +0.20", RuleOracle, v, ok)
			}
			if _, ok := gauge(t, c.id, RuleVWAP); ok {
				t.Fatal("an empty window produced a Rule 1 observation")
			}
		})
	}
}

// Only pools /v1/lending serves contribute, and the set is cut at MaxCollateralAssets in id order.
func TestCollateralReserves_TrackedPoolsAndCap(t *testing.T) {
	cfgs := map[string]blend.ReserveConfig{"CBORROWONLY": {CFactor: 0, Decimals: 7}}
	for i := range MaxCollateralAssets + 6 {
		cfgs[fmt.Sprintf("CRESERVE%03d", i)] = blend.ReserveConfig{CFactor: 9_000_000, Decimals: 7}
	}
	got, dropped, err := CollateralReserves(context.Background(), fakeLending{cfgs: cfgs})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != MaxCollateralAssets || dropped != 6 {
		t.Fatalf("got %d reserves, %d dropped; want %d and 6", len(got), dropped, MaxCollateralAssets)
	}
	if got[0].ID != "CRESERVE000" || got[len(got)-1].ID != fmt.Sprintf("CRESERVE%03d", MaxCollateralAssets-1) {
		t.Fatalf("kept %s..%s, want the first %d ids in order", got[0].ID, got[len(got)-1].ID, MaxCollateralAssets)
	}
	for _, r := range got {
		if r.ID == untrackedCollateral || r.ID == "CBORROWONLY" {
			t.Fatalf("observed %s: an unknown-factory pool's reserve or a c_factor-0 reserve", r.ID)
		}
	}
	if small, _, _ := CollateralReserves(context.Background(), fakeLending{cfgs: map[string]blend.ReserveConfig{}}); len(small) != 0 {
		t.Fatalf("an unknown-factory pool's collateral was read: %v", small)
	}
}
