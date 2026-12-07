package aquarius

import (
	"testing"
)

const (
	poolUpgradeWasmHashA        = "ba2e2579b70bb3bf1df0ce47908b4c490bb17a926d3836fd5fc033e598b556b5"
	poolUpgradeWasmHashB        = "616d95d8dd8ffde2d9697c930fac25dee9a06aff52dfad1c9411c682c41693ea"
	poolUpgradeWasmHashCL       = "ea1bcc8e68fded8838af05c9cac5de109f2cce30a318b706521855ca3bf3b17a"
	routerSecondUpgradeWasmHash = "b369fb31aea78d4bae7678405b1b46fe6349ea1b9997cf643fb23ffe72865442"
)

// The three trades are the legs of one routed swap, so each leg's bought amount is the next leg's sold amount. Expected
// values are hand-decoded from the raw XDR (i128 = type 0x0a, hi then lo), not read back from the decoder.
func TestPoolUpgradeFixtures_trade(t *testing.T) {
	cases := []struct {
		hash, file, pool string
		sold, bought     string
	}{
		{poolUpgradeWasmHashCL, "trade_65861200_35bafb08ab95_3.json", "CB3ZWHICKIYJOSQ7W2GFN2U2CVSGTFBQ6GCDVGQ354BQYJCKX6L22CNH", "215037558838", "42481812"},
		{poolUpgradeWasmHashB, "trade_65861200_35bafb08ab95_9.json", "CDMH535JSD224YXPET3B4SJOLXTQQ24GRSCWACGYBKSH2DKFJYWI7SUW", "42481812", "42433067"},
		{poolUpgradeWasmHashA, "trade_65861200_35bafb08ab95_14.json", "CA6PUJLBYKZKUEKLZJMKBZLEKP2OTHANDEOWSFF44FTSYLKQPIICCJBE", "42433067", "352755814"},
	}
	d := NewDecoder()
	for _, c := range cases {
		t.Run(c.file, func(t *testing.T) {
			fx, e, _ := loadHashFixture(t, c.hash, c.file)
			if fx.ContractID != c.pool {
				t.Fatalf("fixture emitter = %s", fx.ContractID)
			}
			tr, ok := decodeOne(t, d, e).(TradeEvent)
			if !ok {
				t.Fatal("trade did not decode to a TradeEvent")
			}
			if got := tr.Trade.BaseAmount.String(); got != c.sold {
				t.Errorf("sold = %s, want %s", got, c.sold)
			}
			if got := tr.Trade.QuoteAmount.String(); got != c.bought {
				t.Errorf("bought = %s, want %s", got, c.bought)
			}
			if tr.Trade.Taker != MainnetRouter {
				t.Errorf("taker = %s, want the router", tr.Trade.Taker)
			}
		})
	}
}

// The upgraded pools emit the gauges-claim switch under a new topic; it lands as the existing kind.
func TestPoolUpgradeFixtures_rewardsGaugeKillClaim(t *testing.T) {
	_, e, _ := loadHashFixture(t, poolUpgradeWasmHashCL, "rewards_gauge_kill_claim_65860283_6cd5d9ef2b7b_7.json")
	d := NewDecoder()
	if !d.Matches(e) {
		t.Fatal("rewards_gauge_kill_claim from a registered pool is not matched")
	}
	ke, ok := decodeOne(t, d, e).(KillEvent)
	if !ok {
		t.Fatal("rewards_gauge_kill_claim did not decode to a KillEvent")
	}
	if ke.Action != EventKillGaugesClaim || ke.Ledger != 65860283 || ke.EventIndex != 7 {
		t.Errorf("KillEvent = %+v, want action %s at 65860283/7", ke, EventKillGaugesClaim)
	}
}

// config_rewards on the second router build: pool = body[0] address, tps = body[1] u128, expires = body[2] u64.
func TestRouterSecondUpgradeFixture_configRewards(t *testing.T) {
	fx, e, closedAt := loadHashFixture(t, routerSecondUpgradeWasmHash, "config_rewards_65865781_f67beb478763_1.json")
	if fx.ContractID != MainnetRouter {
		t.Fatalf("fixture emitter = %s", fx.ContractID)
	}
	if !NewDecoder().Matches(e) {
		t.Fatal("router config_rewards not matched by the gate")
	}
	rv, err := decodeRewardsEvent(&e, EventConfigRewards, closedAt)
	if err != nil {
		t.Fatal(err)
	}
	if rv.Amount == nil || rv.Amount.String() != "3881027" {
		t.Errorf("amount = %v, want 3881027", rv.Amount)
	}
	if got := rv.Attributes["expires_at"]; got != uint64(1796660118) {
		t.Errorf("expires_at = %v, want 1796660118", got)
	}
	if got := rv.Attributes["pool"]; got != "CAAJYIESEIKI7KZV67MBSXPCRGKH5WY354WUS55H4UNBD35OSKYPZA7Q" {
		t.Errorf("pool = %v", got)
	}
}
