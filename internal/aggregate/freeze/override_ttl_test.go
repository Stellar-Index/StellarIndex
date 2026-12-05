package freeze_test

import (
	"context"
	"testing"

	"github.com/Stellar-Index/StellarIndex/internal/aggregate/freeze"
	"github.com/Stellar-Index/StellarIndex/internal/cachekeys"
)

// The override record outlives the marker's five-minute grace, so an aggregator that was stalled when the operator acted still finds it.
func TestWriter_OverrideRecordOutlivesTheMarkerGrace(t *testing.T) {
	mr, rdb := newRedis(t)
	w, err := freeze.NewWriter(rdb, 0)
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}
	asset, quote := nativeUSD(t)
	if err := w.RecordOverride(context.Background(), asset, quote, "oncall", "verified by hand"); err != nil {
		t.Fatalf("RecordOverride: %v", err)
	}
	mr.FastForward(cachekeys.FreezeTTL + cachekeys.FreezeOverrideTTL/2)
	if ok, err := w.OverrideRecorded(context.Background(), asset, quote); err != nil || !ok {
		t.Fatalf("override record after the marker grace: ok=%v err=%v, want it still live", ok, err)
	}
	mr.FastForward(cachekeys.FreezeOverrideTTL)
	if ok, _ := w.OverrideRecorded(context.Background(), asset, quote); ok {
		t.Error("the override record never expires")
	}
}
