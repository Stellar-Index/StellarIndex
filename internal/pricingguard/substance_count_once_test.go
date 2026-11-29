package pricingguard

import (
	"context"
	"errors"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"

	"github.com/Stellar-Index/StellarIndex/internal/canonical"
	"github.com/Stellar-Index/StellarIndex/internal/obs"
	"github.com/Stellar-Index/StellarIndex/internal/storage/timescale"
)

// withheldFor sums every obs.PriceServeSubstanceWithheldTotal series
// carrying surface=surface, whatever its other labels.
func withheldFor(t *testing.T, surface string) float64 {
	t.Helper()
	ch := make(chan prometheus.Metric, 64)
	go func() {
		obs.PriceServeSubstanceWithheldTotal.Collect(ch)
		close(ch)
	}()
	var sum float64
	for m := range ch {
		var pb dto.Metric
		if err := m.Write(&pb); err != nil {
			t.Fatal(err)
		}
		for _, l := range pb.GetLabel() {
			if l.GetName() == "surface" && l.GetValue() == surface {
				sum += pb.GetCounter().GetValue()
			}
		}
	}
	return sum
}

// TestAssetSubstanceVerdict_CountsTheAssetOnce pins that the listing asks one question per asset (probing XLM,
// fiat:USD and each declared peg), so the withheld counter must count the asset once, not once per refused probe.
func TestAssetSubstanceVerdict_CountsTheAssetOnce(t *testing.T) {
	const surface = "count_once_test"
	asset := mustAsset(t, "THIN-GCQTGZQQ5G4PTM2GL7CDIFKUBIPEC52BROAQIAPW53XBRJVN6ZJVTG6V")
	peg := mustAsset(t, "USDX-GBNZILSTVQZ4R7IKQDGHYGY2QXL5QOFJYQMXPKWRRM5PAV7Y4M67AQUA")
	gate := NewSubstanceGate(&fakeSubstanceReader{byPair: map[string]timescale.MarketSubstance{}},
		SubstanceGateOptions{Policy: testPolicy()})

	before := withheldFor(t, surface)
	allowed, measured := AssetSubstanceVerdict(context.Background(), gate, asset, []canonical.Asset{peg}, surface)
	if allowed || !measured {
		t.Fatalf("AssetSubstanceVerdict = (%v, %v), want (false, true): no quote has a market", allowed, measured)
	}
	if got := withheldFor(t, surface) - before; got != 1 {
		t.Errorf("one withheld asset counted %v times, want 1 (three quotes were probed)", got)
	}
}

// TestAssetSubstanceVerdict_AllowedAssetIsNotCounted: an asset refused
// on its XLM quote but cleared on fiat:USD is SERVED, so it must not
// show up as withheld at all.
func TestAssetSubstanceVerdict_AllowedAssetIsNotCounted(t *testing.T) {
	const surface = "count_allowed_test"
	asset := mustAsset(t, "DEEP-GCQTGZQQ5G4PTM2GL7CDIFKUBIPEC52BROAQIAPW53XBRJVN6ZJVTG6V")
	deep := timescale.MarketSubstance{VolumeUSD: "5000", Buckets: 500, SpanSeconds: 20 * 3600}
	pair, err := canonical.NewPair(asset, fiatUSD)
	if err != nil {
		t.Fatal(err)
	}
	gate := NewSubstanceGate(&fakeSubstanceReader{byPair: map[string]timescale.MarketSubstance{pair.String(): deep}},
		SubstanceGateOptions{Policy: testPolicy()})

	before := withheldFor(t, surface)
	allowed, _ := AssetSubstanceVerdict(context.Background(), gate, asset, nil, surface)
	if !allowed {
		t.Fatal("asset with a deep fiat:USD market was withheld")
	}
	if got := withheldFor(t, surface) - before; got != 0 {
		t.Errorf("a served asset was counted %v times as withheld, want 0", got)
	}
}

// TestAssetSubstanceVerdict_XLMSACIsXLM: the XLM SAC is XLM in another spelling, so with no book measurable at all it is out of
// scope as native is, on every asset verdict, and reads nothing; a SAC of any other asset is still judged.
func TestAssetSubstanceVerdict_XLMSACIsXLM(t *testing.T) {
	xlmSAC := mustAsset(t, "CAS3J7GYLGXMF6TDJBBYYSE3HQ6BBSMLNUQ34T6TZMYMW2EVH34XOWMA")
	other := mustAsset(t, "CA3D5KRYM6CB7OWQ6TWYRR3Z4T7GNZLKERYNZGGA5SOAOPIFY6YQGAXE")
	store := &fakeSubstanceReader{err: errors.New("down")}
	gate := NewSubstanceGate(store, SubstanceGateOptions{Policy: testPolicy()})
	ctx := context.Background()
	if allowed, measured := AssetSubstanceVerdict(ctx, gate, xlmSAC, nil, "xlm_sac_test"); !allowed || !measured {
		t.Errorf("AssetSubstanceVerdict(XLM SAC) = (%v, %v), want (true, true)", allowed, measured)
	}
	if allowed, measured, _ := AssetSubstanceVerdictThinServed(ctx, gate, xlmSAC, nil, "xlm_sac_test"); !allowed || !measured {
		t.Errorf("AssetSubstanceVerdictThinServed(XLM SAC) = (%v, %v), want (true, true)", allowed, measured)
	}
	if store.calls != 0 {
		t.Errorf("XLM SAC verdicts read the store %d times, want 0", store.calls)
	}
	if allowed, _ := AssetSubstanceVerdict(ctx, gate, other, nil, "xlm_sac_test"); allowed {
		t.Error("another Soroban token with no measurable book was allowed")
	}
}

// TestAssetSubstanceBook_NamesTheFurthestBook: a refusal names the backing quote whose market got furthest through the floors,
// and is not counted (the caller judges that book once at its chokepoint).
func TestAssetSubstanceBook_NamesTheFurthestBook(t *testing.T) {
	const surface = "book_test"
	asset := mustAsset(t, "THIN-GCQTGZQQ5G4PTM2GL7CDIFKUBIPEC52BROAQIAPW53XBRJVN6ZJVTG6V")
	peg := mustAsset(t, "USDX-GBNZILSTVQZ4R7IKQDGHYGY2QXL5QOFJYQMXPKWRRM5PAV7Y4M67AQUA")
	pair, err := canonical.NewPair(asset, peg)
	if err != nil {
		t.Fatal(err)
	}
	gate := NewSubstanceGate(&fakeSubstanceReader{byPair: map[string]timescale.MarketSubstance{
		pair.String(): {VolumeUSD: "10", Buckets: 30, ValuedBuckets: 30, SpanSeconds: 7 * 3600},
	}}, SubstanceGateOptions{Policy: testPolicy()})
	before := withheldFor(t, surface)
	allowed, measured, book := AssetSubstanceBook(context.Background(), gate, asset, []canonical.Asset{peg}, surface)
	if allowed || !measured || !book.Equal(peg) {
		t.Errorf("AssetSubstanceBook = (%v, %v, %v), want (false, true, %v)", allowed, measured, book, peg)
	}
	if got := withheldFor(t, surface) - before; got != 0 {
		t.Errorf("refusal counted %v times, want 0", got)
	}
}
