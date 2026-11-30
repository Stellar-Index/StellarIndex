package v1_test

import (
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	v1 "github.com/Stellar-Index/StellarIndex/internal/api/v1"
	"github.com/Stellar-Index/StellarIndex/internal/canonical"
	"github.com/Stellar-Index/StellarIndex/internal/storage/timescale"
)

// fxFixtureClock pins the chart clock inside the 2024 fx fixtures' year, so a 1y window holds them.
func fxFixtureClock() time.Time { return time.Date(2024, 6, 1, 12, 0, 0, 0, time.UTC) }

// t0FixtureClock pins the chart clock one day after the shared t0 fixture, so a default 24h window opens at t0 and holds the
// points a window-ignoring stub returns, as the store would.
func t0FixtureClock() time.Time { return time.Unix(1_770_000_000, 0).UTC().Add(24 * time.Hour) }

// stubFXHistoryReader implements v1.FXHistoryReader for chart-fiat tests.
type stubFXHistoryReader struct {
	points []v1.FXQuotePoint
	err    error
}

func (s *stubFXHistoryReader) ListFXHistory(_ context.Context, _ string, _, _ time.Time) ([]v1.FXQuotePoint, error) {
	return s.points, s.err
}

// TestChart_Fiat_GranularitySnappedToDaily: fx_quotes holds one row per UTC day, so a fiat:fiat chart reports granularity=1d and
// must not raise truncated/discontinuous against a daily grid it was never measured on.
func TestChart_Fiat_GranularitySnappedToDaily(t *testing.T) {
	from := time.Now().UTC().Add(-24 * time.Hour)
	d1 := from.Add(2 * time.Hour) // 2h after `from`: > 15m grace, < 24h grace
	d2 := d1.Add(24 * time.Hour)  // contiguous daily bucket
	fx := &stubFXHistoryReader{points: []v1.FXQuotePoint{
		{Bucket: d1, RateUSDText: "1.08", InverseUSDText: "0.92592592592592592593"},
		{Bucket: d2, RateUSDText: "1.09", InverseUSDText: "0.91743119266055045872"},
	}}
	srv := v1.New(v1.Options{History: &stubHistoryReader{}, FXHistory: fx})
	ts := httpTestServer(t, srv)
	resp := mustGet(t, ts.URL+"/v1/chart?asset=fiat:EUR&quote=fiat:USD&timeframe=24h&granularity=15m")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status=%d want 200", resp.StatusCode)
	}
	var env struct {
		Data v1.ChartSeries `json:"data"`
	}
	mustDecode(t, resp, &env)

	if env.Data.Granularity != "1d" {
		t.Errorf("Granularity = %q, want %q (snapped to the grid fx_quotes actually serves)",
			env.Data.Granularity, "1d")
	}
	if env.Data.Truncated {
		t.Errorf("Truncated = true, want false: first bucket is 2h after `from`, well inside "+
			"a daily series' 24h grace (data_starts_at=%v)", env.Data.DataStartsAt)
	}
	if env.Data.Discontinuous {
		t.Errorf("Discontinuous = true, want false: the two points are one contiguous daily "+
			"bucket apart (gap %v -> %v)", env.Data.GapStartsAt, env.Data.GapEndsAt)
	}
}

// tickerFXHistoryReader serves a distinct daily series per ticker so
// cross-fiat tests can hand each USD leg its own rates.
type tickerFXHistoryReader struct {
	byTicker map[string][]v1.FXQuotePoint
}

func (s *tickerFXHistoryReader) ListFXHistory(_ context.Context, ticker string, _, _ time.Time) ([]v1.FXQuotePoint, error) {
	return s.byTicker[ticker], nil
}

func TestChart_Fiat_CrossPair_TriangulatesViaUSD(t *testing.T) {
	// EUR/JPY (neither side USD): price = rate_usd[JPY] / rate_usd[EUR]
	// per shared day; days missing either leg are skipped.
	d1 := time.Date(2024, 1, 2, 0, 0, 0, 0, time.UTC)
	d2 := time.Date(2024, 1, 3, 0, 0, 0, 0, time.UTC)
	d3 := time.Date(2024, 1, 4, 0, 0, 0, 0, time.UTC)
	fx := &tickerFXHistoryReader{byTicker: map[string][]v1.FXQuotePoint{
		"EUR": {
			{Bucket: d1, RateUSDText: "0.925", InverseUSDText: "1.08108108108108108108"},
			{Bucket: d2, RateUSDText: "0.930", InverseUSDText: "1.07526881720430107527"},
			{Bucket: d3, RateUSDText: "0.920", InverseUSDText: "1.08695652173913043478"}, // JPY leg absent — must be skipped
		},
		"JPY": {
			{Bucket: d1, RateUSDText: "155.00", InverseUSDText: "0.00645161290322580645"},
			{Bucket: d2, RateUSDText: "156.00", InverseUSDText: "0.00641025641025641026"},
		},
	}}
	srv := v1.New(v1.Options{History: &stubHistoryReader{}, FXHistory: fx, Clock: fxFixtureClock})
	ts := httpTestServer(t, srv)
	resp := mustGet(t, ts.URL+"/v1/chart?asset=fiat:EUR&quote=fiat:JPY&timeframe=1y&granularity=1d")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status=%d want 200", resp.StatusCode)
	}
	var env struct {
		Data  v1.ChartSeries `json:"data"`
		Flags struct {
			Triangulated bool `json:"triangulated"`
		} `json:"flags"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&env); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(env.Data.Points) != 2 {
		t.Fatalf("got %d points, want 2 (d3 has no JPY leg)", len(env.Data.Points))
	}
	// 155.00 / 0.925 = 167.567567… — assert the stable leading digits
	// (the 10th decimal wobbles with the float64 representation of
	// the 0.925 leg, which is inherent to the reader's float fields).
	if got := env.Data.Points[0].P; !strings.HasPrefix(got, "167.5675675") {
		t.Errorf("point[0].P = %q, want 167.5675675…", got)
	}
	if !env.Flags.Triangulated {
		t.Errorf("flags.triangulated = false, want true for a cross-fiat series")
	}
}

func TestChart_Fiat_CrossPair_NoSharedDays_EmptySeries(t *testing.T) {
	d1 := time.Date(2024, 1, 2, 0, 0, 0, 0, time.UTC)
	d2 := time.Date(2024, 1, 3, 0, 0, 0, 0, time.UTC)
	fx := &tickerFXHistoryReader{byTicker: map[string][]v1.FXQuotePoint{
		"EUR": {{Bucket: d1, RateUSDText: "0.925", InverseUSDText: "1.08108108108108108108"}},
		"JPY": {{Bucket: d2, RateUSDText: "155.00", InverseUSDText: "0.00645161290322580645"}},
	}}
	srv := v1.New(v1.Options{History: &stubHistoryReader{}, FXHistory: fx})
	ts := httpTestServer(t, srv)
	resp := mustGet(t, ts.URL+"/v1/chart?asset=fiat:EUR&quote=fiat:JPY&timeframe=1y&granularity=1d")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status=%d want 200", resp.StatusCode)
	}
	var env struct {
		Data v1.ChartSeries `json:"data"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&env)
	if len(env.Data.Points) != 0 {
		t.Errorf("no shared buckets should yield an empty series, got %d", len(env.Data.Points))
	}
}

// TestChart_TWAP_ServesTimeWeightedSeries: price_type=twap is served from the twap_1h / twap_1d CAGGs; the default 24h
// timeframe's 15m grain snaps onto the 1h CAGG and the response reports the grain served plus price_type=twap.
func TestChart_TWAP_ServesTimeWeightedSeries(t *testing.T) {
	t0 := time.Unix(1_770_000_000, 0).UTC().Truncate(time.Hour)
	v := "1234.5"
	reader := &stubHistoryReader{
		twapPoints: []v1.HistoryPoint{
			{Bucket: t0, VWAP: "0.4200", VolumeUSD: &v},
			{Bucket: t0.Add(time.Hour), VWAP: "0.4300"},
		},
	}
	srv := v1.New(v1.Options{History: reader, Clock: t0FixtureClock})
	ts := httpTestServer(t, srv)

	resp := mustGet(t, ts.URL+"/v1/chart?asset=native&quote=fiat:USD&price_type=twap")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status=%d want 200", resp.StatusCode)
	}
	var env struct {
		Data v1.ChartSeries `json:"data"`
	}
	mustDecode(t, resp, &env)

	if env.Data.PriceType != "twap" {
		t.Errorf("price_type = %q, want twap", env.Data.PriceType)
	}
	// 24h default → 15m default grain → snapped to the 1h TWAP CAGG.
	if env.Data.Granularity != "1h" {
		t.Errorf("granularity = %q, want 1h (snapped)", env.Data.Granularity)
	}
	if reader.lastCall.granularity != "1h" {
		t.Errorf("reader saw granularity=%q, want snapped 1h", reader.lastCall.granularity)
	}
	if len(env.Data.Points) != 2 {
		t.Fatalf("got %d points, want 2", len(env.Data.Points))
	}
	if env.Data.Points[0].P != "0.4200" {
		t.Errorf("point[0].p = %q, want 0.4200 (twap value pass-through)", env.Data.Points[0].P)
	}
}

// TestChart_TWAP_GranularitySnapping pins the sub-daily→1h / daily+→1d
// snap so the twap surface stays on its two CAGGs.
func TestChart_TWAP_GranularitySnapping(t *testing.T) {
	for _, tc := range []struct {
		reqGran  string
		wantGran string
	}{
		{"1m", "1h"},
		{"15m", "1h"},
		{"1h", "1h"},
		{"4h", "1h"},
		{"1d", "1d"},
		{"1w", "1d"},
		{"1mo", "1d"},
	} {
		reader := &stubHistoryReader{twapPoints: []v1.HistoryPoint{
			{Bucket: time.Unix(1_770_000_000, 0).UTC(), VWAP: "1.0"},
		}}
		srv := v1.New(v1.Options{History: reader})
		ts := httpTestServer(t, srv)
		resp := mustGet(t, ts.URL+"/v1/chart?asset=native&quote=fiat:USD&price_type=twap&granularity="+tc.reqGran)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("gran=%s status=%d want 200", tc.reqGran, resp.StatusCode)
		}
		var env struct {
			Data v1.ChartSeries `json:"data"`
		}
		mustDecode(t, resp, &env)
		if env.Data.Granularity != tc.wantGran {
			t.Errorf("gran=%s → served %q, want %q", tc.reqGran, env.Data.Granularity, tc.wantGran)
		}
		if reader.lastCall.granularity != tc.wantGran {
			t.Errorf("gran=%s → reader saw %q, want %q", tc.reqGran, reader.lastCall.granularity, tc.wantGran)
		}
	}
}

// TestChart_TWAP_StablecoinFallback: the twap path reuses the shared X/fiat:USD to X/<USD-pegged classic> fallback; an empty
// literal twap series for native/fiat:USD falls back to the proxied peg pair's buckets and flags triangulated.
func TestChart_TWAP_StablecoinFallback(t *testing.T) {
	usdc, err := canonical.NewClassicAsset(
		"USDC", "GA5ZSEJYB37JRC5AVCIA5MOP4RHTM335X2KGX3IHOJAPP5RE34K4KZVN")
	if err != nil {
		t.Fatalf("build USDC: %v", err)
	}
	native := canonical.NativeAsset()
	pegPair, err := canonical.NewPair(native, usdc)
	if err != nil {
		t.Fatalf("build native/USDC pair: %v", err)
	}
	reader := &pairKeyedHistoryReader{byPair: map[string][]v1.HistoryPoint{
		pegPair.Base.String() + "/" + pegPair.Quote.String(): {
			{Bucket: time.Unix(1_770_000_000, 0).UTC(), VWAP: "0.4100"},
		},
	}}
	srv := v1.New(v1.Options{
		History:           reader,
		USDPeggedClassics: []canonical.Asset{usdc},
	})
	ts := httpTestServer(t, srv)

	resp := mustGet(t, ts.URL+"/v1/chart?asset=native&quote=fiat:USD&price_type=twap")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status=%d want 200", resp.StatusCode)
	}
	var env struct {
		Data  v1.ChartSeries `json:"data"`
		Flags struct {
			Triangulated bool `json:"triangulated"`
		} `json:"flags"`
	}
	mustDecode(t, resp, &env)
	if len(env.Data.Points) != 1 {
		t.Fatalf("got %d points, want 1 (from proxied peg pair)", len(env.Data.Points))
	}
	if !env.Flags.Triangulated {
		t.Error("flags.triangulated = false, want true (stablecoin proxy fired)")
	}
}

// TestChart_DefaultsTimeframeAndGranularity covers two defaults at
// once: timeframe=24h and granularity=15m (per ADR-0020 table).
func TestChart_DefaultsTimeframeAndGranularity(t *testing.T) {
	t0 := time.Unix(1_770_000_000, 0).UTC()
	v := "100"
	reader := &stubHistoryReader{
		points: []v1.HistoryPoint{
			{Bucket: t0, VWAP: "0.50", VolumeUSD: &v},
			{Bucket: t0.Add(15 * time.Minute), VWAP: "0.51"},
		},
	}
	srv := v1.New(v1.Options{History: reader, Clock: t0FixtureClock})
	ts := httpTestServer(t, srv)

	resp := mustGet(t, ts.URL+"/v1/chart?asset=native&quote=fiat:USD")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status=%d", resp.StatusCode)
	}
	var env struct {
		Data v1.ChartSeries `json:"data"`
	}
	mustDecode(t, resp, &env)

	if env.Data.Timeframe != "24h" {
		t.Errorf("timeframe default = %q, want 24h", env.Data.Timeframe)
	}
	if env.Data.Granularity != "15m" {
		t.Errorf("granularity default = %q, want 15m (per ADR-0020 table)", env.Data.Granularity)
	}
	if env.Data.PriceType != "vwap" {
		t.Errorf("price_type = %q, want vwap", env.Data.PriceType)
	}
	if len(env.Data.Points) != 2 {
		t.Fatalf("got %d points, want 2", len(env.Data.Points))
	}
	if reader.lastCall.granularity != "15m" {
		t.Errorf("reader saw granularity=%q, want default-resolved 15m", reader.lastCall.granularity)
	}
	// 24h timeframe → from must be ~24h before now (zero would
	// indicate the timeframe→window mapping wasn't applied).
	if reader.lastCall.from.IsZero() {
		t.Error("reader saw zero from — timeframe window not applied")
	}
	if got := t0FixtureClock().Sub(reader.firstPointsFrom); got != 24*time.Hour {
		t.Errorf("from window = %v from now, want 24h", got)
	}
}

// pairKeyedHistoryReader returns different points per pair. Used
// by the stablecoin-fallback test below where the literal pair has
// no data and the proxy retry against X/USDC must succeed.
type pairKeyedHistoryReader struct {
	byPair map[string][]v1.HistoryPoint
	calls  []string // ordered list of pair keys queried
}

func (r *pairKeyedHistoryReader) HistoryPointsInRange(_ context.Context, p canonical.Pair, _ string, _, _ time.Time, _ int) ([]v1.HistoryPoint, error) {
	key := p.Base.String() + "/" + p.Quote.String()
	r.calls = append(r.calls, key)
	return r.byPair[key], nil
}

// TWAPPointsInRange mirrors HistoryPointsInRange against the same
// per-pair fixture, so the twap chart path (and its stablecoin
// fallback) can be exercised through this reader too.
func (r *pairKeyedHistoryReader) TWAPPointsInRange(_ context.Context, p canonical.Pair, _ string, _, _ time.Time, _ int) ([]v1.HistoryPoint, error) {
	key := p.Base.String() + "/" + p.Quote.String()
	r.calls = append(r.calls, key)
	return r.byPair[key], nil
}

// Other HistoryReader methods are unused by the chart handler but
// must exist for interface satisfaction.
func (r *pairKeyedHistoryReader) HistoryPoints(_ context.Context, _ canonical.Pair, _ string, _ int) ([]v1.HistoryPoint, error) {
	return nil, nil
}

func (r *pairKeyedHistoryReader) TradesInRange(_ context.Context, _ canonical.Pair, _, _ time.Time, _ int) ([]canonical.Trade, error) {
	return nil, nil
}

func (r *pairKeyedHistoryReader) TradesInRangeAfter(_ context.Context, _ canonical.Pair, _, _, _ time.Time, _ uint32, _, _ string, _ uint32, _ int) ([]canonical.Trade, error) {
	return nil, nil
}

func (r *pairKeyedHistoryReader) LatestTradePerSource(_ context.Context, _ canonical.Pair, _ string) ([]canonical.Trade, error) {
	return nil, nil
}

func (r *pairKeyedHistoryReader) OHLCSeries(_ context.Context, _ canonical.Pair, _ string, _, _ time.Time, _ int) ([]v1.OHLCSeriesBar, error) {
	return nil, nil
}

// TestChart_StablecoinFallback: /v1/chart for native/fiat:USD with no literal points but USDC trades returns the USDC points and
// sets flags.triangulated=true.
func TestChart_StablecoinFallback(t *testing.T) {
	usdc, err := canonical.NewClassicAsset(
		"USDC",
		"GA5ZSEJYB37JRC5AVCIA5MOP4RHTM335X2KGX3IHOJAPP5RE34K4KZVN",
	)
	if err != nil {
		t.Fatal(err)
	}
	t0 := time.Unix(1_770_000_000, 0).UTC()
	reader := &pairKeyedHistoryReader{
		byPair: map[string][]v1.HistoryPoint{
			"native/USDC-GA5ZSEJYB37JRC5AVCIA5MOP4RHTM335X2KGX3IHOJAPP5RE34K4KZVN": {
				{Bucket: t0, VWAP: "0.16"},
				{Bucket: t0.Add(time.Hour), VWAP: "0.161"},
			},
		},
	}
	srv := v1.New(v1.Options{
		History:           reader,
		USDPeggedClassics: []canonical.Asset{usdc},
		Clock:             t0FixtureClock,
	})
	ts := httpTestServer(t, srv)

	resp := mustGet(t, ts.URL+"/v1/chart?asset=native&quote=fiat:USD&timeframe=24h&granularity=1h")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status=%d", resp.StatusCode)
	}
	var env struct {
		Data  v1.ChartSeries `json:"data"`
		Flags v1.Flags       `json:"flags"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&env); err != nil {
		t.Fatal(err)
	}

	if len(env.Data.Points) != 2 {
		t.Fatalf("got %d points, want 2 (from USDC fallback)", len(env.Data.Points))
	}
	if !env.Flags.Triangulated {
		t.Error("flags.triangulated = false, want true on stablecoin-proxy fallback")
	}
	// Read order: the literal pair, then XLM's other canonical spellings
	// against the SAME quote (an alias form is the same asset, not a
	// proxy), and only once those come back empty the USDC proxy.
	if len(reader.calls) < 2 {
		t.Fatalf("reader saw %d calls, want at least 2 (literal + fallback)", len(reader.calls))
	}
	if reader.calls[0] != "native/fiat:USD" {
		t.Errorf("first call = %q, want native/fiat:USD", reader.calls[0])
	}
	const proxyPair = "native/USDC-GA5ZSEJYB37JRC5AVCIA5MOP4RHTM335X2KGX3IHOJAPP5RE34K4KZVN"
	aliasAt, proxyAt := -1, -1
	for i, c := range reader.calls {
		switch c {
		case "crypto:XLM/fiat:USD":
			aliasAt = i
		case proxyPair:
			proxyAt = i
		}
	}
	if aliasAt < 0 {
		t.Errorf("crypto:XLM/fiat:USD never read; calls=%v", reader.calls)
	}
	if proxyAt < 0 {
		t.Fatalf("proxy pair native/USDC-… never read; calls=%v", reader.calls)
	}
	if aliasAt > proxyAt {
		t.Errorf("proxied the quote before trying the crypto:XLM spelling; calls=%v", reader.calls)
	}
}

// TestChart_NativeReadsCryptoXLMAlias: `?asset=native` must see the series stored under `crypto:XLM`; the fallback crosses base
// aliases with proxy quotes only, so crypto:XLM/fiat:USD was never read. An alias is not triangulation: no triangulated flag,
// and the response echoes the id the client asked for.
func TestChart_NativeReadsCryptoXLMAlias(t *testing.T) {
	t0 := time.Unix(1_770_000_000, 0).UTC()
	reader := &pairKeyedHistoryReader{
		byPair: map[string][]v1.HistoryPoint{
			"crypto:XLM/fiat:USD": {
				{Bucket: t0, VWAP: "0.16"},
				{Bucket: t0.Add(time.Hour), VWAP: "0.161"},
			},
		},
	}
	srv := v1.New(v1.Options{History: reader, Clock: t0FixtureClock})
	ts := httpTestServer(t, srv)

	resp := mustGet(t, ts.URL+"/v1/chart?asset=native&quote=fiat:USD&timeframe=24h&granularity=1h")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status=%d", resp.StatusCode)
	}
	var env struct {
		Data  v1.ChartSeries `json:"data"`
		Flags v1.Flags       `json:"flags"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&env); err != nil {
		t.Fatal(err)
	}
	if len(env.Data.Points) != 2 {
		t.Fatalf("got %d points, want 2 — ?asset=native must reach the crypto:XLM series", len(env.Data.Points))
	}
	if env.Flags.Triangulated {
		t.Error("flags.triangulated = true; an alias spelling is the same asset, not a proxy")
	}
	if env.Data.AssetID != "native" {
		t.Errorf("asset_id = %q, want native (echo the requested form)", env.Data.AssetID)
	}
	if reader.calls[0] != "native/fiat:USD" {
		t.Errorf("first call = %q, want native/fiat:USD (the literal form leads)", reader.calls[0])
	}
}

// TestChart_StablecoinFallback_CryptoBacker: the fiat-proxy fallback also reaches abstract stablecoin backers (crypto:USDT/USDC)
// crossed with XLM base aliases, so native/fiat:USD finds CEX-sourced crypto:XLM/crypto:USDT depth with no classic pegs
// configured.
func TestChart_StablecoinFallback_CryptoBacker(t *testing.T) {
	t0 := time.Unix(1_770_000_000, 0).UTC()
	reader := &pairKeyedHistoryReader{
		byPair: map[string][]v1.HistoryPoint{
			// Binance stamps XLMUSDT as crypto:XLM/crypto:USDT.
			"crypto:XLM/crypto:USDT": {
				{Bucket: t0, VWAP: "0.1650"},
				{Bucket: t0.Add(time.Hour), VWAP: "0.1655"},
			},
		},
	}
	// No USDPeggedClassics — the crypto-backer path must carry it alone.
	srv := v1.New(v1.Options{History: reader, Clock: t0FixtureClock})
	ts := httpTestServer(t, srv)

	resp := mustGet(t, ts.URL+"/v1/chart?asset=native&quote=fiat:USD&timeframe=24h&granularity=1h")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status=%d", resp.StatusCode)
	}
	var env struct {
		Data  v1.ChartSeries `json:"data"`
		Flags v1.Flags       `json:"flags"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&env); err != nil {
		t.Fatal(err)
	}
	if len(env.Data.Points) != 2 {
		t.Fatalf("got %d points, want 2 (from crypto:XLM/crypto:USDT backer)", len(env.Data.Points))
	}
	if !env.Flags.Triangulated {
		t.Error("flags.triangulated = false, want true on stablecoin-backer fallback")
	}
	// The literal pair is tried first, and the backer that carries the
	// answer is the crypto:USDT quote under the crypto:XLM base alias.
	if reader.calls[0] != "native/fiat:USD" {
		t.Errorf("first call = %q, want native/fiat:USD (literal)", reader.calls[0])
	}
	// This does not assert the backer was the LAST call: the walk reads every source pair so a
	// later one can fill a bucket an earlier one left empty (see [Server.chartBucketMerge]), so the
	// last call is just the last enumerated pair. What the test pins is that the backer is READ and
	// that the served values are ITS values, both asserted directly.
	read := false
	for _, c := range reader.calls {
		if c == "crypto:XLM/crypto:USDT" {
			read = true
		}
	}
	if !read {
		t.Errorf("crypto:XLM/crypto:USDT never read; calls=%v", reader.calls)
	}
	if got := []string{env.Data.Points[0].P, env.Data.Points[1].P}; got[0] != "0.1650" || got[1] != "0.1655" {
		t.Errorf("points = %v, want the backer's own values [0.1650 0.1655]", got)
	}
}

// TestChart_TruncatedFlagOnRetentionShortfall: when the timeframe starts before the earliest data, the envelope sets
// Truncated=true with DataStartsAt and RequestedFrom, so consumers can show "history begins ..." instead of guessing.
func TestChart_TruncatedFlagOnRetentionShortfall(t *testing.T) {
	// 7 days of 1d points, but request `timeframe=1y` (=365d window).
	now := time.Now().UTC().Truncate(24 * time.Hour)
	pts := make([]v1.HistoryPoint, 0, 7)
	for i := 6; i >= 0; i-- {
		pts = append(pts, v1.HistoryPoint{Bucket: now.Add(-time.Duration(i) * 24 * time.Hour), VWAP: "0.16"})
	}
	reader := &stubHistoryReader{points: pts}
	srv := v1.New(v1.Options{History: reader})
	ts := httpTestServer(t, srv)

	resp := mustGet(t, ts.URL+"/v1/chart?asset=native&quote=fiat:USD&timeframe=1y")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status=%d", resp.StatusCode)
	}
	var env struct {
		Data v1.ChartSeries `json:"data"`
	}
	mustDecode(t, resp, &env)

	if !env.Data.Truncated {
		t.Error("Truncated = false, want true (1y asked, only 7 days returned)")
	}
	if env.Data.DataStartsAt == nil {
		t.Fatal("DataStartsAt = nil on truncated response")
	}
	if env.Data.RequestedFrom == nil {
		t.Fatal("RequestedFrom = nil on truncated response")
	}
	if !env.Data.DataStartsAt.Time().Equal(pts[0].Bucket) {
		t.Errorf("DataStartsAt = %v, want %v", env.Data.DataStartsAt, pts[0].Bucket)
	}
	// RequestedFrom should be ~365d before now.
	delta := time.Since(env.Data.RequestedFrom.Time()) - 365*24*time.Hour
	if delta < -10*time.Second || delta > 10*time.Second {
		t.Errorf("RequestedFrom = %v ago, want ~365d", time.Since(env.Data.RequestedFrom.Time()))
	}
}

// A timeframe=all read that fills the 50k row cap holds the OLDEST slice;
// the response must say so, and a bounded or under-cap read must not.
func TestChart_TimeframeAllRowCapTruncated(t *testing.T) {
	const historyMaxPoints = 50_000 // internal/api/v1/history.go
	t0 := time.Now().UTC().Add(-historyMaxPoints * time.Minute).Truncate(time.Minute)
	full := make([]v1.HistoryPoint, historyMaxPoints+1)
	for i := range full {
		full[i] = v1.HistoryPoint{Bucket: t0.Add(time.Duration(i) * time.Minute), VWAP: "1.0"}
	}
	cases := []struct {
		name   string
		query  string
		points []v1.HistoryPoint
		want   bool
	}{
		{"all over cap", "timeframe=all&granularity=1m", full, true},
		{"all exactly at cap is complete", "timeframe=all&granularity=1m", full[:historyMaxPoints], false},
		{"all under cap", "timeframe=all&granularity=1m", full[:10], false},
		{"bounded at cap", "timeframe=24h&granularity=1m", full[:historyMaxPoints], false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := v1.New(v1.Options{History: &stubHistoryReader{points: tc.points}})
			ts := httpTestServer(t, srv)
			resp := mustGet(t, ts.URL+"/v1/chart?asset=native&quote=fiat:USD&"+tc.query)
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status=%d", resp.StatusCode)
			}
			var env struct {
				Data v1.ChartSeries `json:"data"`
			}
			mustDecode(t, resp, &env)
			if env.Data.RowCapTruncated != tc.want {
				t.Fatalf("row_cap_truncated = %v, want %v", env.Data.RowCapTruncated, tc.want)
			}
			if tc.want {
				if env.Data.DataEndsAt == nil || !time.Time(*env.Data.DataEndsAt).Equal(full[historyMaxPoints-1].Bucket) {
					t.Errorf("data_ends_at = %v, want %v", env.Data.DataEndsAt, full[historyMaxPoints-1].Bucket)
				}
			} else if env.Data.DataEndsAt != nil {
				t.Errorf("data_ends_at = %v, want nil", env.Data.DataEndsAt)
			}
		})
	}
}

func chartRowCapSeries(start time.Time, n int, step time.Duration) []v1.HistoryPoint {
	out := make([]v1.HistoryPoint, n)
	for i := range out {
		out[i] = v1.HistoryPoint{Bucket: start.Add(time.Duration(i) * step), VWAP: "1.0"}
	}
	return out
}

func getChartSeries(t *testing.T, reader v1.HistoryReader, query string) v1.ChartSeries {
	t.Helper()
	ts := httpTestServer(t, v1.New(v1.Options{History: reader}))
	resp := mustGet(t, ts.URL+"/v1/chart?asset=native&quote=fiat:USD&"+query)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status=%d", resp.StatusCode)
	}
	var body struct {
		Data v1.ChartSeries `json:"data"`
	}
	mustDecode(t, resp, &body)
	return body.Data
}

// The cap is judged per source read, not on the merged output: a capped
// source flags the series even when an uncapped one extends it, and a
// union that merely totals 50k does not.
func TestChart_RowCapTruncated_PerSourceRead(t *testing.T) {
	const capN = 50_000 // historyMaxPoints
	t0 := time.Now().UTC().Add(-2 * capN * time.Minute).Truncate(time.Minute)
	capped := chartRowCapSeries(t0, capN+1, time.Minute)
	later := chartRowCapSeries(t0.Add((capN+1)*time.Minute), 1000, time.Minute)

	s := getChartSeries(t, &pairKeyedHistoryReader{byPair: map[string][]v1.HistoryPoint{
		"native/fiat:USD":     capped,
		"crypto:XLM/fiat:USD": later,
	}}, "timeframe=all&granularity=1m")
	if !s.RowCapTruncated {
		t.Fatal("row_cap_truncated = false; one source read hit the cap")
	}
	if s.DataEndsAt == nil || !time.Time(*s.DataEndsAt).Equal(capped[capN-1].Bucket) {
		t.Errorf("data_ends_at = %v, want the capped source's end %v", s.DataEndsAt, capped[capN-1].Bucket)
	}
	if last := time.Time(s.Points[len(s.Points)-1].T); len(s.Points) != capN || !last.Equal(capped[capN-1].Bucket) {
		t.Errorf("served %d points ending %v; the later source must not extend past data_ends_at", len(s.Points), last)
	}

	half := chartRowCapSeries(t0, capN/2, time.Minute)
	rest := chartRowCapSeries(t0.Add(capN/2*time.Minute), capN/2, time.Minute)
	s = getChartSeries(t, &pairKeyedHistoryReader{byPair: map[string][]v1.HistoryPoint{
		"native/fiat:USD":     half,
		"crypto:XLM/fiat:USD": rest,
	}}, "timeframe=all&granularity=1m")
	if len(s.Points) != capN {
		t.Fatalf("union has %d points, want %d", len(s.Points), capN)
	}
	if s.RowCapTruncated || s.DataEndsAt != nil {
		t.Errorf("uncapped sources whose union is %d flagged: %v %v", capN, s.RowCapTruncated, s.DataEndsAt)
	}
}

// rangeHonouringHistoryReader applies from/to/limit the way the store does, so a capped read returns the oldest slice.
type rangeHonouringHistoryReader struct{ *pairKeyedHistoryReader }

func (r rangeHonouringHistoryReader) HistoryPointsInRange(ctx context.Context, p canonical.Pair, g string, from, to time.Time, limit int) ([]v1.HistoryPoint, error) {
	all, _ := r.pairKeyedHistoryReader.HistoryPointsInRange(ctx, p, g, from, to, limit)
	var out []v1.HistoryPoint
	for _, pt := range all {
		if pt.Bucket.Before(from) || (!to.IsZero() && !pt.Bucket.Before(to)) {
			continue
		}
		if limit > 0 && len(out) == limit {
			break
		}
		out = append(out, pt)
	}
	return out, nil
}

// On timeframe=all no lower-ranked source may own a bucket after the earliest capped read, and the series never exceeds the cap.
func TestChart_RowCapTruncated_LaterSourcesStopAtTheCap(t *testing.T) {
	const capN = 50_000 // historyMaxPoints
	t0 := time.Now().UTC().Add(-4 * capN * time.Minute).Truncate(time.Minute)
	mark := func(pts []v1.HistoryPoint, vwap string) []v1.HistoryPoint {
		for i := range pts {
			pts[i].VWAP = vwap
		}
		return pts
	}
	direct := mark(chartRowCapSeries(t0, 2*capN, time.Minute), "1.0")
	cases := map[string]struct {
		alias   []v1.HistoryPoint
		wantEnd time.Time
	}{
		"later alias overlapping and past the cap": {
			alias:   mark(chartRowCapSeries(t0.Add(capN/2*time.Minute), 2*capN, time.Minute), "2.0"),
			wantEnd: direct[capN-1].Bucket,
		},
		"older alias pushes the union over the cap": {
			alias:   mark(chartRowCapSeries(t0.Add(-1000*time.Minute), 1000, time.Minute), "2.0"),
			wantEnd: direct[capN-1-1000].Bucket,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			s := getChartSeries(t, rangeHonouringHistoryReader{&pairKeyedHistoryReader{byPair: map[string][]v1.HistoryPoint{
				"native/fiat:USD":     direct,
				"crypto:XLM/fiat:USD": tc.alias,
			}}}, "timeframe=all&granularity=1m")
			if len(s.Points) > capN {
				t.Fatalf("served %d points, over the %d cap", len(s.Points), capN)
			}
			if !s.RowCapTruncated || s.DataEndsAt == nil || !time.Time(*s.DataEndsAt).Equal(tc.wantEnd) {
				t.Fatalf("truncated=%v data_ends_at=%v, want true %v", s.RowCapTruncated, s.DataEndsAt, tc.wantEnd)
			}
			if last := time.Time(s.Points[len(s.Points)-1].T); !last.Equal(tc.wantEnd) {
				t.Errorf("last point %v, want data_ends_at %v", last, tc.wantEnd)
			}
			for _, p := range s.Points {
				if b := time.Time(p.T); !b.Before(t0) && !strings.HasPrefix(p.P, "1") {
					t.Fatalf("bucket %v served from the lower-ranked source (p %s) though the direct market holds it", b, p.P)
				}
			}
		})
	}
}

func TestChart_TWAP_RowCapTruncated(t *testing.T) {
	const capN = 50_000 // historyMaxPoints
	t0 := time.Now().UTC().Add(-capN * time.Hour).Truncate(time.Hour)
	full := chartRowCapSeries(t0, capN+1, time.Hour)
	s := getChartSeries(t, &stubHistoryReader{twapPoints: full}, "price_type=twap&timeframe=all&granularity=1h")
	if !s.RowCapTruncated || s.DataEndsAt == nil || !time.Time(*s.DataEndsAt).Equal(full[capN-1].Bucket) {
		t.Fatalf("twap over cap: truncated=%v ends=%v", s.RowCapTruncated, s.DataEndsAt)
	}
	s = getChartSeries(t, &stubHistoryReader{twapPoints: full[:capN]}, "price_type=twap&timeframe=all&granularity=1h")
	if s.RowCapTruncated || s.DataEndsAt != nil || len(s.Points) != capN {
		t.Fatalf("twap exactly at cap is complete: truncated=%v ends=%v points=%d", s.RowCapTruncated, s.DataEndsAt, len(s.Points))
	}
	s = getChartSeries(t, &stubHistoryReader{twapPoints: full[:10]}, "price_type=twap&timeframe=all&granularity=1h")
	if s.RowCapTruncated {
		t.Error("twap under cap flagged")
	}
}

func TestChart_MarketCap_FiatCNY_ComputesFromM2(t *testing.T) {
	d1 := time.Date(2025, 1, 2, 0, 0, 0, 0, time.UTC)
	d2 := time.Date(2025, 1, 3, 0, 0, 0, 0, time.UTC)
	fx := &stubFXHistoryReader{points: []v1.FXQuotePoint{
		{Bucket: d1, RateUSDText: "7.18", InverseUSDText: "0.13927576601671309192"},
		{Bucket: d2, RateUSDText: "7.20", InverseUSDText: "0.13888888888888888889"},
	}}
	srv := v1.New(v1.Options{
		History:            &stubHistoryReader{},
		FXHistory:          fx,
		VerifiedCurrencies: newTestCatalogue(t),
		Clock:              func() time.Time { return time.Date(2025, 6, 1, 12, 0, 0, 0, time.UTC) },
	})
	ts := httpTestServer(t, srv)
	resp := mustGet(t, ts.URL+"/v1/chart?asset=fiat:CNY&quote=fiat:USD&price_type=market_cap&timeframe=1y&granularity=1d")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status=%d", resp.StatusCode)
	}
	var env struct {
		Data v1.ChartSeries `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&env); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if env.Data.PriceType != "market_cap" {
		t.Errorf("price_type: got %q want market_cap", env.Data.PriceType)
	}
	if got := len(env.Data.Points); got != 2 {
		t.Fatalf("got %d points, want 2", got)
	}
	// First point: M2 (CNY 302T per seed) × 1/7.18 ≈ 42.06T USD. Just
	// verify the result is in the expected magnitude — exact figure
	// depends on the catalogue value.
	first := env.Data.Points[0].P
	if len(first) < 3 || first == "0.00" {
		t.Errorf("first market_cap point looks empty: %q", first)
	}
}

func TestChart_MarketCap_Crypto_Computed(t *testing.T) {
	// On-chain base: market_cap = daily USD price × daily circulating
	// supply (supply_1d CAGG). 10^10 stroops /1e7 = 1000 XLM.
	d := func(day int) time.Time { return time.Date(2026, 6, day, 0, 0, 0, 0, time.UTC) }
	hist := &stubHistoryReader{points: []v1.HistoryPoint{
		{Bucket: d(1), VWAP: "0.10"},
		{Bucket: d(2), VWAP: "0.20"},
	}}
	sup := &stubSupplyLooker{daily: []timescale.SupplyDayPoint{
		{Bucket: d(1), Circulating: big.NewInt(1_000_0000000)}, // 1000 XLM
	}}
	srv := v1.New(v1.Options{History: hist, Supply: sup, VerifiedCurrencies: newTestCatalogue(t)})
	ts := httpTestServer(t, srv)
	resp := mustGet(t, ts.URL+"/v1/chart?asset=native&quote=fiat:USD&price_type=market_cap&timeframe=1y&granularity=1d")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status=%d want 200", resp.StatusCode)
	}
	var env struct {
		Data v1.ChartSeries `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&env); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if env.Data.PriceType != "market_cap" {
		t.Errorf("price_type: got %q want market_cap", env.Data.PriceType)
	}
	if got := len(env.Data.Points); got != 2 {
		t.Fatalf("got %d points, want 2: %+v", got, env.Data.Points)
	}
	if env.Data.Points[0].P != "100.00" || env.Data.Points[1].P != "200.00" {
		t.Errorf("market_cap points = %q, %q; want 100.00, 200.00 (0.10×1000, 0.20×1000 forward-filled)",
			env.Data.Points[0].P, env.Data.Points[1].P)
	}
}

// /v1/chart accepts `base=` as alias
// for `asset=` so URLs from /v1/twap don't 400 on first try.
func TestChart_BaseParamAcceptedAsAssetAlias(t *testing.T) {
	srv := v1.New(v1.Options{History: &stubHistoryReader{}})
	ts := httpTestServer(t, srv)
	resp := mustGet(t, ts.URL+"/v1/chart?base=native&timeframe=24h")
	if resp.StatusCode == http.StatusBadRequest {
		t.Errorf("base= alias rejected (400); want it accepted as asset= alias")
	}
}

func getChartOpts(t *testing.T, opts v1.Options, query string) v1.ChartSeries {
	t.Helper()
	resp := mustGet(t, httpTestServer(t, v1.New(opts)).URL+"/v1/chart?"+query)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status=%d want 200", resp.StatusCode)
	}
	var body struct {
		Data v1.ChartSeries `json:"data"`
	}
	mustDecode(t, resp, &body)
	return body.Data
}

func TestChart_Fiat_RateDirection(t *testing.T) {
	d1 := time.Date(2024, 1, 2, 0, 0, 0, 0, time.UTC)
	d2 := time.Date(2024, 1, 3, 0, 0, 0, 0, time.UTC)
	fx := &stubFXHistoryReader{points: []v1.FXQuotePoint{
		{Bucket: d1, RateUSDText: "7.18", InverseUSDText: "0.13927576601671309192"},
		{Bucket: d2, RateUSDText: "7.20", InverseUSDText: "0.13888888888888888889"},
	}}
	for _, tc := range []struct {
		name, query string
		want        []string
	}{
		{"USD to CNY serves the rate", "asset=fiat:USD&quote=fiat:CNY", []string{"7.1800000000", "7.2000000000"}},
		{"CNY to USD serves the inverse", "asset=fiat:CNY&quote=fiat:USD", []string{"0.1392757660", "0.1388888888"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := getChartOpts(t, v1.Options{History: &stubHistoryReader{}, FXHistory: fx, Clock: fxFixtureClock}, tc.query+"&timeframe=1y&granularity=1d")
			if len(s.Points) != len(tc.want) {
				t.Fatalf("got %d points, want %d", len(s.Points), len(tc.want))
			}
			for i, w := range tc.want {
				if s.Points[i].P != w {
					t.Errorf("point[%d].P = %q, want %q", i, s.Points[i].P, w)
				}
			}
		})
	}
}

func TestChart_Status(t *testing.T) {
	hist := func(*testing.T) v1.Options { return v1.Options{History: &stubHistoryReader{}} }
	withCatalogue := func(t *testing.T) v1.Options {
		return v1.Options{History: &stubHistoryReader{}, VerifiedCurrencies: newTestCatalogue(t)}
	}
	for _, tc := range []struct {
		name, query string
		opts        func(*testing.T) v1.Options
		want        int
	}{
		{"reader nil", "asset=native", func(*testing.T) v1.Options { return v1.Options{} }, http.StatusServiceUnavailable},
		{"fiat without FX reader serves empty", "asset=fiat:CNY&quote=fiat:USD&timeframe=1y&granularity=1d", hist, http.StatusOK},
		{"missing asset", "", hist, http.StatusBadRequest},
		{"unknown timeframe", "asset=native&timeframe=2y", hist, http.StatusBadRequest},
		{"unknown price_type", "asset=native&price_type=mean", hist, http.StatusBadRequest},
		{
			"unknown granularity", "asset=native&granularity=2h",
			func(*testing.T) v1.Options {
				return v1.Options{History: &stubHistoryReader{pointsErr: v1.ErrUnknownGranularity}}
			}, http.StatusBadRequest,
		},
		{"asset equals quote", "asset=native&quote=native", hist, http.StatusBadRequest},
		{"both asset and base", "asset=native&base=native", hist, http.StatusBadRequest},
		{
			"market_cap needs supply reader", "asset=native&quote=fiat:USD&price_type=market_cap&timeframe=1y&granularity=1d",
			withCatalogue, http.StatusServiceUnavailable,
		},
		{"market_cap quote must be USD", "asset=fiat:CNY&quote=fiat:EUR&price_type=market_cap", withCatalogue, http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := mustGet(t, httpTestServer(t, v1.New(tc.opts(t))).URL+"/v1/chart?"+tc.query)
			if resp.StatusCode != tc.want {
				t.Errorf("status=%d want %d", resp.StatusCode, tc.want)
			}
		})
	}
}

func TestChart_TimeframeGranularityWindow(t *testing.T) {
	for _, tc := range []struct {
		query, wantGran string
		wantZeroFrom    bool
	}{
		{"timeframe=1h", "1m", false},
		{"timeframe=24h", "15m", false},
		{"timeframe=1w", "1h", false},
		{"timeframe=1mo", "4h", false},
		{"timeframe=1y", "1d", false},
		{"timeframe=all", "1d", true},
		{"timeframe=1h&granularity=15m", "15m", false},
	} {
		t.Run(tc.query, func(t *testing.T) {
			reader := &stubHistoryReader{points: []v1.HistoryPoint{}}
			getChartOpts(t, v1.Options{History: reader}, "asset=native&"+tc.query)
			if reader.lastCall.granularity != tc.wantGran {
				t.Errorf("granularity=%q want %q", reader.lastCall.granularity, tc.wantGran)
			}
			if reader.lastCall.from.IsZero() != tc.wantZeroFrom {
				t.Errorf("from=%v, zero want %v", reader.lastCall.from, tc.wantZeroFrom)
			}
		})
	}
}

// A window with data reaching its start is not truncated, and timeframe=all
// is never truncated by definition.
func TestChart_NotTruncated(t *testing.T) {
	now := time.Now().UTC()
	for _, tc := range []struct {
		name, timeframe string
		points          []v1.HistoryPoint
	}{
		{"data reaches window start", "24h", []v1.HistoryPoint{
			{Bucket: now.Add(-25 * time.Hour), VWAP: "0.16"},
			{Bucket: now.Add(-1 * time.Hour), VWAP: "0.17"},
		}},
		{"timeframe all", "all", []v1.HistoryPoint{{Bucket: now.Add(-1 * time.Hour), VWAP: "0.16"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := getChartSeries(t, &stubHistoryReader{points: tc.points}, "timeframe="+tc.timeframe)
			if s.Truncated {
				t.Error("Truncated = true, want false")
			}
			if s.DataStartsAt != nil {
				t.Errorf("DataStartsAt = %v, want nil when not truncated", s.DataStartsAt)
			}
		})
	}
}

// The direct fiat chart leg renders through the same magnitude-relative decimal renderer as every other price surface: a rate
// below 1e-10 USD must not collapse to "0.0000000000", and a normal rate keeps its ten places.
func TestChart_Fiat_DirectLeg_TinyRateSurvives(t *testing.T) {
	d1 := time.Date(2024, 1, 2, 0, 0, 0, 0, time.UTC)
	d2 := time.Date(2024, 1, 3, 0, 0, 0, 0, time.UTC)
	fx := &stubFXHistoryReader{points: []v1.FXQuotePoint{
		{Bucket: d1, RateUSDText: "2500000000000", InverseUSDText: "0.0000000000004"},
		{Bucket: d2, RateUSDText: "7.18", InverseUSDText: "0.13927576601671309192"},
	}}
	srv := v1.New(v1.Options{History: &stubHistoryReader{}, FXHistory: fx, Clock: fxFixtureClock})
	ts := httpTestServer(t, srv)
	resp := mustGet(t, ts.URL+"/v1/chart?asset=fiat:CNY&quote=fiat:USD&timeframe=1y&granularity=1d")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status=%d want 200", resp.StatusCode)
	}
	var env struct {
		Data v1.ChartSeries `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&env); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got := len(env.Data.Points); got != 2 {
		t.Fatalf("got %d points, want 2", got)
	}
	if got, want := env.Data.Points[0].P, "0.0000000000004"; got != want {
		t.Errorf("tiny inverse rate P = %q, want %q", got, want)
	}
	if back, ok := new(big.Rat).SetString(env.Data.Points[0].P); !ok || back.Sign() <= 0 {
		t.Errorf("tiny inverse rate %q reparses non-positive", env.Data.Points[0].P)
	}
	if got, want := env.Data.Points[1].P, "0.1392757660"; got != want {
		t.Errorf("normal inverse rate P = %q, want %q", got, want)
	}
}

// Every fiat chart leg serves the fx_quotes NUMERIC text exactly. A rate
// of 2^53+1 has no float64 representation; a float hop renders it as
// ...992 or ...994 while claiming ten exact decimal places.
func TestChart_Fiat_RatesAbove2to53StayExact(t *testing.T) {
	d1 := time.Date(2024, 1, 2, 0, 0, 0, 0, time.UTC)
	const huge = "9007199254740993" // 2^53 + 1
	const want = huge + ".0000000000"
	fx := &tickerFXHistoryReader{byTicker: map[string][]v1.FXQuotePoint{
		"EUR": {{Bucket: d1, RateUSDText: "1", InverseUSDText: "1"}},
		"JPY": {{Bucket: d1, RateUSDText: huge, InverseUSDText: huge}},
	}}
	srv := v1.New(v1.Options{History: &stubHistoryReader{}, FXHistory: fx})
	ts := httpTestServer(t, srv)
	for _, q := range []string{
		"asset=fiat:USD&quote=fiat:JPY", // rate_usd leg
		"asset=fiat:JPY&quote=fiat:USD", // inverse_usd leg
		"asset=fiat:EUR&quote=fiat:JPY", // cross: rate_usd[JPY] / rate_usd[EUR]
	} {
		resp := mustGet(t, ts.URL+"/v1/chart?"+q+"&timeframe=1y&granularity=1d")
		var env struct {
			Data v1.ChartSeries `json:"data"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&env); err != nil {
			t.Fatalf("%s: decode: %v", q, err)
		}
		if resp.StatusCode != http.StatusOK || len(env.Data.Points) != 1 {
			t.Fatalf("%s: status=%d points=%d, want 200 and 1", q, resp.StatusCode, len(env.Data.Points))
		}
		if got := env.Data.Points[0].P; got != want {
			t.Errorf("%s: P = %q, want %q", q, got, want)
		}
	}
}

// A request whose grid outruns the response cap is served at the finest grain that fits and the response says so, while a
// fitting request is untouched. Both halves are asserted, with the echoed granularity matching the grain the reader was called
// at.
func TestChart_CoarsensAGranularityTheWindowCannotCarry(t *testing.T) {
	for _, tc := range []chartGranularityFitCase{
		{
			timeframe: "1y", requested: "1m", served: "15m",
			why: "365d of minutes is 525,600 grid points against a 50,000-point cap",
		},
		{
			timeframe: "1y", requested: "15m", served: "15m",
			why: "35,040 points — fits, so it is served as asked",
		},
		{
			timeframe: "1mo", requested: "1m", served: "1m",
			why: "30d of minutes is 43,200 points — under the cap, untouched",
		},
		{
			timeframe: "1w", requested: "1m", served: "1m",
			why: "10,080 points",
		},
		{
			timeframe: "24h", requested: "1m", served: "1m",
			why: "1,440 points",
		},
		{
			timeframe: "1h", requested: "1m", served: "1m",
			why: "60 points",
		},
		{
			timeframe: "all", requested: "1m", served: "1m",
			why: "no requested width — the point count is a property of the data, not the request",
		},
		{
			timeframe: "1y", requested: "1d", served: "1d",
			why: "365 points; coarsening must never touch a grain that fits",
		},
	} {
		t.Run(tc.timeframe+"_"+tc.requested, func(t *testing.T) {
			reader := &stubHistoryReader{points: []v1.HistoryPoint{
				{Bucket: time.Unix(1_770_000_000, 0).UTC(), VWAP: "0.4200"},
			}}
			srv := v1.New(v1.Options{History: reader})
			ts := httpTestServer(t, srv)

			resp := mustGet(t, ts.URL+
				"/v1/chart?asset=native&quote=fiat:USD&timeframe="+tc.timeframe+
				"&granularity="+tc.requested)
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status=%d want 200", resp.StatusCode)
			}
			var env struct {
				Data v1.ChartSeries `json:"data"`
			}
			mustDecode(t, resp, &env)

			if env.Data.Granularity != tc.served {
				t.Errorf("granularity on the wire = %q, want %q (%s)",
					env.Data.Granularity, tc.served, tc.why)
			}
			if reader.lastCall.granularity != tc.served {
				t.Errorf("reader was called at %q, want %q (%s)",
					reader.lastCall.granularity, tc.served, tc.why)
			}
			// The requested timeframe is what the caller asked for and
			// is echoed unchanged — coarsening narrows the RESOLUTION,
			// never the window.
			if env.Data.Timeframe != tc.timeframe {
				t.Errorf("timeframe = %q, want %q", env.Data.Timeframe, tc.timeframe)
			}
		})
	}
}

// A bad `?granularity=` still 400s with the served-set enumeration:
// the fit rule must not swallow an unknown grain by coarsening it onto
// a real one.
func TestChart_UnknownGranularityStill400sAtEveryTimeframe(t *testing.T) {
	for _, tf := range []string{"1h", "24h", "1w", "1mo", "1y", "all"} {
		reader := &stubHistoryReader{pointsErr: v1.ErrUnknownGranularity}
		srv := v1.New(v1.Options{History: reader})
		ts := httpTestServer(t, srv)
		resp := mustGet(t, ts.URL+"/v1/chart?asset=native&quote=fiat:USD&timeframe="+tf+"&granularity=2h")
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("timeframe=%s granularity=2h → status=%d, want 400", tf, resp.StatusCode)
		}
		// The 400 must come from an UNCOARSENED "2h" reaching the reader
		// — a fit rule that coarsened an unknown grain onto a real one
		// (e.g. "15m") before the reader ever sees it would still 400
		// here for the wrong reason and serve 200 on a live backend.
		if reader.lastCall.granularity != "2h" {
			t.Errorf("timeframe=%s: reader was called at %q, want unfitted %q",
				tf, reader.lastCall.granularity, "2h")
		}
	}
}

// A holed alias series must still reach the proxy walk: the walk was gated on
// the series being empty. Without the fix: 15 points and a 25-day gap.
func TestChart_HoledAliasSeriesStillReachesTheProxyWalk(t *testing.T) {
	store := holedFlagshipStore()
	ts := holedServer(t, store)

	env := getChart(t, ts.URL+holedChartQ)
	if got := len(env.Data.Points); got != 40 {
		t.Fatalf("points = %d, want 40 — 15 from the CEX spelling and the 25 the pool holds "+
			"between them; a holed series is not an empty one", got)
	}
	days := chartBucketDays(t, env)
	for i := 1; i < len(days); i++ {
		if gap := days[i].Sub(days[i-1]); gap != 24*time.Hour {
			t.Fatalf("gap of %s between %s and %s — the merged series must be contiguous",
				gap, days[i-1].Format(time.RFC3339), days[i].Format(time.RFC3339))
		}
	}
	// Each bucket carries its own source's mark; the pool displaces none of
	// the days the CEX spelling answered.
	byDay := chartPriceByDay(env)
	for _, n := range holedCEXDays() {
		if got := byDay[holedDay(n)]; got != holedCEXPrice {
			t.Errorf("day -%d = %q, want the CEX spelling's own mark %q", n, got, holedCEXPrice)
		}
	}
	for _, n := range holedPoolDays() {
		if got := byDay[holedDay(n)]; got != holedPoolPrice {
			t.Errorf("day -%d = %q, want the pool's own mark %q", n, got, holedPoolPrice)
		}
	}
	if !env.Flags.Triangulated {
		t.Error("flags.triangulated = false; 25 of the 40 buckets were served through the peg's SAC form")
	}
	// A filled hole reports a continuous series.
	if env.Data.Discontinuous || env.Data.GapStartsAt != nil || env.Data.GapEndsAt != nil {
		t.Errorf("discontinuous = %v (gap %v → %v) over 40 contiguous daily points",
			env.Data.Discontinuous, env.Data.GapStartsAt, env.Data.GapEndsAt)
	}
	// A holed window must keep walking the proxies.
	if len(store.pointCalls) < 4 {
		t.Errorf("reader saw only %d calls: %v — the proxy walk must run on a holed window",
			len(store.pointCalls), store.pointCalls)
	}
}

// The chart and /v1/ohlc read one store and must serve the same buckets, in
// both directions: converging the chart onto /v1/ohlc's read would silently
// empty assets only the chart reaches (the declared peg's own dollar series).
func TestChart_AgreesWithOHLCOnThePopulationItServes(t *testing.T) {
	ts := holedServer(t, holedFlagshipStore())

	chartDays := chartBucketDays(t, getChart(t, ts.URL+holedChartQ))

	from := holedDay(41).Format(time.RFC3339)
	to := holedDay(0).Format(time.RFC3339)
	resp := mustGet(t, ts.URL+"/v1/ohlc?base=native&quote=fiat:USD&interval=1d&from="+from+"&to="+to)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("ohlc status = %d, want 200", resp.StatusCode)
	}
	var ohlc struct {
		Data struct {
			Intervals []v1.OHLCSeriesBar `json:"intervals"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&ohlc); err != nil {
		t.Fatal(err)
	}
	ohlcDays := make([]time.Time, 0, len(ohlc.Data.Intervals))
	for _, b := range ohlc.Data.Intervals {
		ohlcDays = append(ohlcDays, b.T.Time().UTC())
	}

	for _, d := range chartDays {
		if !slices.ContainsFunc(ohlcDays, d.Equal) {
			t.Errorf("/v1/chart serves %s and /v1/ohlc does not", d.Format(time.RFC3339))
		}
	}
	for _, d := range ohlcDays {
		if !slices.ContainsFunc(chartDays, d.Equal) {
			t.Errorf("/v1/ohlc serves %s and /v1/chart does not — the chart is hiding a bucket "+
				"its sibling reads from the same rows", d.Format(time.RFC3339))
		}
	}
	if len(chartDays) != 40 || len(ohlcDays) != 40 {
		t.Fatalf("chart=%d bars, ohlc=%d bars, want 40 each", len(chartDays), len(ohlcDays))
	}
}

// A held-back SAC spelling fills an unanswered bucket and may not re-price an
// answered one. RED if the merge takes the last writer or blends: the served
// mark becomes the pool's 13.09 instead of the CEX spelling's 0.16.
func TestChart_ThinPoolNeverDisplacesAnAnsweredBucket(t *testing.T) {
	day := holedDay(3)
	ts := holedServer(t, newChartOHLCStore(map[string]map[time.Time]string{
		"crypto:XLM/fiat:USD":                              {day: holedCEXPrice},
		canonical.XLMSacContractID + "/" + pegAliasUSDCSAC: {day: holedThinPoolPrice},
	}))

	env := getChart(t, ts.URL+holedChartQ)
	if got := len(env.Data.Points); got != 1 {
		t.Fatalf("points = %d, want 1 — both sources hold the same single bucket", got)
	}
	if got := env.Data.Points[0].P; got != holedCEXPrice {
		t.Errorf("served %q, want the established spelling's own mark %q", got, holedCEXPrice)
	}
	if env.Flags.Triangulated {
		t.Error("flags.triangulated = true; no served bucket came from a proxy quote")
	}
}

// A bucket depends only on itself, never on what else the window contains. Sources sit on opposite sides of the 1mo boundary, so
// a per-response first-hit would serve the pool's days in the narrow window and suppress them in the wide one.
func TestChart_ABucketRendersTheSameInEveryWindow(t *testing.T) {
	ts := holedServer(t, newChartOHLCStore(map[string]map[time.Time]string{
		"crypto:XLM/fiat:USD":                              holedDays(holedCEXPrice, 40, 31),
		canonical.XLMSacContractID + "/" + pegAliasUSDCSAC: holedDays(holedPoolPrice, 5, 1),
	}))

	wide := chartPriceByDay(getChart(t, ts.URL+holedChartQ))
	narrow := getChart(t, ts.URL+"/v1/chart?asset=native&quote=fiat:USD&timeframe=1mo&granularity=1d")

	if len(narrow.Data.Points) == 0 {
		t.Fatal("the 1mo window served nothing at all")
	}
	for _, p := range narrow.Data.Points {
		day := p.T.Time().UTC().Format(time.RFC3339)
		want, ok := wide[p.T.Time().UTC()]
		if !ok {
			t.Errorf("%s served in the 1mo window and absent from the 1y window", day)
		} else if p.P != want {
			t.Errorf("%s = %q in the 1mo window and %q in the 1y window", day, p.P, want)
		}
	}
}

// A series with a hole says so on the wire. `timeframe=all` never raises
// `truncated`, so without this signal a five-year hole has no marker.
func TestChart_DiscontinuousSignal(t *testing.T) {
	ts := holedServer(t, holedCEXOnlyStore())

	env := getChart(t, ts.URL+"/v1/chart?asset=native&quote=fiat:USD&timeframe=all&granularity=1d")
	requireHoleDeclared(t, len(env.Data.Points), env.Data.Discontinuous, env.Data.GapStartsAt, env.Data.GapEndsAt)
	if env.Data.Truncated {
		t.Error("truncated = true; `timeframe=all` never raises it, which is why the gap signal exists")
	}
}

// Series carried by a proxy route keep every bucket and say they were triangulated. A declared peg's own dollar series is
// derived through XLM, must be the last route and reached only when nothing observed answered; whole-proxy assets keep every
// bucket.
func TestChart_ProxyRoutedSeriesSurviveTheMerge(t *testing.T) {
	for _, tc := range []struct {
		name       string
		asset      string
		series     map[string]map[time.Time]string
		wantPoints int
		wantPrice  string // every point, when set
	}{
		{
			"derived XLM cross", pegAliasUSDCClassic,
			map[string]map[time.Time]string{
				pegAliasUSDCClassic + "/native": {holedDay(3): "6.2500000000", holedDay(2): "6.2500000000"},
				"crypto:XLM/fiat:USD":           {holedDay(3): holedCEXPrice, holedDay(2): holedCEXPrice},
			},
			2,
			// 6.25 XLM per USDC x $0.16 per XLM = $1.00.
			"1.0000000000",
		},
		{
			"proxy-only asset", pegAliasAquaClassic,
			map[string]map[time.Time]string{
				pegAliasAquaClassic + "/" + pegAliasUSDCSAC: holedDays("0.0041000000", 5, 1),
			},
			5, "",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ts := holedServer(t, newChartOHLCStore(tc.series))

			got := getChart(t, ts.URL+"/v1/chart?asset="+tc.asset+"&quote=fiat:USD&timeframe=1y&granularity=1d")
			if n := len(got.Data.Points); n != tc.wantPoints {
				t.Fatalf("points = %d, want %d — the proxy route is the only way to this series", n, tc.wantPoints)
			}
			if !got.Flags.Triangulated {
				t.Error("flags.triangulated = false on a series served through a proxy route")
			}
			for _, p := range got.Data.Points {
				if tc.wantPrice != "" && p.P != tc.wantPrice {
					t.Errorf("derived point = %q, want %s", p.P, tc.wantPrice)
				}
			}
		})
	}
}

// Measured regression: at `timeframe=1y&granularity=1m` one constituent takes
// 8.112s and three others sum to 5.867s. A walk reading all 24 inside the 8s
// ceiling turned the 200 into a 503 with every merged bucket discarded.
func TestChart_SlowProxyCannotCostTheSeries(t *testing.T) {
	slow := &latencyStore{
		chartOHLCStore: holedFlagshipStore(),
		delay: map[string]time.Duration{
			"crypto:XLM/fiat:USD":                              300 * time.Millisecond,
			"native/" + pegAliasUSDCClassic:                    8112 * time.Millisecond,
			"crypto:XLM/" + pegAliasUSDCClassic:                2 * time.Second,
			canonical.XLMSacContractID + "/" + pegAliasUSDCSAC: 2 * time.Second,
			"crypto:XLM/crypto:USDT":                           2 * time.Second,
		},
	}
	ts := holedServer(t, slow)

	started := time.Now()
	env := getChart(t, ts.URL+"/v1/chart?asset=native&quote=fiat:USD&timeframe=1y&granularity=1m")
	elapsed := time.Since(started)

	if got := len(env.Data.Points); got < len(holedCEXDays()) {
		t.Fatalf("points = %d, want at least the %d the alias spelling holds — a slow proxy may not "+
			"cost the series it was consulted to complete", got, len(holedCEXDays()))
	}
	if elapsed > 6*time.Second {
		t.Errorf("handler took %s — the walk must stop on its own budget, well inside the 8s ceiling", elapsed)
	}
	if !env.Flags.Stale {
		t.Error("flags.stale = false; a walk that stopped short must say the series may be incomplete")
	}
}

// A source consulted to fill a series may never destroy one: a proxy error
// degrades (stale) rather than discarding 40 merged buckets as a 503.
func TestChart_ProxyReadErrorDegradesRatherThanFails(t *testing.T) {
	ts := holedServer(t, &latencyStore{
		chartOHLCStore: holedFlagshipStore(),
		fail:           map[string]error{"native/" + pegAliasUSDCClassic: context.DeadlineExceeded},
	})

	env := getChart(t, ts.URL+holedChartQ)
	if got := len(env.Data.Points); got < len(holedCEXDays()) {
		t.Fatalf("points = %d, want at least the %d the alias spelling holds", got, len(holedCEXDays()))
	}
	if !env.Flags.Stale {
		t.Error("flags.stale = false on a walk cut short by a read error")
	}
}

// An alias spelling's read error is the response: a `?granularity=` the store
// rejects stays a 400, not an empty 200 (and nothing merged means nothing to
// degrade to).
func TestChart_AliasReadErrorIsStillTheAnswer(t *testing.T) {
	ts := holedServer(t, &latencyStore{
		chartOHLCStore: newChartOHLCStore(map[string]map[time.Time]string{}),
		fail:           map[string]error{"native/fiat:USD": v1.ErrUnknownGranularity},
	})

	resp := mustGet(t, ts.URL+holedChartQ)
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("status = %d, want 400 — an alias spelling's error is the answer", resp.StatusCode)
	}
}

// `timeframe=all` on `prices_1mo`: buckets are calendar months, so a fixed
// 30-day threshold reports a hole in a contiguous year while a skipped month
// must still be reported.
func TestChart_MonthlyGranularityGapSignal(t *testing.T) {
	month := func(y int, m time.Month) time.Time { return time.Date(y, m, 1, 0, 0, 0, 0, time.UTC) }
	var year []time.Time
	for m := time.January; m <= time.December; m++ {
		year = append(year, month(2025, m))
	}
	for _, tc := range []struct {
		name       string
		months     []time.Time
		wantPoints int
		wantGap    bool
		gapStart   time.Time
		gapEnd     time.Time
	}{
		{"contiguous calendar months", year, 12, false, time.Time{}, time.Time{}},
		{"skipped March to May", []time.Time{
			month(2025, time.January), month(2025, time.February), month(2025, time.June), month(2025, time.July),
		}, 4, true, month(2025, time.February), month(2025, time.June)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			series := map[time.Time]string{}
			for _, m := range tc.months {
				series[m] = holedCEXPrice
			}
			ts := holedServer(t, newChartOHLCStore(map[string]map[time.Time]string{"crypto:XLM/fiat:USD": series}))

			env := getChart(t, ts.URL+"/v1/chart?asset=native&quote=fiat:USD&timeframe=all&granularity=1mo")
			if got := len(env.Data.Points); got != tc.wantPoints {
				t.Fatalf("points = %d, want %d", got, tc.wantPoints)
			}
			if env.Data.Discontinuous != tc.wantGap {
				t.Fatalf("discontinuous = %v, want %v (gap %v → %v) — a 31-day month is not a hole",
					env.Data.Discontinuous, tc.wantGap, env.Data.GapStartsAt, env.Data.GapEndsAt)
			}
			if !tc.wantGap {
				return
			}
			if got := env.Data.GapStartsAt.Time().UTC(); !got.Equal(tc.gapStart) {
				t.Errorf("gap_starts_at = %s, want %s", got.Format("2006-01-02"), tc.gapStart.Format("2006-01-02"))
			}
			if got := env.Data.GapEndsAt.Time().UTC(); !got.Equal(tc.gapEnd) {
				t.Errorf("gap_ends_at = %s, want %s", got.Format("2006-01-02"), tc.gapEnd.Format("2006-01-02"))
			}
		})
	}
}

// Common path, not an edge: most large assets report flags.triangulated=true, so every proxy read runs on an empty merge. A
// proxy that fails before the series is found must be skipped, not answered with an error (503, zero points).
func TestChart_FailingEarlyProxyStillFindsTheSeries(t *testing.T) {
	pool := holedDays(holedPoolPrice, 5, 1)
	for _, tc := range []struct {
		name string
		fail map[string]error
	}{
		{"first proxy pair errors", map[string]error{
			"native/" + pegAliasUSDCClassic: errors.New("prices_1d unavailable"),
		}},
		{"first proxy pair times out", map[string]error{
			"native/" + pegAliasUSDCClassic: context.DeadlineExceeded,
		}},
		{"a backer pair times out", map[string]error{
			"native/crypto:USDT": context.DeadlineExceeded,
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ts := holedServer(t, &latencyStore{
				chartOHLCStore: newChartOHLCStore(map[string]map[time.Time]string{
					canonical.XLMSacContractID + "/" + pegAliasUSDCSAC: pool,
				}),
				fail: tc.fail,
			})

			env := getChart(t, ts.URL+holedChartQ)
			if got := len(env.Data.Points); got != 5 {
				t.Fatalf("points = %d, want 5 — a failing proxy must be skipped", got)
			}
			if !env.Flags.Triangulated {
				t.Error("flags.triangulated = false on a series carried entirely by a proxy quote")
			}
			if !env.Flags.Stale {
				t.Error("flags.stale = false; a source was skipped, so the series may be short")
			}
		})
	}
}

// [chartWindow.covered] needs no readable grid point before the earliest hit and as many distinct buckets as grid points. A
// wrong `true` silently truncates a money series with no stale flag, so both count branches are pinned: covered stops after one
// read; one missing interior bucket keeps walking.
func TestChart_CoveredWindowStopsTheWalkOnlyWhenCovered(t *testing.T) {
	const missing = 100
	for _, tc := range []struct {
		name      string
		book      map[time.Time]string // under native/fiat:USD
		pool      map[time.Time]string // under the peg's SAC form
		wantCalls int                  // exact when >0; otherwise at least 2
	}{
		{"window covered after one read", holedDays(holedCEXPrice, 366, 0), nil, 1},
		{"every readable bucket held", holedDays(holedCEXPrice, 365, 1), nil, 1},
		{
			"one interior bucket missing", holedDays(holedCEXPrice, 365, 1, missing),
			map[time.Time]string{holedDay(missing): holedPoolPrice},
			0,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			series := map[string]map[time.Time]string{"native/fiat:USD": tc.book}
			if tc.pool != nil {
				series[canonical.XLMSacContractID+"/"+pegAliasUSDCSAC] = tc.pool
			}
			store := newChartOHLCStore(series)
			ts := holedServer(t, store)

			env := getChart(t, ts.URL+holedChartQ)
			if env.Data.Discontinuous {
				t.Fatalf("series is not contiguous (gap %v → %v)", env.Data.GapStartsAt, env.Data.GapEndsAt)
			}
			if tc.wantCalls > 0 {
				if got := len(store.pointCalls); got != tc.wantCalls {
					t.Errorf("reader saw %d calls, want %d — a fully covered window has nothing left to fill: %v",
						got, tc.wantCalls, store.pointCalls)
				}
				if env.Flags.Stale {
					t.Error("flags.stale = true; stopping because the window is COVERED is not a degradation")
				}
				return
			}
			byDay := chartPriceByDay(env)
			if got, ok := byDay[holedDay(missing)]; !ok || got != holedPoolPrice {
				t.Fatalf("day -%d = %q (present=%v), want the proxy's %q — the window is not covered "+
					"while a bucket inside it is missing (calls=%d)",
					missing, got, ok, holedPoolPrice, len(store.pointCalls))
			}
			if len(store.pointCalls) < 2 {
				t.Errorf("reader saw %d call(s): %v — a covered-window stop fired on an UNCOVERED window",
					len(store.pointCalls), store.pointCalls)
			}
		})
	}
}

// A window with a bucket no source traded in can never be covered, so every source is read, each costing only the buckets still
// missing. The walk ends by exhausting its list without flags.stale, and a later source holding a missing bucket is still
// merged.
func TestChart_UnfillableHoleDoesNotRunTheWalkToBudget(t *testing.T) {
	var scattered []int
	for n := 12; n <= 360; n += 12 {
		scattered = append(scattered, n)
	}
	for _, tc := range []struct {
		name   string
		holes  []int
		filled []int // holes the last proxy (the peg's SAC pool) holds
		// Rows returned by every read after the first; with more than one
		// span, the dense proxy and the pool each also return probe rows.
		laterRows int
	}{
		{"one hole no source holds", []int{100}, nil, 0},
		{"three holes, a later source fills one", []int{40, 100, 300}, []int{100}, 1 + 2},
		// The two one-day gaps fit in the six missing days and are bridged,
		// so the dense proxy also returns days 21 and 61, which the book holds.
		{"adjacent hole runs", []int{20, 22, 60, 62, 100, 200}, []int{60, 200}, 2 + 2 + 2},
		// Eleven-day gaps: only two fit in the 30 (then 28) missing days,
		// so the dense proxy returns those 22 held days and the pool its two.
		{"thirty holes spread across the year", scattered, []int{120, 240}, 22 + 2 + 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool := map[time.Time]string{}
			for _, n := range tc.filled {
				pool[holedDay(n)] = holedPoolPrice
			}
			series := map[string]map[time.Time]string{
				"native/fiat:USD":                                  holedDays(holedCEXPrice, 365, 1, tc.holes...),
				"native/" + pegAliasUSDCClassic:                    holedDays(holedThinPoolPrice, 365, 1, tc.holes...),
				canonical.XLMSacContractID + "/" + pegAliasUSDCSAC: pool,
			}
			store := &spanCostStore{
				chartOHLCStore: newChartOHLCStore(series),
				missing:        time.Duration(len(tc.holes)) * 24 * time.Hour,
				perSource:      map[string]*spanCost{},
			}
			ts := holedServer(t, store)

			env := getChart(t, ts.URL+holedChartQ)
			if env.Flags.Stale {
				t.Errorf("flags.stale = true after %d reads; nothing cut the walk short — a hole "+
					"no source holds is not a degradation", store.reads)
			}
			byDay := chartPriceByDay(env)
			for _, n := range tc.holes {
				got, served := byDay[holedDay(n)]
				switch {
				case slices.Contains(tc.filled, n) && got != holedPoolPrice:
					t.Errorf("day -%d = %q, want the later source's %q", n, got, holedPoolPrice)
				case !slices.Contains(tc.filled, n) && served:
					t.Errorf("day -%d served, but no source holds it", n)
				}
			}
			if store.laterRows != tc.laterRows {
				t.Errorf("reads after the first returned %d rows, want %d — a later source must be "+
					"read over the missing buckets only", store.laterRows, tc.laterRows)
			}
			for src, c := range store.perSource {
				if c.reads > 1+len(tc.holes) || c.width > 2*store.missing {
					t.Errorf("%s: %d reads over %v, want at most %d reads over %v — a later "+
						"source's cost must be bounded by the missing buckets",
						src, c.reads, c.width, 1+len(tc.holes), 2*store.missing)
				}
				if _, holds := series[src]; !holds && c.reads > 1 {
					t.Errorf("%s holds nothing but was read %d times, want 1", src, c.reads)
				}
			}
		})
	}
}

// TestChart_MarketCap_RequestDeadlineIs503NotEmptySeries pins that the blanket request deadline firing inside market_cap answers
// an error, never emptyMarketCapSeries at 200 with Flags{}, which callers render as "market cap $0" for a real asset.
// RequestTimeout is set below every per-handler budget so the deadline observed is the blanket one.
func TestChart_MarketCap_RequestDeadlineIs503NotEmptySeries(t *testing.T) {
	srv := v1.New(v1.Options{
		History: stallingMarketCapHistory{&stubHistoryReader{}},
		Supply: &stubSupplyLooker{daily: []timescale.SupplyDayPoint{
			{Bucket: time.Now().UTC().Truncate(24 * time.Hour), Circulating: big.NewInt(1_000_0000000)},
		}},
		VerifiedCurrencies: newTestCatalogue(t),
		RequestTimeout:     150 * time.Millisecond,
	})
	ts := httpTestServer(t, srv)

	resp := mustGet(t, ts.URL+"/v1/chart?asset=native&quote=fiat:USD&price_type=market_cap&timeframe=1y&granularity=1d")
	body, _ := readAll(resp)
	if resp.StatusCode == http.StatusOK {
		var env struct {
			Data  v1.ChartSeries `json:"data"`
			Flags v1.Flags       `json:"flags"`
		}
		_ = json.Unmarshal([]byte(body), &env)
		t.Fatalf("status = 200 with %d points and stale=%v — a blown request deadline must never be "+
			"answered with a market-cap series a caller will read as fact",
			len(env.Data.Points), env.Flags.Stale)
	}
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503 (a request deadline is retryable capacity): %s", resp.StatusCode, body)
	}
	if !strings.Contains(body, "chart-timeout") {
		t.Errorf("expected the `chart-timeout` problem type in the body, got: %s", body)
	}
	if cc := resp.Header.Get("Cache-Control"); cc != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", cc)
	}
}

// TestChart_MarketCap_ReadFailureFlagsStale: a plain read failure still serves the empty series, but flags.stale says it is
// empty because the read failed, not because the asset has no market cap.
func TestChart_MarketCap_ReadFailureFlagsStale(t *testing.T) {
	srv := v1.New(v1.Options{
		History:            &stubHistoryReader{pointsErr: errChartReadBroke},
		Supply:             &stubSupplyLooker{},
		VerifiedCurrencies: newTestCatalogue(t),
	})
	ts := httpTestServer(t, srv)

	resp := mustGet(t, ts.URL+"/v1/chart?asset=native&quote=fiat:USD&price_type=market_cap&timeframe=1y&granularity=1d")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 (the empty-series degrade is the documented shape)", resp.StatusCode)
	}
	var env struct {
		Data  v1.ChartSeries `json:"data"`
		Flags v1.Flags       `json:"flags"`
	}
	mustDecode(t, resp, &env)
	if len(env.Data.Points) != 0 {
		t.Fatalf("points = %d, want 0", len(env.Data.Points))
	}
	if !env.Flags.Stale {
		t.Error("flags.stale = false on a market-cap series emptied by a READ FAILURE — unflagged, " +
			"it claims the asset has no market cap, which is a different fact")
	}
}

// The fiat and fiat-cross legs shared the market-cap leg's shape exactly:
// a blown ListFXHistory budget fell through to an empty series at 200 with
// no flag. Same fix, same proof.
func TestChart_Fiat_RequestDeadlineIs503NotEmptySeries(t *testing.T) {
	srv := v1.New(v1.Options{
		History:            &stubHistoryReader{},
		FXHistory:          stallingFXHistory{},
		VerifiedCurrencies: newTestCatalogue(t),
		RequestTimeout:     150 * time.Millisecond,
	})
	ts := httpTestServer(t, srv)

	for _, q := range []string{
		"/v1/chart?asset=fiat:EUR&quote=fiat:USD&timeframe=1y&granularity=1d",
		"/v1/chart?asset=fiat:EUR&quote=fiat:GBP&timeframe=1y&granularity=1d",
	} {
		resp := mustGet(t, ts.URL+q)
		body, _ := readAll(resp)
		if resp.StatusCode == http.StatusOK {
			var env struct {
				Data  v1.ChartSeries `json:"data"`
				Flags v1.Flags       `json:"flags"`
			}
			_ = json.Unmarshal([]byte(body), &env)
			t.Fatalf("%s: status = 200 with %d points and stale=%v — a blown fx read deadline must not be served as an empty series a caller reads as fact",
				q, len(env.Data.Points), env.Flags.Stale)
		}
		if resp.StatusCode != http.StatusServiceUnavailable {
			t.Fatalf("%s: status = %d, want 503: %s", q, resp.StatusCode, body)
		}
		if !strings.Contains(body, "chart-timeout") {
			t.Errorf("%s: expected the chart-timeout problem type, got: %s", q, body)
		}
	}
}

// TestChart_EmptySeriesCarriesCoverageFrom: the chart window always ends at now, so it can never sit below the floor; the floor
// is the answer. An empty 24h chart with coverage_from says "quiet"; without the field it says "nothing held".
func TestChart_EmptySeriesCarriesCoverageFrom(t *testing.T) {
	probe := &coverageFloorProbe{floor: xlmCoverageFloor, found: true}
	ts := emptyHistoryServer(t, probe)

	resp := mustGet(t, ts.URL+"/v1/chart?asset=crypto:XLM&quote=fiat:USD&timeframe=24h")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	var env coverageMeta
	mustDecode(t, resp, &env)
	if env.CoverageFrom == nil || !env.CoverageFrom.Equal(xlmCoverageFloor) {
		t.Fatalf("coverage_from = %v, want %s", env.CoverageFrom, xlmCoverageFloor)
	}
	if env.Flags.OutsideCoverage {
		t.Errorf("flags.outside_coverage = true on a window ending at now")
	}
}

// TestChart_FiatQuoteFloorIsTheProxySet: a fiat quote is served from its proxy list after the literal pair, so an empty 24h
// chart for AQUA/fiat:USD with only AQUA/USDC buckets says "quiet since the peg's floor", not "nothing held".
func TestChart_FiatQuoteFloorIsTheProxySet(t *testing.T) {
	t.Parallel()
	usdc := mustParseAsset(t, usdcClassicID)
	aqua := mustParseAsset(t, aquaClassicID)
	probe := &coverageFloorProbe{byPair: map[string]time.Time{
		probeKey(aqua, usdc): pegFloor2021,
	}}
	ts := fiatCoverageServer(t, probe)

	resp := mustGet(t, ts.URL+"/v1/chart?asset="+aquaClassicID+"&quote=fiat:USD&timeframe=24h")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	var env coverageMeta
	mustDecode(t, resp, &env)
	assertCoverage(t, env, &pegFloor2021, false)
}

// TestChart_XLMCrossFloorIsTheLaterLeg: the through-XLM series exists only where both legs do, so its floor is the later leg's.
// Folding XLM's own fiat floor in would predate the asset, and an empty asset leg must not surface XLM's floor.
func TestChart_XLMCrossFloorIsTheLaterLeg(t *testing.T) {
	t.Parallel()
	aqua := mustParseAsset(t, aquaClassicID)
	native := canonical.NativeAsset()
	usd := mustParseAsset(t, "fiat:USD")
	assetLegFloor := time.Date(2024, 3, 1, 0, 0, 0, 0, time.UTC)

	get := func(t *testing.T, probe *coverageFloorProbe) coverageMeta {
		t.Helper()
		ts := fiatCoverageServer(t, probe)
		resp := mustGet(t, ts.URL+"/v1/chart?asset="+aquaClassicID+"&quote=fiat:USD&timeframe=24h")
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want 200", resp.StatusCode)
		}
		var env coverageMeta
		mustDecode(t, resp, &env)
		return env
	}

	t.Run("both legs held: the later leg is the floor", func(t *testing.T) {
		env := get(t, &coverageFloorProbe{byPair: map[string]time.Time{
			probeKey(aqua, native): assetLegFloor,
			probeKey(native, usd):  xlmCoverageFloor,
		}})
		assertCoverage(t, env, &assetLegFloor, false)
	})
	t.Run("asset leg absent: the cross has no floor", func(t *testing.T) {
		env := get(t, &coverageFloorProbe{byPair: map[string]time.Time{
			probeKey(native, usd): xlmCoverageFloor,
		}})
		assertCoverage(t, env, nil, false)
	})
}

func TestChart_DegradedFailureExitsAreNoStore(t *testing.T) {
	fxFail := &stubFXHistoryReader{err: errors.New("fx_quotes: broke")}
	cases := []struct {
		name, path string
		opts       v1.Options
	}{
		{
			"fiat fx failure", "/v1/chart?asset=fiat:EUR&quote=fiat:USD&timeframe=1y&granularity=1d",
			v1.Options{History: &stubHistoryReader{}, FXHistory: fxFail},
		},
		{
			"fiat-cross fx failure", "/v1/chart?asset=fiat:EUR&quote=fiat:GBP&timeframe=1y&granularity=1d",
			v1.Options{History: &stubHistoryReader{}, FXHistory: fxFail},
		},
		{
			"market cap price read failure", "/v1/chart?asset=native&quote=fiat:USD&price_type=market_cap&timeframe=1y&granularity=1d",
			v1.Options{History: &stubHistoryReader{pointsErr: errChartReadBroke}, Supply: &stubSupplyLooker{}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tc.opts.VerifiedCurrencies = newTestCatalogue(t)
			ts := httpTestServer(t, v1.New(tc.opts))
			assertNoStore(t, mustGet(t, ts.URL+tc.path))
		})
	}
}

// TestChart_NonstandardDecimals_NormalizesPriceNotVolumeUSD: each point's `p` is the raw CAGG ratio times K (10^(9-7) = 100
// here); `v_usd` is unchanged because prices_<gran>.volume_usd is already USD-denominated and invariant to the decimals split.
func TestChart_NonstandardDecimals_NormalizesPriceNotVolumeUSD(t *testing.T) {
	cache := nonstandardDecimalsCacheWith(t, flaggedAsset, 9)
	t0 := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	vusd := "1234.56"
	reader := &stubHistoryReader{points: []v1.HistoryPoint{{
		Bucket: t0, VWAP: "41.32", VolumeUSD: &vusd,
	}}}
	srv := v1.New(v1.Options{
		History:             reader,
		NonstandardDecimals: cache,
	})
	ts := startHTTPTest(t, srv.Handler())

	resp := mustGet(t, ts.URL+"/v1/chart?asset="+flaggedAsset+"&quote="+classicUSDC+"&timeframe=24h")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	body, _ := readAll(resp)
	if !strings.Contains(body, `"p":"4132.0000000000"`) {
		t.Errorf("chart body missing normalized point price 4132.0000000000: %s", body)
	}
	if !strings.Contains(body, `"v_usd":"1234.56"`) {
		t.Errorf("chart v_usd must be untouched (already USD-anchored): %s", body)
	}
}

// TestChart_NonstandardDecimals_7dpByteIdentical — wiring the cache must
// not reformat an unflagged pair's points.
func TestChart_NonstandardDecimals_7dpByteIdentical(t *testing.T) {
	cache := nonstandardDecimalsCacheWith(t, flaggedAsset, 9)
	t0 := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	reader := &stubHistoryReader{points: []v1.HistoryPoint{{Bucket: t0, VWAP: "0.1242"}}}
	srv := v1.New(v1.Options{
		History:             reader,
		NonstandardDecimals: cache,
	})
	ts := startHTTPTest(t, srv.Handler())

	resp := mustGet(t, ts.URL+"/v1/chart?asset=native&quote="+classicUSDC+"&timeframe=24h")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	body, _ := readAll(resp)
	if !strings.Contains(body, `"p":"0.1242"`) {
		t.Errorf("7dp chart points must be byte-identical; body: %s", body)
	}
}

// TestChart_StablecoinFallback_ReachesPegSACTwin: the USD-proxy walk must also read the peg's SAC spelling, not just the classic
// one configured. Soroban AMMs trade the SAC wrapper, so a classic-only walk returned 0 points where the SAC quote held the
// series.
func TestChart_StablecoinFallback_ReachesPegSACTwin(t *testing.T) {
	usdc := installPegAliasRegistry(t)
	t0 := time.Unix(1_770_000_000, 0).UTC()
	reader := &pairKeyedHistoryReader{byPair: map[string][]v1.HistoryPoint{
		// The Soroban pool's series: both legs in SAC form.
		pegAliasAquaSAC + "/" + pegAliasUSDCSAC: {
			{Bucket: t0, VWAP: "0.0041"},
			{Bucket: t0.Add(time.Hour), VWAP: "0.0042"},
		},
	}}
	srv := v1.New(v1.Options{History: reader, USDPeggedClassics: []canonical.Asset{usdc}, Clock: t0FixtureClock})
	ts := httpTestServer(t, srv)

	env := getChart(t, ts.URL+"/v1/chart?asset=AQUA:"+pegAliasAquaIssuer+
		"&quote=fiat:USD&timeframe=24h&granularity=1h")
	if len(env.Data.Points) != 2 {
		t.Fatalf("got %d points, want 2 — the USD proxy must reach the peg's SAC form", len(env.Data.Points))
	}
	if !env.Flags.Triangulated {
		t.Error("flags.triangulated = false; the series was served through the peg, not the requested quote")
	}
	if env.Data.AssetID != pegAliasAquaClassic {
		t.Errorf("asset_id = %q, want %q (echo the requested form)", env.Data.AssetID, pegAliasAquaClassic)
	}
	// SAC LAST is a money-safety ordering, not a style choice: the walk
	// takes the first form that answers, so classic depth must be read
	// before a thin Soroban pool. Held to ONE base spelling so the
	// comparison isolates the peg's alias order — two reads that differ
	// on both sides would order themselves by the base loop alone.
	classicAt := callIndex(reader.calls, pegAliasAquaClassic+"/"+pegAliasUSDCClassic)
	sacAt := callIndex(reader.calls, pegAliasAquaClassic+"/"+pegAliasUSDCSAC)
	if classicAt < 0 || sacAt < 0 {
		t.Fatalf("walk missed a combination: classic-peg at %d, SAC-peg at %d (calls=%v)", classicAt, sacAt, reader.calls)
	}
	if classicAt > sacAt {
		t.Errorf("classic peg read at %d, after its SAC form at %d — SAC must be last", classicAt, sacAt)
	}
}

// TestChart_StablecoinFallback_EveryClassicPegBeforeAnySAC: with two declared pegs, every peg's classic form is read before any
// SAC form. A per-peg interleave would let a thin Soroban pool re-price a series the deep classic book already served.
func TestChart_StablecoinFallback_EveryClassicPegBeforeAnySAC(t *testing.T) {
	usdc := installPegAliasRegistry(t)
	pyusd := mustClassicAsset(t, "PYUSD", pegAliasPYUSDIssuer)
	t0 := time.Unix(1_770_000_000, 0).UTC()
	reader := &pairKeyedHistoryReader{byPair: map[string][]v1.HistoryPoint{
		// Thin Soroban pool, quoted in the FIRST peg's SAC.
		pegAliasAquaClassic + "/" + pegAliasUSDCSAC: {
			{Bucket: t0, VWAP: "0.0041"},
		},
		// Deep classic book, quoted in the SECOND peg's classic form.
		pegAliasAquaClassic + "/" + pegAliasPYUSDClassic: {
			{Bucket: t0, VWAP: "0.0099"},
		},
	}}
	srv := v1.New(v1.Options{History: reader, USDPeggedClassics: []canonical.Asset{usdc, pyusd}})
	ts := httpTestServer(t, srv)

	env := getChart(t, ts.URL+"/v1/chart?asset=AQUA:"+pegAliasAquaIssuer+
		"&quote=fiat:USD&timeframe=24h&granularity=1h")
	if len(env.Data.Points) != 1 {
		t.Fatalf("got %d points, want 1", len(env.Data.Points))
	}
	if got := env.Data.Points[0].P; got != "0.0099" {
		t.Errorf("served %s — the second peg's classic book must be read before the first peg's SAC pool (0.0041)", got)
	}
	deepAt := callIndex(reader.calls, pegAliasAquaClassic+"/"+pegAliasPYUSDClassic)
	thinAt := callIndex(reader.calls, pegAliasAquaClassic+"/"+pegAliasUSDCSAC)
	if deepAt < 0 {
		t.Fatalf("second peg's classic form never read (calls=%v)", reader.calls)
	}
	if thinAt >= 0 && thinAt < deepAt {
		t.Errorf("first peg's SAC read at %d, before the second peg's classic form at %d (calls=%v)", thinAt, deepAt, reader.calls)
	}
}

// TestChart_StablecoinFallback_SkipsPegSpellingOfTheBase: a base and proxy quote that are the same asset in two spellings must
// not be read; their pair has no rows by construction and every combination shares the handler's one 8s deadline.
func TestChart_StablecoinFallback_SkipsPegSpellingOfTheBase(t *testing.T) {
	usdc := installPegAliasRegistry(t)
	reader := &pairKeyedHistoryReader{byPair: map[string][]v1.HistoryPoint{}}
	srv := v1.New(v1.Options{History: reader, USDPeggedClassics: []canonical.Asset{usdc}})
	ts := httpTestServer(t, srv)

	resp := mustGet(t, ts.URL+"/v1/chart?asset=USDC:"+pegAliasUSDCIssuer+
		"&quote=fiat:USD&timeframe=24h&granularity=1h")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status=%d", resp.StatusCode)
	}
	for _, call := range reader.calls {
		switch call {
		case pegAliasUSDCClassic + "/" + pegAliasUSDCSAC, pegAliasUSDCSAC + "/" + pegAliasUSDCClassic:
			t.Errorf("read %q — the two sides are one asset, never a market", call)
		}
	}
}

// TestChart_DeclaredPeg_FiatUSD_CrossesThroughXLM: the declared USD peg has no USD-quoted buckets under any spelling and the
// proxy walk cannot proxy it through itself, so USDC would chart empty. Its price is derived by crossing the peg/XLM pools with
// XLM's dollar series bucket by bucket, emitting only buckets present on both legs.
func TestChart_DeclaredPeg_FiatUSD_CrossesThroughXLM(t *testing.T) {
	usdc := installPegAliasRegistry(t)
	t0 := time.Unix(1_770_000_000, 0).UTC()
	vol0, vol1 := "12345.67", "890.12"
	reader := &pairKeyedHistoryReader{byPair: map[string][]v1.HistoryPoint{
		pegAliasUSDCSAC + "/" + canonical.XLMSacContractID: {
			{Bucket: t0, VWAP: "5", VolumeUSD: &vol0},
			{Bucket: t0.Add(time.Hour), VWAP: "5.05", VolumeUSD: &vol1},
			{Bucket: t0.Add(2 * time.Hour), VWAP: "5.1"},
		},
		"crypto:XLM/fiat:USD": {
			{Bucket: t0, VWAP: "0.2"},
			{Bucket: t0.Add(time.Hour), VWAP: "0.198"},
		},
	}}
	srv := v1.New(v1.Options{History: reader, USDPeggedClassics: []canonical.Asset{usdc}, Clock: t0FixtureClock})
	ts := httpTestServer(t, srv)

	env := getChart(t, ts.URL+"/v1/chart?asset=USDC:"+pegAliasUSDCIssuer+
		"&quote=fiat:USD&timeframe=24h&granularity=1h")
	if len(env.Data.Points) != 2 {
		t.Fatalf("got %d points, want 2 — the declared peg's USD series must be derived through XLM (calls=%v)", len(env.Data.Points), reader.calls)
	}
	if got := env.Data.Points[0].P; got != "1.0000000000" {
		t.Errorf("points[0].p = %s, want 1.0000000000 (5 × 0.2)", got)
	}
	if got := env.Data.Points[1].P; got != "0.9999000000" {
		t.Errorf("points[1].p = %s, want 0.9999000000 (5.05 × 0.198)", got)
	}
	if got := env.Data.Points[0].VUSD; got == nil || *got != vol0 {
		t.Errorf("points[0].v_usd = %v, want %s (the asset leg's own USD volume)", got, vol0)
	}
	if !env.Data.Points[1].T.Time().Equal(t0.Add(time.Hour)) {
		t.Errorf("points[1].t = %s, want %s", env.Data.Points[1].T, t0.Add(time.Hour))
	}
	if !env.Flags.Triangulated {
		t.Error("flags.triangulated = false; a series composed through XLM is derived, not traded")
	}
	if env.Data.AssetID != pegAliasUSDCClassic || env.Data.Quote != "fiat:USD" {
		t.Errorf("asset_id/quote = %q/%q, want %q/fiat:USD (echo the request)", env.Data.AssetID, env.Data.Quote, pegAliasUSDCClassic)
	}
}

// TestChart_FiatFallback_XLMCrossRunsLast: the XLM cross sits after every directly observed market; a pool quoted in the peg's
// SAC is served as-is and the XLM legs are then not read. A derived value never displaces an observed one.
func TestChart_FiatFallback_XLMCrossRunsLast(t *testing.T) {
	usdc := installPegAliasRegistry(t)
	t0 := time.Unix(1_770_000_000, 0).UTC()
	reader := &pairKeyedHistoryReader{byPair: map[string][]v1.HistoryPoint{
		pegAliasAquaSAC + "/" + pegAliasUSDCSAC: {
			{Bucket: t0, VWAP: "0.0041"},
		},
		pegAliasAquaClassic + "/native": {
			{Bucket: t0, VWAP: "0.02"},
		},
		"crypto:XLM/fiat:USD": {
			{Bucket: t0, VWAP: "0.2"},
		},
	}}
	srv := v1.New(v1.Options{History: reader, USDPeggedClassics: []canonical.Asset{usdc}})
	ts := httpTestServer(t, srv)

	env := getChart(t, ts.URL+"/v1/chart?asset=AQUA:"+pegAliasAquaIssuer+
		"&quote=fiat:USD&timeframe=24h&granularity=1h")
	if len(env.Data.Points) != 1 {
		t.Fatalf("got %d points, want 1", len(env.Data.Points))
	}
	if got := env.Data.Points[0].P; got != "0.0041" {
		t.Errorf("served %s — the observed pool (0.0041) must win over the XLM-derived value", got)
	}
	if at := callIndex(reader.calls, pegAliasAquaClassic+"/native"); at >= 0 {
		t.Errorf("XLM leg read at %d although a proxy already answered (calls=%v)", at, reader.calls)
	}
}

// TestChart_DeclaredPeg_ThroughXLM_LegReadFailureIsNotAnEmptySeries: a failed alias read on either through-XLM leg answers as
// the failure it is (503 on deadline, 500 on store error), never as a cacheable unflagged `200 points: []`.
func TestChart_DeclaredPeg_ThroughXLM_LegReadFailureIsNotAnEmptySeries(t *testing.T) {
	cases := []struct {
		name    string
		failFor func(base, quote string) error
		want    int
	}{
		{
			name: "asset leg deadline",
			failFor: func(base, quote string) error {
				if isUSDCSpelling(base) && isXLMSpelling(quote) {
					return context.DeadlineExceeded
				}
				return nil
			},
			want: http.StatusServiceUnavailable,
		},
		{
			name: "pivot leg store error",
			failFor: func(base, quote string) error {
				if isXLMSpelling(base) && quote == "fiat:USD" {
					return errors.New("pq: connection reset")
				}
				return nil
			},
			want: http.StatusInternalServerError,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp := mustGet(t, throughXLMLegChartURL(t, true, tc.failFor))
			if resp.StatusCode != tc.want {
				var env chartEnvelope
				_ = json.NewDecoder(resp.Body).Decode(&env)
				t.Fatalf("status=%d, want %d (points=%d stale=%v) — a failed leg read was served as an empty series",
					resp.StatusCode, tc.want, len(env.Data.Points), env.Flags.Stale)
			}
		})
	}
}

// TestChart_DeclaredPeg_ThroughXLM_DegradedEmptyLegFlagsStale: a pivot leg left empty by failed proxy reads marks the empty
// reply flags.stale=true, since the emptiness may be the failure's doing, not the market's. The peg's own book is never a
// pivot source, so the failing proxy is another USD backer.
func TestChart_DeclaredPeg_ThroughXLM_DegradedEmptyLegFlagsStale(t *testing.T) {
	url := throughXLMLegChartURL(t, false, func(base, quote string) error {
		if isXLMSpelling(base) && quote == "crypto:USDT" {
			return errors.New("pq: connection reset")
		}
		return nil
	})
	env := getChart(t, url)
	if len(env.Data.Points) != 0 {
		t.Fatalf("got %d points, want 0", len(env.Data.Points))
	}
	if !env.Flags.Stale {
		t.Error("flags.stale = false; a cross left empty by a failed leg read must be flagged degraded")
	}
}

// chartGuardLookalike is AQUA's code under an issuer that is not Aquarius':
// a verified-ticker collision the detail page refuses to value.
const chartGuardLookalike = "AQUA-GA5ZSEJYB37JRC5AVCIA5MOP4RHTM335X2KGX3IHOJAPP5RE34K4KZVN"

// chartGranularityFitCase is one (timeframe, requested grain) request
// and the grain the response must both READ and REPORT.
type chartGranularityFitCase struct {
	timeframe string
	requested string
	served    string
	why       string
}

// errChartReadBroke is a plain read failure carrying no deadline signal,
// so the deadline and non-deadline halves below are told apart by the
// request context alone.
var errChartReadBroke = errors.New("prices_1d: broke")

// stallingMarketCapHistory blocks its price-series read until the caller's context is done, then returns that error, as a cold
// prices_1d scan does when a deadline beats it. Everything else is the ordinary stub, so only the market-cap price leg stalls.
type stallingMarketCapHistory struct{ *stubHistoryReader }

func (stallingMarketCapHistory) HistoryPointsInRange(
	ctx context.Context, _ canonical.Pair, _ string, _, _ time.Time, _ int,
) ([]v1.HistoryPoint, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

// stallingFXHistory blocks until the request budget expires, the way a
// slow fx_quotes read does, and returns the context's own error.
type stallingFXHistory struct{}

func (stallingFXHistory) ListFXHistory(ctx context.Context, _ string, _, _ time.Time) ([]v1.FXQuotePoint, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

// TestChartAll_ChargesByGranularity: timeframe=all has no window to coarsen against, so the grain must select the price as on
// /v1/history/since-inception; a bounded timeframe is already capped by coarsening and stays at the base token.
func TestChartAll_ChargesByGranularity(t *testing.T) {
	const pair = "/v1/chart?base=native&quote=fiat:USD"
	cases := []struct {
		name, query   string
		wantRemaining int
	}{
		{"all default grain", "&timeframe=all", 99},
		{"all 1d", "&timeframe=all&granularity=1d", 99},
		{"all 4h", "&timeframe=all&granularity=4h", 94},
		{"all 1m", "&timeframe=all&granularity=1m", 87},
		{"bounded 1m", "&timeframe=1h&granularity=1m", 99},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ts, _ := newSinceInceptionLimitedServer(t, 100)
			resp := mustGet(t, ts.URL+pair+tc.query)
			got := remainingBeforeProbe(t, resp, ts.URL+"/v1/chart")
			if got != tc.wantRemaining {
				t.Fatalf("remaining = %d, want %d (status %d)", got, tc.wantRemaining, resp.StatusCode)
			}
		})
	}
}

// TestChartAll_DeniedGrainDoesNoRead: the surcharge lands before the read.
func TestChartAll_DeniedGrainDoesNoRead(t *testing.T) {
	ts, reader := newSinceInceptionLimitedServer(t, 13)
	if resp := mustGet(t, ts.URL+"/v1/chart?base=native&quote=fiat:USD&timeframe=1h"); resp.StatusCode != http.StatusOK {
		t.Fatalf("bounded request status = %d, want 200", resp.StatusCode)
	}
	reader.oneMinuteReads.Store(0)
	resp := mustGet(t, ts.URL+"/v1/chart?base=native&quote=fiat:USD&timeframe=all&granularity=1m")
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429", resp.StatusCode)
	}
	if n := reader.oneMinuteReads.Load(); n != 0 {
		t.Fatalf("store served %d 1m read(s) for a denied request", n)
	}
}

// A fiat series fed by one licensed feed names it; one fed by on-chain venues names nothing.
func TestChart_Fiat_CreditNamesTheOneFeed(t *testing.T) {
	from := time.Now().UTC().Add(-24 * time.Hour)
	d1 := from.Add(2 * time.Hour)
	fx := &stubFXHistoryReader{points: []v1.FXQuotePoint{
		{Bucket: d1, RateUSDText: "1.08", InverseUSDText: "0.92592592592592592593", Source: "ecb"},
		{Bucket: d1.Add(24 * time.Hour), RateUSDText: "1.09", InverseUSDText: "0.91743119266055045872", Source: "ecb"},
	}}
	srv := v1.New(v1.Options{History: &stubHistoryReader{}, FXHistory: fx})
	ts := httpTestServer(t, srv)
	resp := mustGet(t, ts.URL+"/v1/chart?asset=fiat:EUR&quote=fiat:USD&timeframe=24h")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status=%d want 200", resp.StatusCode)
	}
	var page struct {
		Data v1.ChartSeries `json:"data"`
	}
	mustDecode(t, resp, &page)
	if !strings.Contains(page.Data.Credit, "European Central Bank") {
		t.Errorf("credit = %q, want the ECB named on an all-ECB series", page.Data.Credit)
	}

	fx.points[1].Source = "sdex"
	// A fresh server: the first would replay its cached series until the next daily bucket closes.
	ts = httpTestServer(t, v1.New(v1.Options{History: &stubHistoryReader{}, FXHistory: fx}))
	resp = mustGet(t, ts.URL+"/v1/chart?asset=fiat:EUR&quote=fiat:USD&timeframe=24h")
	var mixed struct {
		Data v1.ChartSeries `json:"data"`
	}
	mustDecode(t, resp, &mixed)
	if mixed.Data.Credit != "" {
		t.Errorf("credit = %q, want none once an on-chain point joins the series", mixed.Data.Credit)
	}
}
