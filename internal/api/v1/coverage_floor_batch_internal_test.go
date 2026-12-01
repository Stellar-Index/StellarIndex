package v1

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/canonical"
)

// batchFloorReader answers both the single reads and EarliestBuckets from floors (absent when missing), counting statements;
// err fails every batch, delay holds each; cancelErr, when set, is what a batch cut short by its context returns, as a driver
// does when the server cancels the statement.
type batchFloorReader struct {
	floors    map[string]time.Time
	err       error
	cancelErr error
	delay     time.Duration

	mu         sync.Mutex
	statements int
	lookups    int
	returned   chan struct{} // when set, receives once per answered statement
}

func (r *batchFloorReader) single(p canonical.Pair) (time.Time, bool, error) {
	f, ok := r.floors[p.String()]
	return f, ok, nil
}

func (r *batchFloorReader) EarliestBucket(_ context.Context, p canonical.Pair, _ string, _, _ time.Time) (time.Time, bool, error) {
	return r.single(p)
}

func (r *batchFloorReader) EarliestBucketAsStored(_ context.Context, p canonical.Pair, _ string, _, _ time.Time) (time.Time, bool, error) {
	return r.single(p)
}

func (r *batchFloorReader) EarliestBucketLiteralQuote(_ context.Context, p canonical.Pair, _ string, _, _ time.Time) (time.Time, bool, error) {
	return r.single(p)
}

func (r *batchFloorReader) EarliestBuckets(ctx context.Context, lookups []CoverageFloorLookup, _ string, _, _ time.Time) ([]CoverageFloorResult, error) {
	r.mu.Lock()
	r.statements++
	r.lookups += len(lookups)
	r.mu.Unlock()
	if r.returned != nil {
		defer func() { r.returned <- struct{}{} }()
	}
	select {
	case <-time.After(r.delay):
	case <-ctx.Done():
		if r.cancelErr != nil {
			return nil, r.cancelErr
		}
		return nil, ctx.Err()
	}
	if r.err != nil {
		return nil, r.err
	}
	out := make([]CoverageFloorResult, len(lookups))
	for i, l := range lookups {
		f, ok, _ := r.single(l.Pair)
		out[i] = CoverageFloorResult{Floor: f, Found: ok}
	}
	return out, nil
}

func (r *batchFloorReader) counts() (statements, lookups int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.statements, r.lookups
}

// singleOnly hides a reader's EarliestBuckets, so the server reads floor by floor.
type singleOnly struct{ r *batchFloorReader }

func (s singleOnly) EarliestBucket(ctx context.Context, p canonical.Pair, g string, from, to time.Time) (time.Time, bool, error) {
	return s.r.EarliestBucket(ctx, p, g, from, to)
}

func (s singleOnly) EarliestBucketAsStored(ctx context.Context, p canonical.Pair, g string, from, to time.Time) (time.Time, bool, error) {
	return s.r.EarliestBucketAsStored(ctx, p, g, from, to)
}

func (s singleOnly) EarliestBucketLiteralQuote(ctx context.Context, p canonical.Pair, g string, from, to time.Time) (time.Time, bool, error) {
	return s.r.EarliestBucketLiteralQuote(ctx, p, g, from, to)
}

// TestCoverageFloorBatch_MatchesSingleReads: the floor a set folds to is the same read in one batch as floor by floor, for
// found, absent and derived sets under every span, and a response issues one statement.
func TestCoverageFloorBatch_MatchesSingleReads(t *testing.T) {
	a, b, c, d := floorTestPair(t, "AAA"), floorTestPair(t, "BBB"), floorTestPair(t, "CCC"), floorTestPair(t, "DDD")
	d1, d2, d3 := time.Date(2019, 1, 1, 0, 0, 0, 0, time.UTC), time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC),
		time.Date(2021, 1, 1, 0, 0, 0, 0, time.UTC)
	floors := map[string]time.Time{a.String(): d2, b.String(): d1, c.String(): d3}
	sets := map[string]coverageSet{
		"earliest direct":         {direct: []canonical.Pair{a, b, d}},
		"all absent":              {direct: []canonical.Pair{d}},
		"derived latest leg":      {direct: []canonical.Pair{d}, derived: [][]canonical.Pair{{b, c}}},
		"derived with absent leg": {direct: []canonical.Pair{a}, derived: [][]canonical.Pair{{b, d}}},
		"repeated pair":           {direct: []canonical.Pair{a, a, b}, derived: [][]canonical.Pair{{a, c}}},
	}
	for name, set := range sets {
		for _, span := range []coverageProbeSpan{spanAliasedBothDirections, spanAliasedAsStored, spanLiteralQuote} {
			set.span = span
			batched := &batchFloorReader{floors: floors}
			gotF, gotK := floorTestServer(batched, nil).coverageFloorOf(context.Background(), set)
			wantF, wantK := floorTestServer(singleOnly{&batchFloorReader{floors: floors}}, nil).coverageFloorOf(context.Background(), set)
			if gotK != wantK || !gotF.Equal(wantF) {
				t.Errorf("%s/%s: batch (%v, %v), single reads (%v, %v)", name, span, gotF, gotK, wantF, wantK)
			}
			if st, _ := batched.counts(); st != 1 {
				t.Errorf("%s/%s: %d statements, want 1", name, span, st)
			}
		}
	}
}

// TestCoverageFloorBatch_MemoisedFloorsAreNotReread: a later response reads only the floors the memo lacks, and none when
// it has them all; each answered floor is memoised for [coverageFloorTTL].
func TestCoverageFloorBatch_MemoisedFloorsAreNotReread(t *testing.T) {
	a, b, c := floorTestPair(t, "AAA"), floorTestPair(t, "BBB"), floorTestPair(t, "CCC")
	r := &batchFloorReader{floors: map[string]time.Time{a.String(): time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)}}
	var mu sync.Mutex
	clock := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	s := floorTestServer(r, func() time.Time { mu.Lock(); defer mu.Unlock(); return clock })
	s.coverageFloorOf(context.Background(), coverageSet{direct: []canonical.Pair{a, b}})
	s.coverageFloorOf(context.Background(), coverageSet{direct: []canonical.Pair{a, b, c}})
	if st, n := r.counts(); st != 2 || n != 3 {
		t.Errorf("%d statements over %d floors, want 2 over 3 (the second reads only CCC)", st, n)
	}
	s.coverageFloorOf(context.Background(), coverageSet{direct: []canonical.Pair{a, b, c}})
	if st, _ := r.counts(); st != 2 {
		t.Errorf("a fully memoised set issued a statement (%d)", st)
	}
	mu.Lock()
	clock = clock.Add(coverageFloorTTL)
	mu.Unlock()
	s.coverageFloorOf(context.Background(), coverageSet{direct: []canonical.Pair{a}})
	if st, _ := r.counts(); st != 3 {
		t.Errorf("a floor past %v was not read again (%d statements)", coverageFloorTTL, st)
	}
}

// TestCoverageFloorBatch_ConcurrentResponsesShareOneStatement: responses asking the same floors at once share a statement.
func TestCoverageFloorBatch_ConcurrentResponsesShareOneStatement(t *testing.T) {
	set := coverageSet{direct: []canonical.Pair{floorTestPair(t, "AAA"), floorTestPair(t, "BBB")}}
	r := &batchFloorReader{delay: 50 * time.Millisecond}
	s := floorTestServer(r, nil)
	var wg sync.WaitGroup
	for range 10 {
		wg.Add(1)
		go func() { defer wg.Done(); s.coverageFloorOf(context.Background(), set) }()
	}
	wg.Wait()
	if st, _ := r.counts(); st != 1 {
		t.Errorf("%d statements for 10 concurrent identical sets, want 1", st)
	}
}

// TestCoverageFloorBatch_StatementErrorIsUnknown: a failed statement leaves every floor of the set unknown, memoised as failed
// for [coverageFloorFailedTTL] only.
func TestCoverageFloorBatch_StatementErrorIsUnknown(t *testing.T) {
	a := floorTestPair(t, "AAA")
	r := &batchFloorReader{
		floors: map[string]time.Time{a.String(): time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)},
		err:    errors.New("prices_1d unavailable"),
	}
	start := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	clock := start
	s := floorTestServer(r, func() time.Time { mu.Lock(); defer mu.Unlock(); return clock })
	if _, known := s.coverageFloorOf(context.Background(), coverageSet{direct: []canonical.Pair{a}}); known {
		t.Error("a failed statement read as a known floor")
	}
	e, ok := s.coverageFloorCache.lookup(coverageFloorKey(a, spanAliasedBothDirections), start)
	if !ok || e.outcome != coverageFloorFailed || !e.expires.Equal(start.Add(coverageFloorFailedTTL)) {
		t.Errorf("memo %+v %v, want failed until +%v", e, ok, coverageFloorFailedTTL)
	}
}

// TestCoverageFloorBatch_CancelledStatementIsNotMemoised: a statement cut short by its caller leaving is not memoised, even
// when the driver reports the server's cancellation (57014) rather than a context error.
func TestCoverageFloorBatch_CancelledStatementIsNotMemoised(t *testing.T) {
	a, b := floorTestPair(t, "AAA"), floorTestPair(t, "BBB")
	r := &batchFloorReader{
		delay: time.Minute, returned: make(chan struct{}, 1),
		cancelErr: errors.New("ERROR: canceling statement due to user request (SQLSTATE 57014)"),
	}
	s := floorTestServer(r, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, known := s.coverageFloorOf(ctx, coverageSet{direct: []canonical.Pair{a, b}}); known {
		t.Error("a cancelled statement read as a known floor")
	}
	<-r.returned
	// The read memoises before it gives its probe slot back.
	for len(s.coverageFloorCache.slots()) > 0 {
		time.Sleep(time.Millisecond)
	}
	for _, p := range []canonical.Pair{a, b} {
		if e, ok := s.coverageFloorCache.lookup(coverageFloorKey(p, spanAliasedBothDirections), s.coverageFloorCache.clock()); ok {
			t.Errorf("%s memoised as %+v after its caller left", p, e)
		}
	}
}

// TestCoverageFloorBatch_LeftFirstAskerDoesNotFailOthers: when the response that started a shared statement leaves, the
// responses waiting on it still read their floors.
func TestCoverageFloorBatch_LeftFirstAskerDoesNotFailOthers(t *testing.T) {
	a := floorTestPair(t, "AAA")
	floor := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	r := &batchFloorReader{floors: map[string]time.Time{a.String(): floor}, delay: 200 * time.Millisecond}
	s := floorTestServer(r, nil)
	set := coverageSet{direct: []canonical.Pair{a}}
	first, cancel := context.WithCancel(context.Background())
	firstDone := make(chan struct{})
	go func() { defer close(firstDone); s.coverageFloorOf(first, set) }()
	for st, _ := r.counts(); st == 0; st, _ = r.counts() {
		time.Sleep(time.Millisecond)
	}
	var wg sync.WaitGroup
	got := make([]bool, 5)
	for i := range got {
		wg.Add(1)
		go func() {
			defer wg.Done()
			f, known := s.coverageFloorOf(context.Background(), set)
			got[i] = known && f.Equal(floor)
		}()
	}
	time.Sleep(20 * time.Millisecond)
	cancel()
	<-firstDone
	wg.Wait()
	for i, ok := range got {
		if !ok {
			t.Errorf("waiting response %d lost its floor when the first asker left", i)
		}
	}
}

// TestCoverageFloorBatch_RepeatedFloorReadOnce: a floor a response needs twice is one lookup of one statement.
func TestCoverageFloorBatch_RepeatedFloorReadOnce(t *testing.T) {
	a := floorTestPair(t, "AAA")
	floor := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	r := &batchFloorReader{floors: map[string]time.Time{a.String(): floor}}
	f, known := floorTestServer(r, nil).coverageFloorOf(context.Background(),
		coverageSet{direct: []canonical.Pair{a, a}, derived: [][]canonical.Pair{{a}}})
	if !known || !f.Equal(floor) {
		t.Errorf("floor (%v, %v), want (%v, true)", f, known, floor)
	}
	if st, n := r.counts(); st != 1 || n != 1 {
		t.Errorf("%d statements over %d lookups, want 1 over 1", st, n)
	}
}
