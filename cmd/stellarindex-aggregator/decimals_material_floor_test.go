package main

import (
	"math/big"
	"testing"

	"github.com/Stellar-Index/StellarIndex/internal/pricingguard"
)

// TestDecimalsMaterialFloor: the guard tickets at the serve floor, and at any valued trade when the floor no longer bounds what is served
// (gate off) or measures over a window the guard's 24h read cannot see.
func TestDecimalsMaterialFloor(t *testing.T) {
	gate := func(minUSD float64, windowHours int) *pricingguard.SubstanceGate {
		return pricingguard.NewSubstanceGate(nil, pricingguard.SubstanceGateOptions{
			Policy: pricingguard.SubstancePolicyFromValues(minUSD, 0, 0, windowHours),
		})
	}
	cases := []struct {
		name string
		gate *pricingguard.SubstanceGate
		want *big.Rat
	}{
		{"gate off", nil, new(big.Rat)},
		{"default floor", gate(0, 0), big.NewRat(pricingguard.DefaultSubstanceMinVolumeUSD, 1)},
		{"configured floor", gate(250, 24), big.NewRat(250, 1)},
		{"shorter window keeps the floor", gate(250, 6), big.NewRat(250, 1)},
		{"longer window drops to any trade", gate(250, 48), new(big.Rat)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := decimalsMaterialFloor(tc.gate); got.Cmp(tc.want) != 0 {
				t.Errorf("floor = %s, want %s", got.RatString(), tc.want.RatString())
			}
		})
	}
}
