package v1

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/canonical"
)

// flightFloorReader answers EarliestBucket from floors (absent when missing, an error when listed in failing) after delay,
// counting reads per pair and the most in flight at once.
type flightFloorReader struct {
	erroringCoverageFloorReader
	delay   time.Duration
	floors  map[string]time.Time
	failing map[string]bool

	mu                  sync.Mutex
	calls               map[string]int
	inFlight, maxFlight int
}

func (r *flightFloorReader) EarliestBucket(ctx context.Context, p canonical.Pair, _ string, _, _ time.Time) (time.Time, bool, error) {
	r.mu.Lock()
	if r.calls == nil {
		r.calls = map[string]int{}
	}
	r.calls[p.String()]++
	r.inFlight++
	r.maxFlight = max(r.maxFlight, r.inFlight)
	r.mu.Unlock()
	defer func() { r.mu.Lock(); r.inFlight--; r.mu.Unlock() }()
	select {
	case <-time.After(r.delay):
	case <-ctx.Done():
		return time.Time{}, false, ctx.Err()
	}
	if r.failing[p.String()] {
		return time.Time{}, false, errors.New("prices_1d unavailable")
	}
	f, ok := r.floors[p.String()]
	return f, ok, nil
}

func (r *flightFloorReader) callsFor(p canonical.Pair) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.calls[p.String()]
}

// floorTestPair is the classic asset code (one test issuer) against fiat:USD.
func floorTestPair(t *testing.T, code string) canonical.Pair {
	t.Helper()
	b, err := canonical.ParseAsset(code + "-GA5ZSEJYB37JRC5AVCIA5MOP4RHTM335X2KGX3IHOJAPP5RE34K4KZVN")
	if err != nil {
		t.Fatal(err)
	}
	q, err := canonical.ParseAsset("fiat:USD")
	if err != nil {
		t.Fatal(err)
	}
	p, err := canonical.NewPair(b, q)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func floorTestServer(r CoverageFloorReader, now func() time.Time) *Server {
	return &Server{
		Options:            Options{CoverageFloor: r},
		logger:             slog.New(slog.DiscardHandler),
		coverageFloorCache: &coverageFloorCache{entries: map[string]coverageFloorEntry{}, now: now},
	}
}

// TestCoverageFloor_ConcurrentColdProbesShareOneRead: cold chart builds asking the same floor at once read it once.
func TestCoverageFloor_ConcurrentColdProbesShareOneRead(t *testing.T) {
	pair := floorTestPair(t, "AAA")
	day := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	r := &flightFloorReader{delay: 50 * time.Millisecond, floors: map[string]time.Time{pair.String(): day}}
	s := floorTestServer(r, nil)
	const n = 20
	var wg sync.WaitGroup
	floors := make([]time.Time, n)
	outcomes := make([]coverageFloorOutcome, n)
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			floors[i], outcomes[i] = s.coverageFloor(context.Background(), pair, spanAliasedBothDirections)
		}()
	}
	wg.Wait()
	if got := r.callsFor(pair); got != 1 {
		t.Errorf("%d concurrent probes read the floor %d times, want 1", n, got)
	}
	for i := range n {
		if outcomes[i] != coverageFloorFound || !floors[i].Equal(day) {
			t.Errorf("probe %d: %v %v, want found %v", i, outcomes[i], floors[i], day)
		}
	}
}

// TestCoverageFloor_LeftLeaderDoesNotFailFollowers: a probe whose first asker leaves is not cached, and an asker that joined it
// reads the floor itself rather than reporting the leader's cancellation as its own failure. The follower joins while the
// leader's read is held, so it shares that read (one read in flight when the leader leaves) and then needs its own.
func TestCoverageFloor_LeftLeaderDoesNotFailFollowers(t *testing.T) {
	pair := floorTestPair(t, "AAA")
	day := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	r := &flightFloorReader{delay: 200 * time.Millisecond, floors: map[string]time.Time{pair.String(): day}}
	s := floorTestServer(r, nil)
	leaderCtx, leave := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); s.coverageFloor(leaderCtx, pair, spanAliasedBothDirections) }()
	for r.callsFor(pair) == 0 {
		time.Sleep(time.Millisecond)
	}
	followed := make(chan struct{})
	var f time.Time
	var outcome coverageFloorOutcome
	go func() {
		defer close(followed)
		f, outcome = s.coverageFloor(context.Background(), pair, spanAliasedBothDirections)
	}()
	time.Sleep(50 * time.Millisecond)
	if got := r.callsFor(pair); got != 1 {
		t.Fatalf("the follower read the floor itself (%d reads) instead of joining the leader's", got)
	}
	leave()
	<-done
	<-followed
	if outcome != coverageFloorFound || !f.Equal(day) {
		t.Errorf("follower got %v %v after its leader left, want found %v", outcome, f, day)
	}
	if got := r.callsFor(pair); got != 2 {
		t.Errorf("%d reads, want the leader's cut-short one and the follower's own", got)
	}
}

// TestCoverageFloor_ProcessWideLimit: concurrent empty answers across many requests never hold more than
// [coverageFloorProbeLimit] lookups in flight.
func TestCoverageFloor_ProcessWideLimit(t *testing.T) {
	r := &flightFloorReader{delay: 30 * time.Millisecond}
	s := floorTestServer(r, nil)
	var wg sync.WaitGroup
	for i := range 12 {
		var direct []canonical.Pair
		for j := range 4 {
			direct = append(direct, floorTestPair(t, fmt.Sprintf("C%dX%d", i, j)))
		}
		wg.Add(1)
		go func() { defer wg.Done(); s.coverageFloorOf(context.Background(), coverageSet{direct: direct}) }()
	}
	wg.Wait()
	if r.maxFlight > coverageFloorProbeLimit {
		t.Errorf("%d lookups in flight across requests, want at most %d", r.maxFlight, coverageFloorProbeLimit)
	}
}

// TestCoverageFloor_NoSlotInTimeIsFailed: a lookup that cannot get a slot before its deadline is failed (coverage unknown),
// never absent, and is not cached as a fact about the pair.
func TestCoverageFloor_NoSlotInTimeIsFailed(t *testing.T) {
	pair := floorTestPair(t, "AAA")
	r := &flightFloorReader{}
	s := floorTestServer(r, nil)
	gate := s.coverageFloorCache.slots()
	for range cap(gate) {
		gate <- struct{}{}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if _, outcome := s.coverageFloor(ctx, pair, spanAliasedBothDirections); outcome != coverageFloorFailed {
		t.Errorf("outcome %v with every slot held, want failed", outcome)
	}
	if r.callsFor(pair) != 0 {
		t.Error("read the floor without a slot")
	}
	if _, ok := s.coverageFloorCache.lookup(coverageFloorKey(pair, spanAliasedBothDirections), time.Now()); ok {
		t.Error("a lookup that never ran was cached")
	}
}

// panickingFloorReader panics on every lookup.
type panickingFloorReader struct{ erroringCoverageFloorReader }

func (panickingFloorReader) EarliestBucket(context.Context, canonical.Pair, string, time.Time, time.Time) (time.Time, bool, error) {
	panic("floor reader exploded")
}

// TestCoverageFloorOf_PanicIsUnknown: a lookup that panics leaves the floor unknown, never a found zero floor.
func TestCoverageFloorOf_PanicIsUnknown(t *testing.T) {
	s := floorTestServer(panickingFloorReader{}, nil)
	if f, known := s.coverageFloorOf(context.Background(), coverageSet{direct: []canonical.Pair{floorTestPair(t, "AAA")}}); known {
		t.Errorf("a panicked lookup read as known floor %v", f)
	}
}

// TestCoverageFloorOf_StopsAfterAFailure: once one lookup has failed the floor is unknown, so no further lookups start.
func TestCoverageFloorOf_StopsAfterAFailure(t *testing.T) {
	var direct []canonical.Pair
	failing := map[string]bool{}
	for j := range 12 {
		p := floorTestPair(t, fmt.Sprintf("F%d", j))
		direct, failing[p.String()] = append(direct, p), true
	}
	r := &flightFloorReader{failing: failing}
	s := floorTestServer(r, nil)
	if _, known := s.coverageFloorOf(context.Background(), coverageSet{direct: direct}); known {
		t.Fatal("failed lookups read as known")
	}
	total := 0
	for _, p := range direct {
		total += r.callsFor(p)
	}
	if total > coverageFloorProbeParallel {
		t.Errorf("%d lookups ran after the first failure, want at most the %d already in flight", total, coverageFloorProbeParallel)
	}
}

// TestCoverageFloorOf_ProbesASetInParallel: a set's distinct floors are read concurrently, within the probe bound, so a cold
// fiat-quoted chart waits about one probe per [coverageFloorProbeParallel] rather than one per pair.
func TestCoverageFloorOf_ProbesASetInParallel(t *testing.T) {
	const delay = 60 * time.Millisecond
	var direct []canonical.Pair
	for _, code := range []string{"AAA", "BBB", "CCC", "DDD", "EEE", "FFF"} {
		direct = append(direct, floorTestPair(t, code))
	}
	r := &flightFloorReader{delay: delay}
	s := floorTestServer(r, nil)
	start := time.Now()
	if _, known := s.coverageFloorOf(context.Background(), coverageSet{direct: direct}); known {
		t.Error("a set with no floors read as known")
	}
	if took := time.Since(start); took >= time.Duration(len(direct)-1)*delay {
		t.Errorf("six probes took %v, want them overlapped", took)
	}
	if r.maxFlight > coverageFloorProbeParallel {
		t.Errorf("%d probes in flight, want at most %d", r.maxFlight, coverageFloorProbeParallel)
	}
	for _, p := range direct {
		if got := r.callsFor(p); got != 1 {
			t.Errorf("%s read %d times, want 1", p, got)
		}
	}
}

// TestCoverageFloorOf_FoldUnchanged: the parallel read folds exactly as the serial one did. Direct floors take the earliest;
// a derived series the latest of its legs, and only when every leg has one; any failed probe makes the floor unknown.
func TestCoverageFloorOf_FoldUnchanged(t *testing.T) {
	a, b, c := floorTestPair(t, "AAA"), floorTestPair(t, "BBB"), floorTestPair(t, "CCC")
	d1, d2, d3 := time.Date(2019, 1, 1, 0, 0, 0, 0, time.UTC), time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC),
		time.Date(2021, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name    string
		floors  map[string]time.Time
		failing map[string]bool
		set     coverageSet
		want    time.Time
		known   bool
	}{
		{
			"covered: earliest direct",
			map[string]time.Time{a.String(): d2, b.String(): d1},
			nil,
			coverageSet{direct: []canonical.Pair{a, b, c}},
			d1, true,
		},
		{"uncovered: every probe absent", nil, nil, coverageSet{direct: []canonical.Pair{a, b}}, time.Time{}, false},
		{
			"probe error: unknown though another found",
			map[string]time.Time{a.String(): d1},
			map[string]bool{b.String(): true},
			coverageSet{direct: []canonical.Pair{a, b}},
			time.Time{},
			false,
		},
		{
			"derived: latest leg",
			map[string]time.Time{b.String(): d1, c.String(): d3},
			nil,
			coverageSet{direct: []canonical.Pair{a}, derived: [][]canonical.Pair{{b, c}}},
			d3, true,
		},
		{
			"derived: a leg absent drops the series",
			map[string]time.Time{a.String(): d2, b.String(): d1},
			nil,
			coverageSet{direct: []canonical.Pair{a}, derived: [][]canonical.Pair{{b, c}}},
			d2, true,
		},
		{
			"derived: a leg failing is unknown",
			map[string]time.Time{a.String(): d2, b.String(): d1},
			map[string]bool{c.String(): true},
			coverageSet{direct: []canonical.Pair{a}, derived: [][]canonical.Pair{{b, c}}},
			time.Time{},
			false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := floorTestServer(&flightFloorReader{floors: tc.floors, failing: tc.failing}, nil)
			got, known := s.coverageFloorOf(context.Background(), tc.set)
			if known != tc.known || !got.Equal(tc.want) {
				t.Errorf("floor %v known %v, want %v %v", got, known, tc.want, tc.known)
			}
		})
	}
}

// TestCoverageFloor_FreshnessBound: a found or absent floor is reused for [coverageFloorTTL] and read again once it passes; a
// failed probe for [coverageFloorFailedTTL].
func TestCoverageFloor_FreshnessBound(t *testing.T) {
	found, failing := floorTestPair(t, "AAA"), floorTestPair(t, "BBB")
	var mu sync.Mutex
	clock := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	now := func() time.Time { mu.Lock(); defer mu.Unlock(); return clock }
	at := func(d time.Duration) {
		mu.Lock()
		defer mu.Unlock()
		clock = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC).Add(d)
	}
	r := &flightFloorReader{
		floors: map[string]time.Time{found.String(): time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)}, failing: map[string]bool{failing.String(): true},
	}
	s := floorTestServer(r, now)
	ask := func(p canonical.Pair) { s.coverageFloor(context.Background(), p, spanAliasedBothDirections) }
	for _, step := range []struct {
		at                 time.Duration
		wantFound, wantBad int
	}{
		{0, 1, 1},
		{coverageFloorFailedTTL - time.Second, 1, 1},
		{coverageFloorFailedTTL, 1, 2},
		{coverageFloorTTL - time.Second, 1, 3},
		{coverageFloorTTL, 2, 3},
	} {
		at(step.at)
		ask(found)
		ask(failing)
		if got, bad := r.callsFor(found), r.callsFor(failing); got != step.wantFound || bad != step.wantBad {
			t.Errorf("at +%v: found read %d, failing read %d; want %d, %d", step.at, got, bad, step.wantFound, step.wantBad)
		}
	}
}
