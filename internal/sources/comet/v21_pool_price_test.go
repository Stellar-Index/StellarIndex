package comet

import (
	"math/big"
	"testing"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/aggregate"
	"github.com/Stellar-Index/StellarIndex/internal/canonical"
	"github.com/Stellar-Index/StellarIndex/internal/events"
	"github.com/Stellar-Index/StellarIndex/internal/pricingguard"
)

// The BLND and USDC SACs on mainnet (BLND:GDJEHTBE…, USDC:GA5ZSEJY…), the two tokens of both Blend Comet pools.
const (
	blndSACv21 = "CD25MNVTZDL4Y3XBCPCJXGXATV5WUHHOWMYFF4YBEGU5FCPGMYTVG5JY"
	usdcSACv21 = "CCW67TSZV3SSS2HXMBQ5JFGCKJNXKZM7UQUWUZPUTHXSTZLEO7SJMI75"
)

func blndSwap(t *testing.T, d *Decoder, pool string, blnd, usdc int64) canonical.Trade {
	t.Helper()
	ev := events.Event{
		Topic:          []string{TopicSymbolPool, TopicSymbolSwap},
		Value:          encodeSwapBody(t, accountStrkeyFromSeed(t, 0x10), blndSACv21, usdcSACv21, big.NewInt(blnd), big.NewInt(usdc)),
		ContractID:     pool,
		Ledger:         65_700_000,
		TxHash:         "v21",
		LedgerClosedAt: "2026-11-27T12:00:00Z",
	}
	if !d.Matches(ev) {
		t.Fatalf("%s swap rejected by the gate", pool)
	}
	out, err := d.Decode(ev)
	if err != nil || len(out) != 1 {
		t.Fatalf("%s Decode = %v, %v", pool, out, err)
	}
	return out[0].(TradeEvent).Trade
}

// TestV21Pool_TradesJoinBLNDPriceByAssetIdentity pins what gating the v2.1 LP pool does to BLND's price: its swaps decode
// to the same (BLND SAC, USDC SAC) pair and source as the drained pool's, so the VWAP volume-weights both with no
// per-pool special case. A window holding only the live pool's trades is priced by it alone (the dead pool's last trade
// outside the window counts for nothing), and its thin volume still fails the substance floor.
func TestV21Pool_TradesJoinBLNDPriceByAssetIdentity(t *testing.T) {
	d := NewDecoder()
	// 1,000 BLND for 4 USDC on the drained pool; 2,000 BLND for 7.8 USDC on the v2.1 pool (7 decimals each).
	old := blndSwap(t, d, MainnetBackstopPool, 10_000_000_000, 40_000_000)
	live := blndSwap(t, d, MainnetBlendV21Pool, 20_000_000_000, 78_000_000)
	if old.Pair.String() != live.Pair.String() || old.Source != live.Source || live.Source != SourceName {
		t.Fatalf("pairs %s/%s sources %s/%s: the two pools must aggregate as one market", old.Pair, live.Pair, old.Source, live.Source)
	}
	seven := func(string) int { return 7 }
	both, err := aggregate.VWAP(aggregate.NormalizeAmountScale([]canonical.Trade{old, live}, seven))
	if err != nil {
		t.Fatal(err)
	}
	// (4 + 7.8) USDC / 3,000 BLND = 11.8/3000 = 59/15000.
	if want := big.NewRat(59, 15_000); both.Cmp(want) != 0 {
		t.Errorf("VWAP over both pools = %s, want %s", both.FloatString(9), want.FloatString(9))
	}
	alone, err := aggregate.VWAP(aggregate.NormalizeAmountScale([]canonical.Trade{live}, seven))
	if err != nil {
		t.Fatal(err)
	}
	if want := big.NewRat(39, 10_000); alone.Cmp(want) != 0 { // 7.8 / 2,000 = 0.0039
		t.Errorf("VWAP over the live pool alone = %s, want %s", alone.FloatString(9), want.FloatString(9))
	}
	// Enough buckets and span but $11.80 of volume fails the default $1,000 floor: the pair stays thin, display-only.
	policy := pricingguard.SubstancePolicy{
		MinVolumeUSD: big.NewRat(pricingguard.DefaultSubstanceMinVolumeUSD, 1), MinBuckets: pricingguard.DefaultSubstanceMinBuckets,
		MinSpan: pricingguard.DefaultSubstanceMinSpan, Window: pricingguard.DefaultSubstanceWindow,
	}
	span := int64(pricingguard.DefaultSubstanceMinSpan / time.Second)
	if f := pricingguard.FailedFloor(big.NewRat(118, 10), 20, 20, span, policy); f != pricingguard.FloorVolume {
		t.Errorf("a $11.80 BLND/USDC market failed floor %v, want the volume floor", f)
	}
}
