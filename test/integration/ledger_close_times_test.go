//go:build integration

package integration_test

import (
	"context"
	"testing"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/storage/timescale"
)

// One query resolves many ledgers to the newest recorded close time at or below each, within the lookback window.
func TestLedgerCloseTimesAtOrBefore(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	dsn := startTimescale(t, ctx)
	applyMigrations(t, dsn)
	store, err := timescale.Open(ctx, dsn)
	if err != nil {
		t.Fatalf("store open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	base := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	hash := func(seq uint32) []byte {
		h := make([]byte, 32)
		h[0], h[1], h[2], h[3] = byte(seq>>24), byte(seq>>16), byte(seq>>8), byte(seq)
		return h
	}
	// Ledger 2003 is missing (census skipped it); 1000 is far below the others.
	for _, seq := range []uint32{1000, 2000, 2001, 2002, 2004} {
		if err := store.UpsertLedgerIngestLog(ctx, timescale.LedgerIngestRow{
			LedgerSeq:       seq,
			LedgerCloseTime: base.Add(time.Duration(seq) * time.Second),
			LedgerHash:      hash(seq),
			PrevLedgerHash:  hash(seq - 1),
		}); err != nil {
			t.Fatalf("UpsertLedgerIngestLog(%d): %v", seq, err)
		}
	}

	got, err := store.LedgerCloseTimesAtOrBefore(ctx, []uint32{2004, 2003, 1999, 5000})
	if err != nil {
		t.Fatalf("LedgerCloseTimesAtOrBefore: %v", err)
	}
	want := map[uint32]uint32{2004: 2004, 2003: 2002}
	for req, seq := range want {
		c, ok := got[req]
		if !ok || c.Seq != seq || !c.ClosedAt.Equal(base.Add(time.Duration(seq)*time.Second)) {
			t.Errorf("ledger %d: got %+v (found=%v), want row %d", req, c, ok, seq)
		}
	}
	// 1999 has only ledger 1000 below it, which is outside its 512-ledger window; 5000 has nothing nearby.
	for _, req := range []uint32{1999, 5000} {
		if c, ok := got[req]; ok {
			t.Errorf("ledger %d: got %+v, want absent (no row in the lookback window)", req, c)
		}
	}
}
