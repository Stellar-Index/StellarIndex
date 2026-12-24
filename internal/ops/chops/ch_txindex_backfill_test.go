package chops

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/storage/clickhouse"
)

// The marker turns every lookup miss into a 404, so only a completed genesis-to-tip run fed by the same settled views may write it.
func TestRunTxIndexBackfill_MarksOnlyAProvenFullRun(t *testing.T) {
	stubContiguousTip(t)
	oL, oV, oF, oM := lakeMaxLedger, readTxIndexViews, fillTxIndex, markTxIndex
	t.Cleanup(func() { lakeMaxLedger, readTxIndexViews, fillTxIndex, markTxIndex = oL, oV, oF, oM })

	settled := clickhouse.TxHashLookupViews{Complete: true, Identity: "a", Age: viewSettle}
	young := settled
	young.Age -= time.Second
	recreated := settled
	recreated.Identity = "b"
	missing := clickhouse.TxHashLookupViews{Identity: "a", Age: viewSettle}
	full := txIndexBackfillPlan{from: genesisLedger, window: 1000, write: true}
	dry := full
	dry.write = false
	prefix, resumed := full, full
	prefix.to, resumed.from = 63_000_000, 63_000_000

	for name, tc := range map[string]struct {
		plan             txIndexBackfillPlan
		newest           uint32
		before, after    clickhouse.TxHashLookupViews
		fillErr          error
		wantFill, marked bool
		wantErr          string
	}{
		"full run":              {plan: full, newest: topContiguousTip, before: settled, after: settled, wantFill: true, marked: true},
		"dry run":               {plan: dry, newest: topContiguousTip, before: settled, after: settled},
		"hole":                  {plan: full, newest: topRawLakeMax, before: settled, after: settled, wantErr: "missing ledger 63410000"},
		"hole, dry run":         {plan: dry, newest: topRawLakeMax, before: settled, after: settled, wantErr: "missing ledger 63410000"},
		"view missing":          {plan: full, newest: topContiguousTip, before: missing, wantErr: "is missing"},
		"view too new":          {plan: full, newest: topContiguousTip, before: young, wantErr: "could be missed"},
		"view dropped mid-run":  {plan: full, newest: topContiguousTip, before: settled, after: missing, wantFill: true, wantErr: "marker NOT written"},
		"view replaced mid-run": {plan: full, newest: topContiguousTip, before: settled, after: recreated, wantFill: true, wantErr: "marker NOT written"},
		"fill fails":            {plan: full, newest: topContiguousTip, before: settled, after: settled, fillErr: errors.New("boom"), wantFill: true, wantErr: "new -full run"},
		"prefix below a hole":   {plan: prefix, newest: topRawLakeMax, before: missing, wantFill: true},
		"resumed run":           {plan: resumed, newest: topContiguousTip, before: settled, after: settled, wantFill: true},
	} {
		t.Run(name, func(t *testing.T) {
			var filled, marked bool
			reads := 0
			lakeMaxLedger = func(context.Context, string) (uint32, error) { return tc.newest, nil }
			readTxIndexViews = func(context.Context, string) (clickhouse.TxHashLookupViews, error) {
				reads++
				if reads == 1 {
					return tc.before, nil
				}
				return tc.after, nil
			}
			fillTxIndex = func(context.Context, string, uint32, uint32, uint32, func(string, ...any)) error {
				filled = true
				return tc.fillErr
			}
			markTxIndex = func(_ context.Context, _ string, from, to uint32) error {
				marked = true
				if from != genesisLedger || to != topContiguousTip {
					t.Errorf("marked [%d,%d], want [%d,%d]", from, to, genesisLedger, topContiguousTip)
				}
				return nil
			}
			err := runTxIndexBackfill(context.Background(), tc.plan, t.Logf)
			if (err == nil) != (tc.wantErr == "") || (err != nil && !strings.Contains(err.Error(), tc.wantErr)) {
				t.Errorf("err = %v, want %q", err, tc.wantErr)
			}
			if filled != tc.wantFill || marked != tc.marked {
				t.Errorf("filled %v, marked %v; want %v, %v", filled, marked, tc.wantFill, tc.marked)
			}
		})
	}
}
