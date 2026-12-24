package v1_test

import (
	"context"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"testing"
	"time"

	v1 "github.com/Stellar-Index/StellarIndex/internal/api/v1"
	"github.com/Stellar-Index/StellarIndex/internal/pricingguard"
	"github.com/Stellar-Index/StellarIndex/internal/sources/blend"
	"github.com/Stellar-Index/StellarIndex/internal/storage/clickhouse"
	"github.com/Stellar-Index/StellarIndex/internal/storage/timescale"
)

// stubBadDebtLending serves fixed bad-debt events and records the backstop it was asked about.
type stubBadDebtLending struct {
	stubLendingReader
	events   []timescale.LendingBadDebtEvent
	backstop string
}

func (r *stubBadDebtLending) LendingBadDebtEvents(_ context.Context, _, backstop string, _ bool) ([]timescale.LendingBadDebtEvent, error) {
	r.backstop = backstop
	return r.events, nil
}

// badDebtCursors reports every writer cursor at last.
type badDebtCursors struct{ last uint32 }

func (badDebtCursors) ListCursors(context.Context) ([]timescale.Cursor, error) { return nil, nil }

func (c badDebtCursors) GetCursor(_ context.Context, source, sub string) (timescale.Cursor, error) {
	return timescale.Cursor{Source: source, Sub: sub, LastLedger: c.last}, nil
}

// badDebtExplorer serves the backstop's position and d_rate 1.0 at every event's transaction.
type badDebtExplorer struct {
	*stubExplorerReader
	pos clickhouse.LendingAccountPositions
}

func (e badDebtExplorer) LendingAccountPositions(context.Context, string, string) (clickhouse.LendingAccountPositions, error) {
	return e.pos, nil
}

func (badDebtExplorer) LendingReservesAtTxs(_ context.Context, _, _ string, assets []string, txs []clickhouse.LendingTxRef) (map[clickhouse.LendingTxReserve]blend.ReserveData, error) {
	out := map[clickhouse.LendingTxReserve]blend.ReserveData{}
	for _, tx := range txs {
		for _, a := range assets {
			out[clickhouse.LendingTxReserve{LendingTxRef: tx, Asset: a}] = blend.ReserveData{Version: blend.PoolV2, DRate: big.NewInt(1_000_000_000_000)}
		}
	}
	return out, nil
}

// badDebtRoute: a V2 pool whose instance names a backstop; 2 tokens of d-tokens moved to it, 0.5 covered by a fill, 1 written off,
// 0.5 still on its position; the asset trades at 0.50 two hours ago on volumeUSD.
func badDebtRoute(t *testing.T, volumeUSD string) (map[string]any, *stubBadDebtLending, string) {
	t.Helper()
	return badDebtRouteWith(t, volumeUSD, nil)
}

// badDebtRouteWith is badDebtRoute with the operator's source exclusions.
func badDebtRouteWith(t *testing.T, volumeUSD string, excl []timescale.SourceExclusion) (map[string]any, *stubBadDebtLending, string) {
	t.Helper()
	asset, backstop := mkCStrkey(t, 4), mkCStrkey(t, 9)
	now := time.Now().UTC()
	ev := func(kind, d string, ledger uint32) timescale.LendingBadDebtEvent {
		return timescale.LendingBadDebtEvent{Kind: kind, Asset: asset, DTokens: d, Ledger: ledger, TxHash: liqTxA, Ts: now.Add(-30 * time.Minute)}
	}
	lr := &stubBadDebtLending{stubLendingReader: stubLendingReader{assets: []string{asset}}, events: []timescale.LendingBadDebtEvent{
		ev(timescale.BadDebtKindMoved, "20000000", 101), ev(timescale.BadDebtKindFill, "5000000", 102), ev(timescale.BadDebtKindDefaulted, "10000000", 103),
	}}
	ex := badDebtExplorer{
		stubExplorerReader: &stubExplorerReader{
			poolInstance: &clickhouse.PoolInstance{Backstop: backstop},
			reserves:     []clickhouse.BlendReserveState{{Asset: asset, Data: blend.ReserveData{Version: blend.PoolV2, DRate: big.NewInt(1_000_000_000_000)}}},
		},
		pos: clickhouse.LendingAccountPositions{Readable: true, Borrow: map[string]*big.Int{asset: big.NewInt(5_000_000)}, Ledger: 103},
	}
	pts := []v1.HistoryPoint{{Bucket: now.Add(-2 * time.Hour).Truncate(time.Hour), VWAP: "0.50", VolumeUSD: &volumeUSD, Sources: []string{"soroswap"}}}
	opts := v1.Options{
		Explorer: ex, Lending: lr, History: &stubHistoryReader{points: pts, twapPoints: pts}, VerifiedCurrencies: newTestCatalogue(t),
		Substance: pricingguard.NewSubstanceGate(thinStore{thin: map[string]bool{}}, pricingguard.SubstanceGateOptions{}),
		Cursors:   badDebtCursors{last: 103}, LendingBadDebtOptions: v1.LendingBadDebtOptions{
			LendingWriters: map[string][]v1.TVLWriterCursor{"blend": {{Source: "projector", Sub: "blend"}}},
		},
	}
	if excl != nil {
		opts.Exclusions = pricingguard.NewSourceExclusionGate(exclTable{rows: excl}, pricingguard.SourceExclusionGateOptions{})
	}
	ts := startHTTPTest(t, v1.New(opts).Handler())
	status, body := fetch(t, ts.URL+"/v1/lending/pools/"+liqTestPool+"/bad-debt")
	if status != http.StatusOK {
		t.Fatalf("status %d: %s", status, body)
	}
	data, _ := decodeMap(t, body)["data"].(map[string]any)
	return data, lr, backstop
}

func badDebtReserve(t *testing.T, data map[string]any) map[string]any {
	t.Helper()
	res, _ := data["reserves"].([]any)
	if len(res) != 1 {
		t.Fatalf("reserves = %v, want 1", data["reserves"])
	}
	r, _ := res[0].(map[string]any)
	return r
}

// TestLendingPoolBadDebt_ReconcilesAndValuesAtEvent: the backstop comes from the pool's instance storage, each part is valued at
// its event, outstanding at the current rate and price, and the d-token identity holds.
func TestLendingPoolBadDebt_ReconcilesAndValuesAtEvent(t *testing.T) {
	data, lr, backstop := badDebtRoute(t, "1000")
	if lr.backstop != backstop || data["backstop"] != backstop || data["protocol"] != "blend" {
		t.Fatalf("backstop read %q served %v, want %q", lr.backstop, data["backstop"], backstop)
	}
	r := badDebtReserve(t, data)
	moved, _ := r["moved_to_backstop"].(map[string]any)
	out, _ := r["outstanding"].(map[string]any)
	if moved["d_tokens"] != "20000000" || moved["usd"] != "1.00" || out["usd"] != "0.25" || out["underlying"] != "5000000" {
		t.Errorf("moved %v outstanding %v", moved, out)
	}
	if r["reconciled"] != true || r["residual_d_tokens"] != "0" || data["events_written_through"] != float64(103) {
		t.Errorf("reconciled %v residual %v", r["reconciled"], r["residual_d_tokens"])
	}
	tot, _ := data["totals_usd"].(map[string]any)["covered_by_backstop"].(map[string]any)
	if tot["usd"] != "0.25" || tot["lower_bound"] != false {
		t.Errorf("covered total %v", tot)
	}
}

// TestLendingPoolBadDebt_ThinPriceIsNotValued: the bucket that would price the events traded under the substance floor, so no
// part is valued and the pool total names the reserve instead of serving 0.
func TestLendingPoolBadDebt_ThinPriceIsNotValued(t *testing.T) {
	data, _, _ := badDebtRoute(t, "999.99")
	moved, _ := badDebtReserve(t, data)["moved_to_backstop"].(map[string]any)
	if moved["usd"] != nil || moved["usd_reason"] != "price_thin_at_fill" || moved["d_tokens"] != "20000000" {
		t.Fatalf("moved %v, want d-tokens with usd null (price_thin_at_fill)", moved)
	}
	tot, _ := data["totals_usd"].(map[string]any)["moved_to_backstop"].(map[string]any)
	if tot["usd"] != nil || len(tot["excluded"].([]any)) != 1 {
		t.Errorf("moved total %v", tot)
	}
}

// TestLendingPoolBadDebt_ExcludedSourceDoesNotValueEvent: the bucket that would price the events came from an excluded source,
// so the moved part keeps its d-tokens and is unvalued (price_withheld), never valued from an older bucket.
func TestLendingPoolBadDebt_ExcludedSourceDoesNotValueEvent(t *testing.T) {
	bucket := time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Hour)
	excl := []timescale.SourceExclusion{{ID: 1, Source: "soroswap", From: bucket.Add(-time.Hour), Until: bucket.Add(2 * time.Hour)}}
	data, _, _ := badDebtRouteWith(t, "1000", excl)
	moved, _ := badDebtReserve(t, data)["moved_to_backstop"].(map[string]any)
	if moved["usd"] != nil || moved["usd_reason"] != "price_withheld" || moved["d_tokens"] != "20000000" {
		t.Fatalf("moved %v, want d-tokens with usd null (price_withheld)", moved)
	}
}

func TestLendingPoolBadDebt_UnknownPoolIs404(t *testing.T) {
	unknown := blend.PoolVersionUnknown
	ts := startHTTPTest(t, v1.New(v1.Options{Lending: &stubBadDebtLending{stubLendingReader: stubLendingReader{version: &unknown}}}).Handler())
	if status, body := fetch(t, ts.URL+"/v1/lending/pools/"+liqTestPool+"/bad-debt"); status != http.StatusNotFound {
		t.Fatalf("status %d: %s", status, body)
	}
}

// TestLendingPoolBadDebt_ReadsAssetsTogether: the price series of the assets the backstop owes are read concurrently, and one read
// that panics costs only its own asset, on an uncached page.
func TestLendingPoolBadDebt_ReadsAssetsTogether(t *testing.T) {
	first, other, backstop := mkCStrkey(t, 4), mkCStrkey(t, 5), mkCStrkey(t, 9)
	vol := "1000"
	pts := []v1.HistoryPoint{{Bucket: time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Hour), VWAP: "0.50", VolumeUSD: &vol, Sources: []string{"soroswap"}}}
	rate := blend.ReserveData{Version: blend.PoolV2, DRate: big.NewInt(1_000_000_000_000)}
	ex := badDebtExplorer{
		stubExplorerReader: &stubExplorerReader{
			poolInstance: &clickhouse.PoolInstance{Backstop: backstop},
			reserves:     []clickhouse.BlendReserveState{{Asset: first, Data: rate}, {Asset: other, Data: rate}},
		},
		pos: clickhouse.LendingAccountPositions{Readable: true, Borrow: map[string]*big.Int{first: big.NewInt(5_000_000), other: big.NewInt(5_000_000)}, Ledger: 103},
	}
	for name, tc := range map[string]struct {
		panics map[string]bool
		want   any
	}{
		"both read":       {want: "0.25"},
		"one read panics": {panics: map[string]bool{other: true}},
	} {
		t.Run(name, func(t *testing.T) {
			ts := startHTTPTest(t, v1.New(v1.Options{
				Explorer: ex, Lending: &stubBadDebtLending{stubLendingReader: stubLendingReader{assets: []string{first, other}}},
				VerifiedCurrencies: newTestCatalogue(t), Cursors: badDebtCursors{last: 103},
				History: &liqOverlapReader{
					stubHistoryReader: &stubHistoryReader{points: pts, twapPoints: pts},
					want:              2, panics: tc.panics, seen: map[string]bool{}, all: make(chan struct{}),
				},
			}).Handler())
			resp, err := http.Get(ts.URL + "/v1/lending/pools/" + liqTestPool + "/bad-debt") //nolint:noctx // test server
			if err != nil {
				t.Fatal(err)
			}
			body, err := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if err != nil || resp.StatusCode != http.StatusOK {
				t.Fatalf("status %d err %v: %s", resp.StatusCode, err, body)
			}
			if cc := resp.Header.Get("Cache-Control"); (cc == "no-store") != (tc.panics != nil) {
				t.Errorf("Cache-Control = %q, want no-store only when a read failed", cc)
			}
			usd := map[string]any{}
			for _, r := range decodeMap(t, body)["data"].(map[string]any)["reserves"].([]any) {
				res, _ := r.(map[string]any)
				out, _ := res["outstanding"].(map[string]any)
				usd[res["asset"].(string)] = out["usd"]
			}
			if usd[first] != "0.25" || usd[other] != tc.want {
				t.Errorf("outstanding usd %v, want %s 0.25 and %s %v", usd, first, other, tc.want)
			}
		})
	}
}

// badDebtPerAssetRates serves each asset its own d_rate at every event's transaction.
type badDebtPerAssetRates struct {
	badDebtExplorer
	rates map[string]int64
}

func (e badDebtPerAssetRates) LendingReservesAtTxs(_ context.Context, _, _ string, assets []string, txs []clickhouse.LendingTxRef) (map[clickhouse.LendingTxReserve]blend.ReserveData, error) {
	out := map[clickhouse.LendingTxReserve]blend.ReserveData{}
	for _, tx := range txs {
		for _, a := range assets {
			out[clickhouse.LendingTxReserve{LendingTxRef: tx, Asset: a}] = blend.ReserveData{Version: blend.PoolV2, DRate: big.NewInt(e.rates[a])}
		}
	}
	return out, nil
}

// TestLendingPoolBadDebt_ManyAssetsKeepTheirOwnMarks: with more reserves than are read at once, every part is valued at its own
// asset's rate and at the price of its own event's hour, and a thin asset costs only itself.
func TestLendingPoolBadDebt_ManyAssetsKeepTheirOwnMarks(t *testing.T) {
	const n, thin = 6, 6
	now, vol := time.Now().UTC(), "1000"
	var assets []string
	var events []timescale.LendingBadDebtEvent
	var reserves []clickhouse.BlendReserveState
	pts, rates, owed, index := map[string][]v1.HistoryPoint{}, map[string]int64{}, map[string]*big.Int{}, map[string]int{}
	for i := 1; i <= n; i++ {
		a := mkCStrkey(t, byte(20+i))
		point := func(age time.Duration, price string) v1.HistoryPoint {
			return v1.HistoryPoint{Bucket: now.Add(-age).Truncate(time.Hour), VWAP: price, VolumeUSD: &vol, Sources: []string{"soroswap"}}
		}
		assets, index[a] = append(assets, a), i
		pts[a] = []v1.HistoryPoint{point(28*time.Hour, fmt.Sprintf("0.0%d", i)), point(2*time.Hour, fmt.Sprintf("0.%d0", i))}
		rates[a], owed[a] = int64(1_000_000_000_000+i*100_000_000_000), big.NewInt(1_000_000_000)
		reserves = append(reserves, clickhouse.BlendReserveState{Asset: a, Data: blend.ReserveData{Version: blend.PoolV2, DRate: big.NewInt(rates[a])}})
		events = append(events,
			timescale.LendingBadDebtEvent{Kind: timescale.BadDebtKindMoved, Asset: a, DTokens: "1000000000", Ledger: 101, TxHash: liqTxA, Ts: now.Add(-26 * time.Hour)},
			timescale.LendingBadDebtEvent{Kind: timescale.BadDebtKindDefaulted, Asset: a, DTokens: "1000000000", Ledger: 103, TxHash: liqTxA, Ts: now.Add(-30 * time.Minute)})
	}
	thinAsset := assets[thin-1]
	ts := startHTTPTest(t, v1.New(v1.Options{
		Explorer: badDebtPerAssetRates{badDebtExplorer{
			stubExplorerReader: &stubExplorerReader{poolInstance: &clickhouse.PoolInstance{Backstop: mkCStrkey(t, 9)}, reserves: reserves},
			pos:                clickhouse.LendingAccountPositions{Readable: true, Borrow: owed, Ledger: 103},
		}, rates},
		Lending: &stubBadDebtLending{stubLendingReader: stubLendingReader{assets: assets}, events: events}, VerifiedCurrencies: newTestCatalogue(t),
		History:   liqPerAssetReader{&stubHistoryReader{}, pts, nil},
		Substance: pricingguard.NewSubstanceGate(thinStore{thin: map[string]bool{thinAsset: true}}, pricingguard.SubstanceGateOptions{}),
		Cursors:   badDebtCursors{last: 103},
	}).Handler())
	status, body := fetch(t, ts.URL+"/v1/lending/pools/"+liqTestPool+"/bad-debt")
	if status != http.StatusOK {
		t.Fatalf("status %d: %s", status, body)
	}
	data := decodeMap(t, body)["data"].(map[string]any)
	got := data["reserves"].([]any)
	if len(got) != n {
		t.Fatalf("%d reserves, want %d", len(got), n)
	}
	for _, r := range got {
		res := r.(map[string]any)
		i := index[res["asset"].(string)]
		// 100 d-tokens at d_rate 1.i, at 0.0i the day before and 0.i0 since.
		cents := 100*i + 10*i*i
		for part, want := range map[string]any{
			"moved_to_backstop": fmt.Sprintf("%d.%02d", cents/100, cents%100), "socialised_to_suppliers": fmt.Sprintf("%d.00", cents/10), "outstanding": fmt.Sprintf("%d.00", cents/10),
		} {
			p, ok := res[part].(map[string]any)
			if i == thin {
				want = nil
			}
			if !ok || p["usd"] != want || p["underlying"] != fmt.Sprintf("%d", 1_000_000_000+i*100_000_000) {
				t.Errorf("asset %d %s = %v, want usd %v at d_rate 1.%d", i, part, res[part], want, i)
			}
		}
	}
	totals := data["totals_usd"].(map[string]any)
	for part, want := range map[string]string{"moved_to_backstop": "20.50", "socialised_to_suppliers": "205.00", "outstanding": "205.00"} {
		if tot, _ := totals[part].(map[string]any); tot["usd"] != want || tot["lower_bound"] != true || len(tot["excluded"].([]any)) != 1 {
			t.Errorf("total %s = %v, want %s without the thin asset", part, tot, want)
		}
	}
}
