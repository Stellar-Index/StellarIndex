package v1

import (
	"context"
	"testing"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/sources/blend"
	"github.com/Stellar-Index/StellarIndex/internal/storage/clickhouse"
)

// backfillExplorer serves one pool's emission storage with its backstop's Backfill flag.
type backfillExplorer struct {
	ExplorerReader
	st clickhouse.LendingEmissionsState
}

func (e backfillExplorer) LendingEmissions(context.Context, string, bool) (clickhouse.LendingEmissionsState, error) {
	return e.st, nil
}

func boolRef(b bool) *bool { return &b }

// TestRateYield_UnfundedCreditIsNotYield pins that a pool whose backstop is in backfill (the v2.1 backstop's Backfill =
// true), or whose flag is unread, serves the price-free token rate but no emissions APR, names why, and leaves the net a
// lower bound of the realised rate alone; a backstop out of backfill (V2's Backfill = false) is valued as before.
func TestRateYield_UnfundedCreditIsNotYield(t *testing.T) {
	for _, tc := range []struct {
		name     string
		backstop string
		backfill *bool
		want     string
	}{
		{"v2.1 in backfill", blend.MainnetBackstopV21, boolRef(true), emissionUnfundedCredit},
		{"flag unread", blend.MainnetBackstopV21, nil, emissionBackfillUnread},
		{"V2 out of backfill", blend.MainnetBackstop, boolRef(false), ""},
	} {
		s := &Server{Explorer: backfillExplorer{st: clickhouse.LendingEmissionsState{
			Instance: &clickhouse.PoolInstance{Backstop: tc.backstop}, ReserveList: []string{yieldAsset}, BackstopBackfill: tc.backfill,
		}}}
		pr := ratePoolRead{ratePool: ratePool{protocol: blend.SourceName, pool: blend.MainnetPoolV21Fixed}, res: poolReserves{version: blend.PoolV2}}
		var read rateYieldInputs
		s.readYieldEmissions(context.Background(), pr, time.Now(), &read)
		funding := read.price.reason == emissionUnfundedCredit || read.price.reason == emissionBackfillUnread
		if read.emisReason != "" || (tc.want != "" && read.price.reason != tc.want) || (tc.want == "" && funding) {
			t.Fatalf("%s: emisReason %q price reason %q, want price reason %q", tc.name, read.emisReason, read.price.reason, tc.want)
		}
		if tc.want == "" {
			continue
		}
		in := yieldInputs(t) // the golden priced stream, with this read's price verdict
		in.price = read.price
		row, rv, data := yieldReserve()
		sup := rateYield(in, yieldReq, row, rv, data).Supply
		if sup.EmissionsAPR != nil || !ptrIs(sup.EmissionsAPRReason, tc.want) || !ptrIs(sup.EmissionsTokensPer1000USDYear, "3153.6000000") ||
			!ptrIs(sup.NetYield, "0.0608") || !sup.NetLowerBound || len(sup.NetExcluded) != 1 || sup.NetExcluded[0].Reason != tc.want {
			t.Errorf("%s: supply = %+v", tc.name, sup)
		}
	}
}
