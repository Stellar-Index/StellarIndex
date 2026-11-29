package oraclestreams

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/Stellar-Index/StellarIndex/internal/obs"
	"github.com/Stellar-Index/StellarIndex/internal/storage/timescale"
)

type key struct{ source, contract, asset, quote string }

type registryRow struct {
	timescale.OracleStream
	acked bool
}

// fakeStore models the registry's ON CONFLICT DO NOTHING contract over the full (source, contract, asset, quote) key.
type fakeStore struct {
	published []timescale.OracleStream
	rows      map[key]*registryRow
	reads     [][2]time.Time
	failRead  error
}

func newFakeStore() *fakeStore { return &fakeStore{rows: map[key]*registryRow{}} }

func (f *fakeStore) publish(source, contract, asset, quote string, at time.Time) {
	f.published = append(f.published, timescale.OracleStream{
		Source: source, ContractID: contract, Asset: asset, Quote: quote,
		FirstLedger: 100, FirstTS: at, LastTS: at,
	})
}

func (f *fakeStore) OracleStreamsObserved(_ context.Context, from, to time.Time) ([]timescale.OracleStream, error) {
	if f.failRead != nil {
		return nil, f.failRead
	}
	f.reads = append(f.reads, [2]time.Time{from, to})
	var out []timescale.OracleStream
	for _, p := range f.published {
		if !p.FirstTS.Before(from) && p.FirstTS.Before(to) {
			out = append(out, p)
		}
	}
	return out, nil
}

func (f *fakeStore) RegisterOracleStreams(_ context.Context, streams []timescale.OracleStream, ack *time.Time) ([]timescale.OracleStream, error) {
	var added []timescale.OracleStream
	for _, st := range streams {
		k := key{st.Source, st.ContractID, st.Asset, st.Quote}
		if r, ok := f.rows[k]; ok {
			if st.LastTS.After(r.LastTS) {
				r.LastTS = st.LastTS
			}
			continue
		}
		f.rows[k] = &registryRow{OracleStream: st, acked: ack != nil}
		added = append(added, st)
	}
	return added, nil
}

func (f *fakeStore) OracleStreamRegistryState(context.Context) (timescale.OracleStreamRegistryState, error) {
	st := timescale.OracleStreamRegistryState{UnackedUnmapped: map[string]int{}}
	for k, r := range f.rows {
		st.Rows++
		if r.LastTS.After(st.LastSeen) {
			st.LastSeen = r.LastTS
		}
		if !r.Mapped && !r.acked {
			st.UnackedUnmapped[k.source]++
		} else if _, ok := st.UnackedUnmapped[k.source]; !ok {
			st.UnackedUnmapped[k.source] = 0
		}
	}
	return st, nil
}

func newTestWorker(store Store, now *time.Time) *Worker {
	w := New(store, Options{Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	w.now = func() time.Time { return *now }
	return w
}

func firstSeen(source, mapped string) float64 {
	return testutil.ToFloat64(obs.OracleStreamFirstSeenTotal.WithLabelValues(source, mapped))
}

func unmapped(source string) float64 {
	return testutil.ToFloat64(obs.OracleUnmappedStreams.WithLabelValues(source))
}

func mustRun(t *testing.T, w *Worker) {
	t.Helper()
	if err := w.RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
}

var t0 = time.Date(2026, 7, 24, 12, 0, 0, 0, time.UTC)

func TestRunOnce_SeedRecordsEveryStreamPreAcknowledgedAndReportsNothing(t *testing.T) {
	const src = "seed-src"
	f := newFakeStore()
	f.publish(src, "CREDSTONE", "crypto:BTC", "fiat:USD", t0.Add(-48*time.Hour))
	f.publish(src, "CREDSTONE", "raw:USPC", "fiat:USD", t0.Add(-24*time.Hour))
	f.publish(src, "CREDSTONE", "crypto:ETH", "fiat:USD", t0.Add(-8*24*time.Hour)) // outside the lookback
	now := t0
	mustRun(t, newTestWorker(f, &now))

	if len(f.rows) != 2 {
		t.Fatalf("seed registered %d streams, want the 2 inside the 7-day lookback", len(f.rows))
	}
	for k, r := range f.rows {
		if !r.acked {
			t.Errorf("seeded stream %v is not acknowledged", k)
		}
	}
	if got := f.reads[0][0]; !got.Equal(t0.Add(-SeedLookback)) {
		t.Errorf("seed read from %s, want %s", got, t0.Add(-SeedLookback))
	}
	if firstSeen(src, "true") != 0 || firstSeen(src, "false") != 0 {
		t.Errorf("seed counted first sightings: mapped=%v unmapped=%v", firstSeen(src, "true"), firstSeen(src, "false"))
	}
	if got := unmapped(src); got != 0 {
		t.Errorf("unmapped gauge after a seed = %v, want 0 (seeded raw rows are acknowledged)", got)
	}
}

func TestRunOnce_NewStreamsAfterTheSeed(t *testing.T) {
	const src = "redstone-new"
	f := newFakeStore()
	f.publish(src, "CA526Y", "crypto:BTC", "fiat:USD", t0.Add(-12*time.Hour))
	now := t0
	w := newTestWorker(f, &now)
	mustRun(t, w)

	// One provider adds a mapped feed, two unmapped feeds and the same mapped pair on a second contract.
	now = t0.Add(DefaultInterval)
	f.publish(src, "CA526Y", "crypto:SOL", "fiat:USD", t0.Add(time.Minute))
	f.publish(src, "CA526Y", "raw:USPC", "fiat:USD", t0.Add(2*time.Minute))
	f.publish(src, "CA526Y", "raw:SolvBTC.BBN_FUNDAMENTAL/USD", "fiat:USD", t0.Add(2*time.Minute))
	f.publish(src, "CBMGLK", "crypto:BTC", "fiat:USD", t0.Add(3*time.Minute))
	mustRun(t, w)

	if got := firstSeen(src, "true"); got != 2 {
		t.Errorf("mapped first sightings = %v, want 2 (SOL, and BTC on the second contract)", got)
	}
	if got := firstSeen(src, "false"); got != 2 {
		t.Errorf("unmapped first sightings = %v, want 2", got)
	}
	if got := unmapped(src); got != 2 {
		t.Errorf("unmapped gauge = %v, want 2 for the one source", got)
	}

	// Acknowledging clears the gauge on the next run; a stream already held is never counted again.
	for _, r := range f.rows {
		r.acked = true
	}
	now = now.Add(DefaultInterval)
	mustRun(t, w)
	if got := unmapped(src); got != 0 {
		t.Errorf("unmapped gauge after acknowledge = %v, want 0", got)
	}
	if got := firstSeen(src, "true") + firstSeen(src, "false"); got != 4 {
		t.Errorf("first sightings after a re-read of the same streams = %v, want still 4", got)
	}
}

func TestRunOnce_RawQuoteIsUnmapped(t *testing.T) {
	const src = "band-rawquote"
	f := newFakeStore()
	f.publish(src, "CBAND", "crypto:BTC", "fiat:USD", t0.Add(-12*time.Hour))
	now := t0
	w := newTestWorker(f, &now)
	mustRun(t, w)

	now = t0.Add(DefaultInterval)
	f.publish(src, "CBAND", "crypto:BTC", "raw:ZZZ", t0.Add(time.Minute))
	mustRun(t, w)
	if got := firstSeen(src, "false"); got != 1 {
		t.Errorf("a raw quote's first sighting counted as mapped: unmapped=%v mapped=%v", got, firstSeen(src, "true"))
	}
	if got := unmapped(src); got != 1 {
		t.Errorf("unmapped gauge = %v, want 1", got)
	}
}

func TestRunOnce_FailureCountsAnErrorAndKeepsTheLastSuccess(t *testing.T) {
	f := newFakeStore()
	f.failRead = errors.New("connection refused")
	now := t0
	w := newTestWorker(f, &now)
	obs.OracleStreamRegistryLastSuccessUnix.Set(1)
	before := testutil.ToFloat64(obs.OracleStreamRegistryRunsTotal.WithLabelValues("error"))
	if err := w.RunOnce(context.Background()); err == nil {
		t.Fatal("RunOnce returned nil on a failed read")
	}
	if got := testutil.ToFloat64(obs.OracleStreamRegistryRunsTotal.WithLabelValues("error")) - before; got != 1 {
		t.Errorf("error runs grew by %v, want 1", got)
	}
	if got := testutil.ToFloat64(obs.OracleStreamRegistryLastSuccessUnix); got != 1 {
		t.Errorf("last success moved to %v on a failed run", got)
	}

	// The failed run left the process unseeded, so the first good run still seeds silently.
	f.failRead = nil
	f.publish("fail-src", "", "raw:NEW", "fiat:USD", t0.Add(-12*time.Hour))
	mustRun(t, w)
	if firstSeen("fail-src", "false") != 0 || !f.rows[key{"fail-src", "", "raw:NEW", "fiat:USD"}].acked {
		t.Error("the first successful run after a failure did not seed")
	}
	if got := testutil.ToFloat64(obs.OracleStreamRegistryLastSuccessUnix); got != float64(t0.Unix()) {
		t.Errorf("last success = %v, want %d", got, t0.Unix())
	}
}

func TestRunOnce_SeedReportsARecentUnmappedStream(t *testing.T) {
	const src = "seed-recent"
	f := newFakeStore()
	f.publish(src, "CREFL", "crypto:BTC", "fiat:USD", t0.Add(-2*24*time.Hour))
	f.publish(src, "CREFL", "raw:BRANDNEW", "fiat:USD", t0.Add(-10*time.Minute))
	now := t0
	mustRun(t, newTestWorker(f, &now))

	if !f.rows[key{src, "CREFL", "crypto:BTC", "fiat:USD"}].acked {
		t.Error("a stream first seen two days ago was not pre-acknowledged")
	}
	if f.rows[key{src, "CREFL", "raw:BRANDNEW", "fiat:USD"}].acked {
		t.Error("a stream first seen inside the overlap was pre-acknowledged; it may be genuinely new")
	}
	if got := firstSeen(src, "false"); got != 1 {
		t.Errorf("unmapped first sightings on the seed = %v, want 1", got)
	}
	if got := unmapped(src); got != 1 {
		t.Errorf("unmapped gauge = %v, want 1", got)
	}
}

// An empty lookback at the first deploy seeds nothing; after a restart the registry is still empty, so the next run is a
// seed again, and a stream that appeared in between must still be reported.
func TestRunOnce_EmptyLookbackThenRestartReportsTheNewStream(t *testing.T) {
	const src = "empty-restart"
	f := newFakeStore()
	now := t0
	mustRun(t, newTestWorker(f, &now))
	if len(f.rows) != 0 {
		t.Fatalf("empty lookback registered %d rows", len(f.rows))
	}

	now = t0.Add(time.Hour)
	f.publish(src, "", "raw:FRESH", "fiat:USD", t0.Add(50*time.Minute))
	mustRun(t, newTestWorker(f, &now))
	if f.rows[key{src, "", "raw:FRESH", "fiat:USD"}].acked {
		t.Error("a stream that appeared after an empty seed was pre-acknowledged by the restart's seed")
	}
	if got := unmapped(src); got != 1 {
		t.Errorf("unmapped gauge = %v, want 1", got)
	}
}

func TestWindowStart(t *testing.T) {
	now := t0
	cases := []struct {
		name             string
		lastSeen, readTo time.Time
		seed             bool
		want             time.Time
	}{
		{"seed reads the whole lookback", time.Time{}, time.Time{}, true, now.Add(-SeedLookback)},
		{"restart resumes Overlap before the newest publication", now.Add(-10 * time.Minute), time.Time{}, false, now.Add(-10*time.Minute - Overlap)},
		{"the last window's end wins when later", now.Add(-8 * time.Hour), now.Add(-5 * time.Minute), false, now.Add(-5*time.Minute - Overlap)},
		{"a long outage is capped at the lookback", now.Add(-30 * 24 * time.Hour), time.Time{}, false, now.Add(-SeedLookback)},
		{"a future publication time counts as now", now.Add(48 * time.Hour), time.Time{}, false, now.Add(-Overlap)},
	}
	for _, c := range cases {
		if got := WindowStart(now, c.lastSeen, c.readTo, c.seed); !got.Equal(c.want) {
			t.Errorf("%s: WindowStart = %s, want %s", c.name, got, c.want)
		}
	}
}

func TestMapped(t *testing.T) {
	cases := []struct {
		asset, quote string
		want         bool
	}{
		{"crypto:XLM", "fiat:USD", true},
		{"USDC-GA5ZSEJYB37JRC5AVCIA5MOP4RHTM335X2KGX3IHOJAPP5RE34K4KZVN", "native", true},
		{"raw:USPC", "fiat:USD", false},
		{"crypto:BTC", "raw:ZZZ", false},
		{"crypto:RAW", "fiat:USD", true},
	}
	for _, c := range cases {
		if got := Mapped(c.asset, c.quote); got != c.want {
			t.Errorf("Mapped(%q, %q) = %v, want %v", c.asset, c.quote, got, c.want)
		}
	}
}
