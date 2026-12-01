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

	if err := applyLiveLag(context.Background(), rows, cursors, nil, lake, now); err != nil {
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

	if err := applyLiveLag(context.Background(), rows, cursors, nil, lake, now); err != nil {
		t.Fatalf("applyLiveLag: %v", err)
	}
	if got := rows[0].LiveLagSeconds; got == nil || *got != 50 {
		t.Errorf("live_lag_seconds = %v, want 50 (closed at the newest landed ledger 990)", got)
	}
}

// fakeIngestLog records ledger N's close at base + 5s*N for ledgers in have; absent ledgers resolve to the
// newest recorded one below them within the window, as the store does.
type fakeIngestLog struct {
	base   time.Time
	have   map[uint32]bool
	window uint32
	err    error
	calls  int
	// above, when set, answers every request with a row ABOVE the requested ledger.
	above bool
}

func (f *fakeIngestLog) LedgerCloseTimesAtOrBefore(_ context.Context, seqs []uint32) (map[uint32]timescale.LedgerClose, error) {
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	out := make(map[uint32]timescale.LedgerClose)
	for _, want := range seqs {
		if f.above {
			out[want] = timescale.LedgerClose{Seq: want + 3, ClosedAt: f.base.Add(time.Duration(want+3) * 5 * time.Second)}
			continue
		}
		for s := want; s+f.window >= want && s > 0; s-- {
			if f.have[s] {
				out[want] = timescale.LedgerClose{Seq: s, ClosedAt: f.base.Add(time.Duration(s) * 5 * time.Second)}
				break
			}
		}
	}
	return out, nil
}

func ingestLogThrough(base time.Time, lo, hi uint32) *fakeIngestLog {
	have := make(map[uint32]bool)
	for s := lo; s <= hi; s++ {
		have[s] = true
	}
	return &fakeIngestLog{base: base, have: have, window: 512}
}

func TestApplyLiveLag_IngestLogIsExactEvenWhenLakeTrails(t *testing.T) {
	const tip = 1_000
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	log := ingestLogThrough(base, 1, tip)
	lake := &fakeCloseLookup{base: base, maxLanded: tip - 2}
	now := base.Add(tip*5*time.Second + 2*time.Second)
	rows := liveLagRows("soroswap", "blend", "sdex")
	cursors := []timescale.Cursor{
		{Source: "ledgerstream", LastLedger: tip},
		{Source: "projector", Sub: "soroswap", LastLedger: tip},
		{Source: "projector", Sub: "blend", LastLedger: tip - 1},
	}

	if err := applyLiveLag(context.Background(), rows, cursors, log, lake, now); err != nil {
		t.Fatal(err)
	}
	for src, want := range map[string]int64{"soroswap": 2, "blend": 7, "sdex": 2} {
		r := rowBySource(t, rows, src)
		if r.LiveLagSeconds == nil || *r.LiveLagSeconds != want {
			t.Errorf("%s: live_lag_seconds = %v, want %d", src, r.LiveLagSeconds, want)
		}
	}
	if log.calls != 1 {
		t.Errorf("ingest-log reads = %d, want 1 per response", log.calls)
	}
	if lake.calls != 0 {
		t.Errorf("lake lookups = %d, want 0 when the ingest log resolves every ledger", lake.calls)
	}
}

func TestApplyLiveLag_MissingIngestRowOverstates(t *testing.T) {
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	log := ingestLogThrough(base, 1, 1_000)
	delete(log.have, 1_000) // census skipped the processed ledger itself
	now := base.Add(1_000*5*time.Second + 2*time.Second)
	rows := liveLagRows("soroswap")
	cursors := []timescale.Cursor{{Source: "projector", Sub: "soroswap", LastLedger: 1_000}}

	if err := applyLiveLag(context.Background(), rows, cursors, log, nil, now); err != nil {
		t.Fatal(err)
	}
	if got := rows[0].LiveLagSeconds; got == nil || *got != 7 {
		t.Errorf("live_lag_seconds = %v, want 7 (closed at ledger 999, not under-stated)", got)
	}
}

func TestApplyLiveLag_OlderThanIngestWindowFallsBackToLake(t *testing.T) {
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	log := ingestLogThrough(base, 900, 1_000) // nothing within the window below 100 + 512
	lake := &fakeCloseLookup{base: base, maxLanded: 1_000}
	now := base.Add(1_000 * 5 * time.Second)
	rows := liveLagRows("blend")
	cursors := []timescale.Cursor{{Source: "projector", Sub: "blend", LastLedger: 100}}

	if err := applyLiveLag(context.Background(), rows, cursors, log, lake, now); err != nil {
		t.Fatal(err)
	}
	if got := rows[0].LiveLagSeconds; got == nil || *got != 900*5 {
		t.Errorf("live_lag_seconds = %v, want %d via the lake", got, 900*5)
	}
	if lake.calls != 1 {
		t.Errorf("lake lookups = %d, want 1", lake.calls)
	}
}

func TestApplyLiveLag_StaleIngestRowYieldsToExactLakeRow(t *testing.T) {
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	log := ingestLogThrough(base, 1, 600) // the ingest log stalled 400 ledgers behind
	cursors := []timescale.Cursor{{Source: "projector", Sub: "soroswap", LastLedger: 1_000}}
	now := base.Add(1_000*5*time.Second + 3*time.Second)

	t.Run("exact lake row wins", func(t *testing.T) {
		rows := liveLagRows("soroswap")
		lake := &fakeCloseLookup{base: base, maxLanded: 1_000}
		if err := applyLiveLag(context.Background(), rows, cursors, log, lake, now); err != nil {
			t.Fatal(err)
		}
		if got := rows[0].LiveLagSeconds; got == nil || *got != 3 {
			t.Errorf("live_lag_seconds = %v, want 3 from the lake's ledger 1000", got)
		}
	})
	t.Run("lake error keeps the ingest row", func(t *testing.T) {
		rows := liveLagRows("soroswap")
		lake := &fakeCloseLookup{err: errors.New("lake down")}
		if err := applyLiveLag(context.Background(), rows, cursors, log, lake, now); err == nil {
			t.Error("err = nil, want the lake failure reported")
		}
		if got := rows[0].LiveLagSeconds; got == nil || *got != 400*5+3 {
			t.Errorf("live_lag_seconds = %v, want %d from ledger 600", got, 400*5+3)
		}
	})
	t.Run("older lake row never replaces a newer ingest row", func(t *testing.T) {
		rows := liveLagRows("soroswap")
		full := ingestLogThrough(base, 1, 999)
		lake := &fakeCloseLookup{base: base, maxLanded: 990}
		if err := applyLiveLag(context.Background(), rows, cursors, full, lake, now); err != nil {
			t.Fatal(err)
		}
		if got := rows[0].LiveLagSeconds; got == nil || *got != 5+3 {
			t.Errorf("live_lag_seconds = %v, want 8 from ledger 999", got)
		}
	})
	t.Run("neither resolves is absent", func(t *testing.T) {
		rows := liveLagRows("soroswap")
		empty := &fakeIngestLog{base: base, window: 512}
		if err := applyLiveLag(context.Background(), rows, cursors, empty, &fakeCloseLookup{base: base}, now); err != nil {
			t.Fatal(err)
		}
		if rows[0].LiveLagSeconds != nil {
			t.Error("live lag served with no close time")
		}
	})
}

func TestApplyLiveLag_MeasuresAgainstThePassedInstant(t *testing.T) {
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	log := ingestLogThrough(base, 1, 1_000)
	cursors := []timescale.Cursor{{Source: "projector", Sub: "soroswap", LastLedger: 1_000}}
	closed := base.Add(1_000 * 5 * time.Second)
	for _, offset := range []time.Duration{0, 4 * time.Second, 11 * time.Second} {
		rows := liveLagRows("soroswap")
		if err := applyLiveLag(context.Background(), rows, cursors, log, nil, closed.Add(offset)); err != nil {
			t.Fatal(err)
		}
		if got := rows[0].LiveLagSeconds; got == nil || *got != int64(offset/time.Second) {
			t.Errorf("offset %v: live_lag_seconds = %v, want %d", offset, got, int64(offset/time.Second))
		}
	}
}

func TestApplyLiveLag_IngestFailureAndGapsStayAbsentOrOverstated(t *testing.T) {
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	cursors := []timescale.Cursor{{Source: "projector", Sub: "soroswap", LastLedger: 1_000}}
	now := base.Add(1_000 * 5 * time.Second)

	t.Run("failed read with no lake leaves it absent", func(t *testing.T) {
		rows := liveLagRows("soroswap")
		err := applyLiveLag(context.Background(), rows, cursors, &fakeIngestLog{err: errors.New("pg down")}, nil, now)
		if err == nil {
			t.Error("err = nil, want the read failure")
		}
		if rows[0].LiveLagSeconds != nil || rows[0].ProcessedLedger != nil {
			t.Error("live lag served after a failed read")
		}
	})
	t.Run("failed read falls back to the lake", func(t *testing.T) {
		rows := liveLagRows("soroswap")
		lake := &fakeCloseLookup{base: base, maxLanded: 998}
		_ = applyLiveLag(context.Background(), rows, cursors, &fakeIngestLog{err: errors.New("pg down")}, lake, now)
		if got := rows[0].LiveLagSeconds; got == nil || *got != 10 {
			t.Errorf("live_lag_seconds = %v, want 10 (over-stated from ledger 998)", got)
		}
	})
	t.Run("no row anywhere is absent", func(t *testing.T) {
		rows := liveLagRows("soroswap")
		if err := applyLiveLag(context.Background(), rows, cursors, &fakeIngestLog{base: base, window: 512}, nil, now); err != nil {
			t.Fatal(err)
		}
		if rows[0].LiveLagSeconds != nil {
			t.Error("live lag served with no close time")
		}
	})
	t.Run("a row above the processed ledger is ignored", func(t *testing.T) {
		rows := liveLagRows("soroswap")
		if err := applyLiveLag(context.Background(), rows, cursors, &fakeIngestLog{base: base, above: true}, nil, now); err != nil {
			t.Fatal(err)
		}
		if rows[0].LiveLagSeconds != nil {
			t.Errorf("live lag %d served from a newer ledger, which under-states it", *rows[0].LiveLagSeconds)
		}
	})
	t.Run("clock behind the close time reads zero", func(t *testing.T) {
		rows := liveLagRows("soroswap")
		log := ingestLogThrough(base, 1, 1_000)
		if err := applyLiveLag(context.Background(), rows, cursors, log, nil, base); err != nil {
			t.Fatal(err)
		}
		if got := rows[0].LiveLagSeconds; got == nil || *got != 0 {
			t.Errorf("live_lag_seconds = %v, want 0, never negative", got)
		}
	})
}

func TestApplyLiveLag_UnmeasuredStaysAbsent(t *testing.T) {
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	cursors := []timescale.Cursor{
		{Source: "ledgerstream", LastLedger: 100},
		{Source: "projector", Sub: "soroswap", LastLedger: 100},
	}
	t.Run("lake read fails", func(t *testing.T) {
		rows := liveLagRows("soroswap", "sdex")
		err := applyLiveLag(context.Background(), rows, cursors, nil, &fakeCloseLookup{err: errors.New("lake down")}, base)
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
		if err := applyLiveLag(context.Background(), rows, cursors, nil, &fakeCloseLookup{base: base}, base); err != nil {
			t.Fatalf("err = %v, want nil for an empty window", err)
		}
		if rows[0].LiveLagSeconds != nil {
			t.Error("live lag served with no lake ledger")
		}
	})
	t.Run("cursor read failed", func(t *testing.T) {
		rows := liveLagRows("sdex")
		s := &Server{Explorer: nil}
		s.overlayLiveLag(context.Background(), rows, nil, base)
		if rows[0].LiveLagSeconds != nil {
			t.Error("live lag served without cursors")
		}
	})
	t.Run("off-chain row", func(t *testing.T) {
		rows := []BackfillCoverageRow{{Source: "sdex", Applies: false}}
		lake := &fakeCloseLookup{base: base, maxLanded: 100}
		if err := applyLiveLag(context.Background(), rows, cursors, nil, lake, base); err != nil {
			t.Fatal(err)
		}
		if rows[0].LiveLagSeconds != nil {
			t.Error("live lag served for an off-chain row")
		}
	})
}
