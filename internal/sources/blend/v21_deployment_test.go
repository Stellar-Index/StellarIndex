package blend

import (
	"slices"
	"testing"

	"github.com/Stellar-Index/StellarIndex/internal/events"
)

// The trial stack's factory: the same v2.0.0 factory WASM, a backstop no public source names, and a pool that carries the
// v2.1 pool's own name ("Fixed v2.1"). Identity is the factory contract, never the name.
const trialFactoryV21 = "CB3JTV6GZOVSZQPT5J6KAX5VTFXBD26CAGP7Y7XNDSWYAETMJ2FFYPHH"

// TestV21Factory_RegistersItsPoolAsV2 pins that a `deploy` from the v2.1 factory admits its pool and that the pool decodes
// as a V2 pool (12-decimal rates): an unknown version would leave its reserves undecoded.
func TestV21Factory_RegistersItsPoolAsV2(t *testing.T) {
	if !slices.Contains(MainnetPoolFactories, MainnetPoolFactoryV21) {
		t.Fatalf("MainnetPoolFactories = %v, want the v2.1 factory", MainnetPoolFactories)
	}
	d := NewDecoder()
	supply := events.Event{Topic: []string{TopicSymbolSupply}, ContractID: MainnetPoolV21Fixed}
	if d.Matches(supply) {
		t.Fatal("v2.1 pool matched before its deploy")
	}
	dep := makeDeployEventFrom(t, MainnetPoolFactoryV21, MainnetPoolV21Fixed)
	dep.Ledger = 64_698_892
	if !d.Matches(dep) {
		t.Fatal("deploy from the v2.1 factory did not match")
	}
	if _, err := d.Decode(dep); err != nil {
		t.Fatalf("Decode(v2.1 deploy): %v", err)
	}
	if !d.Matches(supply) {
		t.Fatal("v2.1 pool not registered after its factory's deploy")
	}
	if got := PoolVersionForFactory(MainnetPoolFactoryV21); got != PoolV2 {
		t.Errorf("PoolVersionForFactory(v2.1) = %d, want PoolV2", got)
	}
	if got := PoolVersionForFactory(MainnetPoolFactory); got != PoolV2 {
		t.Errorf("PoolVersionForFactory(V2) = %d, want PoolV2", got)
	}
}

// TestV21Factory_TrialFactoryRejected pins that the same-named trial pool from another v2.0.0 factory is not admitted.
func TestV21Factory_TrialFactoryRejected(t *testing.T) {
	const trialPool = "CDW2364CUT25C76NTSUN32CD32LYCBW5Q6EDK232WRLCS6XJPZKSN4GL"
	d := NewDecoder()
	if d.Matches(makeDeployEventFrom(t, trialFactoryV21, trialPool)) {
		t.Fatal("deploy from the trial factory matched")
	}
	if d.Matches(events.Event{Topic: []string{TopicSymbolSupply}, ContractID: trialPool}) {
		t.Fatal("trial pool matched")
	}
	if got := PoolVersionForFactory(trialFactoryV21); got != PoolVersionUnknown {
		t.Errorf("PoolVersionForFactory(trial) = %d, want unknown", got)
	}
}
