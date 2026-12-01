package decimalsguard

import (
	"context"
	"errors"
	"math/big"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/Stellar-Index/StellarIndex/internal/obs"
	"github.com/Stellar-Index/StellarIndex/internal/storage/timescale"
)

func TestIsMaterial(t *testing.T) {
	floor := big.NewRat(1000, 1)
	cases := []struct {
		name     string
		usd      string
		unpriced bool
		floor    *big.Rat
		want     bool
	}{
		{"dust", "2.00000000", false, floor, false},
		{"just below", "999.99999999", false, floor, false},
		{"at the floor", "1000", false, floor, true},
		{"above", "1000.00000001", false, floor, true},
		{"unpriced trade below the floor", "2", true, floor, true},
		{"nothing valued, unpriced trade", "0", true, floor, true},
		{"unparseable volume", "NaN", false, floor, true},
		{"no trading, zero floor", "0", false, new(big.Rat), false},
		{"any valued trade, zero floor", "0.00000001", false, new(big.Rat), true},
		{"nil floor is zero", "0.5", false, nil, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsMaterial(tc.usd, tc.unpriced, tc.floor); got != tc.want {
				t.Errorf("IsMaterial(%q, %v, %v) = %v, want %v", tc.usd, tc.unpriced, tc.floor, got, tc.want)
			}
		})
	}
}

type volumeRead struct {
	usd      string
	unpriced bool
	err      error
}

type fakeVolume struct{ by map[string]volumeRead }

func (f *fakeVolume) SorobanVolume24hUSDForAsset(_ context.Context, asset string) (string, bool, error) {
	r := f.by[asset]
	return r.usd, r.unpriced, r.err
}

// exported reports whether vec currently holds a series for asset, without creating one.
func exported(t *testing.T, vec *prometheus.GaugeVec, asset string) bool {
	t.Helper()
	reg := prometheus.NewRegistry()
	reg.MustRegister(vec)
	families, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range families {
		for _, m := range f.GetMetric() {
			for _, l := range m.GetLabel() {
				if l.GetName() == "asset" && l.GetValue() == asset {
					return true
				}
			}
		}
	}
	return false
}

// TestMaterialSeries_FollowsTrailingVolume: an unresolved asset is always counted, but carries the material series (the alert's
// signal) only while its trailing trading reaches the floor or cannot be valued, and loses both once its decimals are read.
func TestMaterialSeries_FollowsTrailingVolume(t *testing.T) {
	const asset = "mat-new-token"
	reader := &fakeReader{refs: []timescale.SorobanDEXTradeRef{{Source: "soroswap", Asset: asset}}}
	resolver := &fakeResolver{decimals: map[string]uint32{}}
	volume := &fakeVolume{by: map[string]volumeRead{asset: {usd: "2.00000000"}}}
	g := New(reader, resolver, Options{Window: time.Minute, Volume: volume, MaterialVolumeUSD: big.NewRat(1000, 1)})
	sweep := func() {
		t.Helper()
		if err := g.Sweep(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	steps := []struct {
		name         string
		read         volumeRead
		wantMaterial bool
	}{
		{"dust is counted but immaterial", volumeRead{usd: "2.00000000"}, false},
		{"reaching the floor makes it material", volumeRead{usd: "1000"}, true},
		{"a failed read keeps the last verdict", volumeRead{err: errors.New("pg down")}, true},
		{"falling below the floor clears it", volumeRead{usd: "10"}, false},
		{"a failed read keeps an immaterial verdict", volumeRead{err: errors.New("pg down")}, false},
		{"an unvalued trade is material", volumeRead{usd: "10", unpriced: true}, true},
	}
	for _, s := range steps {
		volume.by[asset] = s.read
		sweep()
		if !exported(t, obs.DecimalsGuardUnresolvedAsset, asset) {
			t.Fatalf("%s: unresolved_asset series missing", s.name)
		}
		if got := exported(t, obs.DecimalsGuardUnresolvedAssetMaterial, asset); got != s.wantMaterial {
			t.Fatalf("%s: material series = %v, want %v", s.name, got, s.wantMaterial)
		}
	}

	resolver.decimals[asset] = 7
	sweep()
	if exported(t, obs.DecimalsGuardUnresolvedAsset, asset) || exported(t, obs.DecimalsGuardUnresolvedAssetMaterial, asset) {
		t.Error("a resolved asset still exports a series")
	}
}

// TestMaterialSeries_FailsTowardsAlerting: an asset whose volume was never read, or a guard with no volume reader, is material.
func TestMaterialSeries_FailsTowardsAlerting(t *testing.T) {
	cases := []struct {
		name   string
		asset  string
		volume VolumeReader
	}{
		{"first read fails", "mat-unread", &fakeVolume{by: map[string]volumeRead{"mat-unread": {err: errors.New("timeout")}}}},
		{"no volume reader", "mat-no-reader", nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reader := &fakeReader{refs: []timescale.SorobanDEXTradeRef{{Source: "aquarius", Asset: tc.asset}}}
			g := New(reader, &fakeResolver{decimals: map[string]uint32{}}, Options{Window: time.Minute, Volume: tc.volume})
			if err := g.Sweep(context.Background()); err != nil {
				t.Fatal(err)
			}
			if !exported(t, obs.DecimalsGuardUnresolvedAssetMaterial, tc.asset) {
				t.Error("material series missing")
			}
		})
	}
}

// TestMaterialSeries_SeededAssetLeaves: hand-seeding removes the material series with the unresolved one.
func TestMaterialSeries_SeededAssetLeaves(t *testing.T) {
	const asset = "mat-seeded-18dp"
	reader := &fakeReader{refs: []timescale.SorobanDEXTradeRef{{Source: "phoenix", Asset: asset}}}
	store := newFakeStore()
	volume := &fakeVolume{by: map[string]volumeRead{asset: {usd: "5000"}}}
	g := New(reader, &fakeResolver{decimals: map[string]uint32{}}, Options{Window: time.Minute, Writer: store, Volume: volume})

	g.tick(context.Background(), "periodic")
	if !exported(t, obs.DecimalsGuardUnresolvedAssetMaterial, asset) {
		t.Fatal("material series missing before the seed")
	}
	store.rows[asset] = timescale.NonstandardDecimalsAsset{Asset: asset, Decimals: 18}
	g.tick(context.Background(), "periodic")
	if exported(t, obs.DecimalsGuardUnresolvedAssetMaterial, asset) {
		t.Error("material series still exported once the asset is seeded")
	}
}
