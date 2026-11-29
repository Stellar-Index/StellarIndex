//go:build integration

package integration_test

import (
	"context"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/canonical"
	"github.com/Stellar-Index/StellarIndex/internal/sources/blend"
	"github.com/Stellar-Index/StellarIndex/internal/storage/timescale"
)

// TestBlendEmitterDroppedTo_OnlyTheDropsOwnEntry: the mainnet drop at 57,467,292 listed two addresses then the V2
// backstop itself, last, for its backfill. Only that last entry counts as the backstop's drop; an address listed
// before it, and one never dropped to, do not.
func TestBlendEmitterDroppedTo_OnlyTheDropsOwnEntry(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	dsn := startTimescale(t, ctx)
	applyMigrations(t, dsn)
	store := openVerdictStore(t, ctx, dsn)

	const (
		emitter  = "CCOQM6S7ICIUWA225O5PSJWUBEMXGFSSW2PQFO6FP4DQEKMS5DASRGRR" // blend_emitter.MainnetEmitter
		listed   = "CBBUMX75GDGWZDD5D4ADYESUXZVC4CJ6M65LTUNIEUE3NAY2AHQUDDUN"
		v2       = blend.MainnetBackstop
		v21      = blend.MainnetBackstopV21
		blnd1M   = 10_000_000_000_000
		v2Credit = 47_092_690_000_000
	)
	amount := func(n int64) canonical.Amount { return canonical.NewAmount(big.NewInt(n)) }
	if err := store.InsertBlendEmitterDrop(ctx, timescale.BlendEmitterDropEvent{
		ContractID: emitter, Ledger: 57_467_292, LedgerCloseTime: time.Date(2025, 6, 9, 14, 0, 0, 0, time.UTC),
		TxHash: strings.Repeat("fc", 32),
		Recipients: []timescale.BlendEmitterRecipient{
			{Address: listed, Amount: amount(blnd1M)}, {Address: v2, Amount: amount(v2Credit)},
		},
	}); err != nil {
		t.Fatalf("InsertBlendEmitterDrop: %v", err)
	}
	for addr, want := range map[string]bool{v2: true, listed: false, v21: false} {
		got, err := store.BlendEmitterDroppedTo(ctx, addr)
		if err != nil {
			t.Fatalf("BlendEmitterDroppedTo(%s): %v", addr, err)
		}
		if got != want {
			t.Errorf("BlendEmitterDroppedTo(%s) = %v, want %v", addr, got, want)
		}
	}
}
