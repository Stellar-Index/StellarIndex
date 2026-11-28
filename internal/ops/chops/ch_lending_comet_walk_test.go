package chops

import (
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"reflect"
	"strings"
	"testing"
)

// readTimeoutErr is the error clickhouse-go returns when a query outlives its ReadTimeout.
func readTimeoutErr() error {
	return fmt.Errorf("query processing: failed to read packet from 10.0.0.1:9000 (conn_id=7): %w",
		&net.OpError{Op: "read", Net: "tcp", Err: os.ErrDeadlineExceeded})
}

// lakeRows derives a synthetic table the way lending_state_hourly holds it: per hour, the row of its last change
// (a change every 997 ledgers, 720 ledgers an hour), a later ledger replacing an earlier one.
type lakeRows map[uint32]uint32

func (t lakeRows) derive(lo, hi uint32) {
	for l := (lo + 996) / 997 * 997; l <= hi; l += 997 {
		if h := l / 720; l > t[h] {
			t[h] = l
		}
	}
}

// A window that times out is derived as halves, in order, and the table it leaves is the unsplit window's.
func TestDeriveLendingWindows_SplitsATimedOutWindow(t *testing.T) {
	split, whole := lakeRows{}, lakeRows{}
	whole.derive(54_400_000, 54_499_999)
	var spans []lendingSpan
	var log strings.Builder
	err := deriveLendingWindows(54_400_000, 54_499_999, &log, func(lo, hi uint32) (uint64, error) {
		if hi-lo+1 == 100_000 {
			return 0, readTimeoutErr()
		}
		split.derive(lo, hi)
		return 1, nil
	}, func(lo, hi uint32, _ uint64) error { spans = append(spans, lendingSpan{lo, hi}); return nil }, func(uint32, uint32) {})
	if err != nil {
		t.Fatal(err)
	}
	if want := []lendingSpan{{54_400_000, 54_449_999}, {54_450_000, 54_499_999}}; !reflect.DeepEqual(spans, want) {
		t.Errorf("marked %v, want %v", spans, want)
	}
	if !reflect.DeepEqual(split, whole) {
		t.Error("the split derive left a different table than the whole window")
	}
	if !strings.Contains(log.String(), "timed out reading from ClickHouse; splitting into [54400000,54449999] and [54450000,54499999]") {
		t.Errorf("log = %q", log.String())
	}
}

// A range still timing out at the split floor fails, naming the range and the resume command.
func TestDeriveLendingWindows_TimeoutAtTheSplitFloorFails(t *testing.T) {
	calls := 0
	err := deriveLendingWindows(54_400_000, 54_499_999, io.Discard, func(uint32, uint32) (uint64, error) {
		calls++
		return 0, readTimeoutErr()
	}, func(uint32, uint32, uint64) error { t.Fatal("marked a failed range"); return nil }, func(uint32, uint32) {})
	for _, want := range []string{"[54400000,54403124] timed out reading from ClickHouse at the 3125-ledger split floor", "resume with no -from"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("err = %v, want %q", err, want)
		}
	}
	if calls != 6 { // the window, then the first half at each of five depths
		t.Errorf("derive calls = %d, want 6", calls)
	}
}

// testWalk is one Comet pool created at 1000 with the given progress; set and mark record into the returned slices.
func testWalk(progress uint32) (*cometWalk, *[]uint32, *[]uint32) {
	var sets, marks []uint32
	return &cometWalk{
		pools: []cometWalkPool{{id: "P", deployed: 1000, progress: progress}},
		set:   func(_ string, thru uint32) error { sets = append(sets, thru); return nil },
		mark:  func(_ string, thru uint32) error { marks = append(marks, thru); return nil },
		log:   io.Discard,
	}, &sets, &marks
}

// walkWindows runs advance over [from, to] in 100-ledger windows, stopping with errStop at failAt.
func walkWindows(w *cometWalk, from, to, failAt uint32) error {
	for lo := from; lo <= to; lo += 100 {
		if lo == failAt {
			return errStop
		}
		if err := w.advance(lo, min(lo+99, to)); err != nil {
			return err
		}
	}
	return nil
}

var errStop = errors.New("window timed out")

// An interrupted walk keeps its progress at the last finished window and marks nothing; a re-run resumes after it and
// earns the marker once its progress reaches the watermark read at its start.
func TestCometWalk_ResumesAcrossRunsAndEarnsTheMarker(t *testing.T) {
	w, sets, marks := testWalk(0)
	if err := walkWindows(w, 1000, 1999, 1300); !errors.Is(err, errStop) {
		t.Fatal(err)
	}
	if w.pools[0].progress != 1299 || len(*marks) != 0 {
		t.Fatalf("after the failed run progress %d marks %v, want 1299 and none", w.pools[0].progress, *marks)
	}
	// The second run: progress loaded, asked to start at the creation ledger again.
	w2, _, marks2 := testWalk(1299)
	start := w2.resume(1000)
	if start != 1300 {
		t.Fatalf("resume = %d, want 1300", start)
	}
	if err := walkWindows(w2, start, 2099, 0); err != nil {
		t.Fatal(err)
	}
	if err := w2.finish(2099); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(*marks2, []uint32{2099}) || (*sets)[len(*sets)-1] != 1299 {
		t.Errorf("marks %v sets %v, want the marker at the watermark 2099", *marks2, *sets)
	}
}

// A run starting above progress+1 leaves a gap: it neither advances progress nor marks, and resume does not skip to it.
func TestCometWalk_RunAboveProgressDoesNotAdvance(t *testing.T) {
	w, sets, marks := testWalk(1299)
	if got := w.resume(1500); got != 1500 {
		t.Errorf("resume(1500) = %d, want 1500 itself", got)
	}
	if err := walkWindows(w, 1500, 2099, 0); err != nil {
		t.Fatal(err)
	}
	if err := w.finish(2099); err != nil {
		t.Fatal(err)
	}
	if w.pools[0].progress != 1299 || len(*sets) != 0 || len(*marks) != 0 {
		t.Errorf("progress %d sets %v marks %v, want 1299 and nothing written", w.pools[0].progress, *sets, *marks)
	}
	// No progress at all: a run that starts above the creation ledger starts nothing.
	w0, sets0, _ := testWalk(0)
	if err := walkWindows(w0, 1001, 2099, 0); err != nil || len(*sets0) != 0 {
		t.Errorf("a walk from above the creation ledger wrote progress %v (%v)", *sets0, err)
	}
}

// Only an unfinished walk resumes: a walked pool or a -to re-derives from -from.
func TestScopedStart_ResumesOnlyAnUnfinishedWalk(t *testing.T) {
	w, _, _ := testWalk(1299)
	if s, mode := scopedStart(w, 1000, false, true); s != 1300 || !strings.Contains(mode, "resuming") {
		t.Errorf("unfinished walk: start %d (%s), want 1300", s, mode)
	}
	if s, mode := scopedStart(w, 1000, true, true); s != 1000 || !strings.Contains(mode, "-to given") {
		t.Errorf("-to given: start %d (%s), want 1000", s, mode)
	}
	if s, _ := scopedStart(w, 1000, false, false); s != 1000 {
		t.Errorf("mixed scope: start %d, want 1000", s)
	}
	walked, _, _ := testWalk(2099)
	walked.pools[0].done = 2099
	if s, mode := scopedStart(walked, 1000, false, true); s != 1000 {
		t.Errorf("walked pool: start %d (%s), want the re-derive from 1000", s, mode)
	}
}

// The main pass writes progress before the watermark: a failed progress write leaves the watermark unmoved.
func TestCometWalk_MainPassWritesProgressFirst(t *testing.T) {
	w, _, _ := testWalk(1299)
	w.set = func(string, uint32) error { return errStop }
	moved := false
	mark := w.mainPassMark(func(uint32, uint32, uint64) error { moved = true; return nil })
	if err := mark(1300, 1399, 1); !errors.Is(err, errStop) || moved {
		t.Errorf("err %v, watermark moved %v: want the progress error with the watermark unmoved", err, moved)
	}
	var order []string
	w2, _, _ := testWalk(1299)
	w2.set = func(string, uint32) error { order = append(order, "progress"); return nil }
	if err := w2.mainPassMark(func(uint32, uint32, uint64) error { order = append(order, "watermark"); return nil })(1300, 1399, 1); err != nil ||
		!reflect.DeepEqual(order, []string{"progress", "watermark"}) {
		t.Errorf("order %v (%v), want progress then watermark", order, err)
	}
}

// The prover reports the marker and the progress against the watermark.
func TestCometWalkNote(t *testing.T) {
	for _, tc := range []struct {
		walked, progress, wm uint32
		want                 string
		ok                   bool
	}{
		{0, 1299, 2099, "none (walk progress 1299 of watermark 2099)", false},
		{2099, 2199, 2199, "walked from its creation (1000) through 2099 (walk progress 2199 of watermark 2199)", true},
		{0, 0, 900, "created at 1000, after the watermark", true},
	} {
		if got, ok := cometWalkNote(1000, tc.walked, tc.progress, tc.wm); got != tc.want || ok != tc.ok {
			t.Errorf("note(%d, %d, %d) = %q %v, want %q %v", tc.walked, tc.progress, tc.wm, got, ok, tc.want, tc.ok)
		}
	}
}
