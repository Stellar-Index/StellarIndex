package chops

import (
	"context"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/storage/timescale"
)

type fakePairDaysStore struct {
	installed bool
	// dropAfterWalk makes the trigger report absent once a chunk has been walked.
	dropAfterWalk bool
	listFrom      time.Time
	listTo        time.Time
	chunks        []timescale.TradeChunk
	failAt        time.Time
	walked        []time.Time
	writes        []bool
	marked        int
}

func (f *fakePairDaysStore) TradePairDaysTriggerInstalled(context.Context) (bool, error) {
	return f.installed && (!f.dropAfterWalk || len(f.walked) == 0), nil
}

func (f *fakePairDaysStore) TradesChunksInRange(_ context.Context, from, to time.Time) ([]timescale.TradeChunk, error) {
	f.listFrom, f.listTo = from, to
	return f.chunks, nil
}

func (f *fakePairDaysStore) BuildTradePairDays(_ context.Context, from, _ time.Time, write bool) (int64, error) {
	if from.Equal(f.failAt) {
		return 0, errors.New("boom")
	}
	f.walked = append(f.walked, from)
	f.writes = append(f.writes, write)
	return 3, nil
}

func (f *fakePairDaysStore) MarkTradePairDaysBuilt(context.Context) error {
	f.marked++
	return nil
}

func pairDayChunks(n int) []timescale.TradeChunk {
	day0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	out := make([]timescale.TradeChunk, 0, n)
	for i := range n {
		out = append(out, timescale.TradeChunk{RangeStart: day0.AddDate(0, 0, i), RangeEnd: day0.AddDate(0, 0, i+1)})
	}
	return out
}

var runPairDaysNow = time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)

func runPairDaysBuild(f *fakePairDaysStore, write bool) error {
	return runTradePairDaysBuild(context.Background(), f, write, runPairDaysNow, io.Discard,
		func(uint64, uint64) {})
}

func TestTradePairDaysBuild_WalksEveryChunkNewestFirstThenMarks(t *testing.T) {
	f := &fakePairDaysStore{installed: true, chunks: pairDayChunks(5)}
	if err := runPairDaysBuild(f, true); err != nil {
		t.Fatalf("run: %v", err)
	}
	if len(f.walked) != 5 {
		t.Fatalf("walked %d chunks, want 5", len(f.walked))
	}
	for i := 1; i < len(f.walked); i++ {
		if !f.walked[i].Before(f.walked[i-1]) {
			t.Fatalf("chunk %d (%s) is not older than the one before it (%s)", i, f.walked[i], f.walked[i-1])
		}
	}
	for i, w := range f.writes {
		if !w {
			t.Fatalf("chunk %d was not written in a write run", i)
		}
	}
	if f.marked != 1 {
		t.Fatalf("marked built %d times, want once", f.marked)
	}
	// The listing must reach a mis-dated trade's chunk on either side.
	if !f.listFrom.Before(time.Unix(0, 0)) || !f.listTo.After(runPairDaysNow.AddDate(200, 0, 0)) {
		t.Fatalf("chunks listed over [%s, %s); want the far past to the far future", f.listFrom, f.listTo)
	}
}

func TestTradePairDaysBuild_NeverMarksAnIncompleteOrDryRun(t *testing.T) {
	chunks := pairDayChunks(5)
	cases := map[string]struct {
		store *fakePairDaysStore
		write bool
		fails bool
	}{
		"dry run":              {&fakePairDaysStore{installed: true, chunks: chunks}, false, false},
		"a chunk fails":        {&fakePairDaysStore{installed: true, chunks: chunks, failAt: chunks[1].RangeStart}, true, true},
		"trigger not there":    {&fakePairDaysStore{installed: false, chunks: chunks}, true, true},
		"trigger off mid-walk": {&fakePairDaysStore{installed: true, dropAfterWalk: true, chunks: chunks}, true, true},
	}
	for name, tc := range cases {
		err := runPairDaysBuild(tc.store, tc.write)
		if (err != nil) != tc.fails {
			t.Fatalf("%s: err = %v, want failure %t", name, err, tc.fails)
		}
		if tc.store.marked != 0 {
			t.Fatalf("%s: marked built", name)
		}
		for _, w := range tc.store.writes {
			if w != tc.write {
				t.Fatalf("%s: a chunk ran with write=%t", name, w)
			}
		}
	}
	if got := cases["trigger not there"].store.walked; len(got) != 0 {
		t.Fatalf("walked %d chunks without the trigger", len(got))
	}
}
