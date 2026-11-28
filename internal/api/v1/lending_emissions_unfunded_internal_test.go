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

// TestRateYield_UnfundedCreditIsNotYield pins that a pool whose backstop is in backfill (the v2.1 backstop's Backfill =
// true) serves no emissions APR, names unfunded_credit, and leaves the net a lower bound of the realised rate alone; a
// backstop out of backfill (V2's Backfill = false) is read as before.
func TestRateYield_UnfundedCreditIsNotYield(t *testing.T) {
	for _, tc := range []struct {
		backstop string
		backfill bool
		want     string
	}{
		{blend.MainnetBackstopV21, true, emissionUnfundedCredit},
		{blend.MainnetBackstop, false, ""},
	} {
		in := yieldInputs(t)
		golden := in.streams
		bf := tc.backfill
		s := &Server{Explorer: backfillExplorer{st: clickhouse.LendingEmissionsState{
			Instance: &clickhouse.PoolInstance{Backstop: tc.backstop}, ReserveList: []string{yieldAsset}, BackstopBackfill: &bf,
		}}}
		pr := ratePoolRead{ratePool: ratePool{protocol: blend.SourceName, pool: blend.MainnetPoolV21Fixed}, res: poolReserves{version: blend.PoolV2}}
		in.emisReason = ""
		s.readYieldEmissions(context.Background(), pr, time.Now(), &in)
		if in.emisReason != tc.want {
			t.Fatalf("%s: emissions reason = %q, want %q", tc.backstop, in.emisReason, tc.want)
		}
		if !tc.backfill {
			continue
		}
		in.streams = golden // the credited stream is still there; the reason, not its absence, excludes it
		row, rv, data := yieldReserve()
		sup := rateYield(in, yieldReq, row, rv, data).Supply
		if sup.EmissionsAPR != nil || !ptrIs(sup.EmissionsAPRReason, emissionUnfundedCredit) || sup.EmissionsTokensPer1000USDYear != nil ||
			!ptrIs(sup.NetYield, "0.0608") || !sup.NetLowerBound || len(sup.NetExcluded) != 1 || sup.NetExcluded[0].Reason != emissionUnfundedCredit {
			t.Errorf("unfunded supply = %+v", sup)
		}
	}
}
