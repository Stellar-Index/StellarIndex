package v1

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/storage/timescale"
)

// fakeCloseLookup closes ledger N at base + 5s*N; ledgers above maxLanded have not reached the lake.
type fakeCloseLookup struct {
	base      time.Time
	maxLanded uint32
	err       error
	calls     int
}

func (f *fakeCloseLookup) LatestLedgerAtOrBefore(_ context.Context, seq uint32) (uint32, time.Time, bool, error) {
	f.calls++
	if f.err != nil {
		return 0, time.Time{}, false, f.err
	}
	if seq > f.maxLanded {
		seq = f.maxLanded
	}
	if seq == 0 {
		return 0, time.Time{}, false, nil
	}
	return seq, f.base.Add(time.Duration(seq) * 5 * time.Second), true, nil
}

func liveLagRows(sources ...string) []BackfillCoverageRow {
	rows := make([]BackfillCoverageRow, 0, len(sources))
	for _, s := range sources {
		rows = append(rows, BackfillCoverageRow{Source: s, Applies: true})
	}
	return rows
}

func rowBySource(t *testing.T, rows []BackfillCoverageRow, src string) BackfillCoverageRow {
	t.Helper()
	for _, r := range rows {
		if r.Source == src {
			return r
		}
	}
	t.Fatalf("no row for %s", src)
	return BackfillCoverageRow{}
}

func TestApplyLiveLag_StuckSourceReadsLargeLagBesideHealthyOnes(t *testing.T) {
	const tip = 1_000
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	lake := &fakeCloseLookup{base: base, maxLanded: tip}
	now := base.Add(tip*5*time.Second + 3*time.Second)
	rows := liveLagRows("soroswap", "blend", "sdex", "rozo")
	cursors := []timescale.Cursor{
		{Source: "ledgerstream", LastLedger: tip},
		{Source: "projector", Sub: "soroswap", LastLedger: tip},
		{Source: "projector", Sub: "blend", LastLedger: tip - 720}, // one hour behind
	}

	if err := applyLiveLag(context.Background(), rows, cursors, lake, now); err != nil {
		t.Fatalf("applyLiveLag: %v", err)
	}

	cases := []struct {
		src     string
		ledger  int64
		lag     int64
		from    string
		missing bool
	}{
		{src: "soroswap", ledger: tip, lag: 3, from: liveLagFromProjector},
		{src: "blend", ledger: tip - 720, lag: 3 + 720*5, from: liveLagFromProjector},
		{src: "sdex", ledger: tip, lag: 3, from: liveLagFromIngest},
		// A projected source without its own cursor is unmeasured, never the pipeline's lag.
		{src: "rozo", missing: true},
	}
	for _, c := range cases {
		r := rowBySource(t, rows, c.src)
		if c.missing {
			if r.ProcessedLedger != nil || r.LiveLagSeconds != nil || r.LiveLagFrom != "" {
				t.Errorf("%s: live lag = %v/%v/%q, want absent", c.src, r.ProcessedLedger, r.LiveLagSeconds, r.LiveLagFrom)
			}
			continue
		}
		if r.ProcessedLedger == nil || *r.ProcessedLedger != c.ledger {
			t.Errorf("%s: processed_ledger = %v, want %d", c.src, r.ProcessedLedger, c.ledger)
		}
		if r.LiveLagSeconds == nil || *r.LiveLagSeconds != c.lag {
			t.Errorf("%s: live_lag_seconds = %v, want %d", c.src, r.LiveLagSeconds, c.lag)
		}
		if r.LiveLagFrom != c.from {
			t.Errorf("%s: live_lag_from = %q, want %q", c.src, r.LiveLagFrom, c.from)
		}
	}
	if lake.calls != 2 {
		t.Errorf("lake lookups = %d, want 2 (one per distinct ledger)", lake.calls)
	}
}

func TestApplyLiveLag_TrailingLakeOverstatesNeverUnderstates(t *testing.T) {
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	lake := &fakeCloseLookup{base: base, maxLanded: 990}
	now := base.Add(1_000 * 5 * time.Second)
	rows := liveLagRows("soroswap")
	cursors := []timescale.Cursor{{Source: "projector", Sub: "soroswap", LastLedger: 1_000}}

	if err := applyLiveLag(context.Background(), rows, cursors, lake, now); err != nil {
		t.Fatalf("applyLiveLag: %v", err)
	}
	if got := rows[0].LiveLagSeconds; got == nil || *got != 50 {
		t.Errorf("live_lag_seconds = %v, want 50 (closed at the newest landed ledger 990)", got)
	}
}

func TestApplyLiveLag_UnmeasuredStaysAbsent(t *testing.T) {
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	cursors := []timescale.Cursor{
		{Source: "ledgerstream", LastLedger: 100},
		{Source: "projector", Sub: "soroswap", LastLedger: 100},
	}
	t.Run("lake read fails", func(t *testing.T) {
		rows := liveLagRows("soroswap", "sdex")
		err := applyLiveLag(context.Background(), rows, cursors, &fakeCloseLookup{err: errors.New("lake down")}, base)
		if err == nil {
			t.Error("err = nil, want the lookup failure")
		}
		for _, r := range rows {
			if r.LiveLagSeconds != nil || r.ProcessedLedger != nil {
				t.Errorf("%s: live lag served after a failed lookup", r.Source)
			}
		}
	})
	t.Run("lake holds no ledger", func(t *testing.T) {
		rows := liveLagRows("soroswap")
		if err := applyLiveLag(context.Background(), rows, cursors, &fakeCloseLookup{base: base}, base); err != nil {
			t.Fatalf("err = %v, want nil for an empty window", err)
		}
		if rows[0].LiveLagSeconds != nil {
			t.Error("live lag served with no lake ledger")
		}
	})
	t.Run("cursor read failed", func(t *testing.T) {
		rows := liveLagRows("sdex")
		s := &Server{Explorer: nil}
		s.overlayLiveLag(context.Background(), rows, nil)
		if rows[0].LiveLagSeconds != nil {
			t.Error("live lag served without cursors")
		}
	})
	t.Run("off-chain row", func(t *testing.T) {
		rows := []BackfillCoverageRow{{Source: "sdex", Applies: false}}
		lake := &fakeCloseLookup{base: base, maxLanded: 100}
		if err := applyLiveLag(context.Background(), rows, cursors, lake, base); err != nil {
			t.Fatal(err)
		}
		if rows[0].LiveLagSeconds != nil {
			t.Error("live lag served for an off-chain row")
		}
	})
}
