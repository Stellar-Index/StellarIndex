// Package oraclestreams keeps oracle_stream_registry: one row per oracle price stream (source, contract, asset, quote), and
// reports each stream the first time any oracle source publishes it. An unmapped stream (asset or quote a `raw:` id) holds a
// ticket open until an operator acknowledges it; a mapped one is informational. A bound issuer NAV series ([IsIssuerNAV])
// shares oracle_updates but is not an oracle stream, so the registry never holds one.
//
// It is the registry's only writer. Each run reads a bounded window of oracle_updates on `ts` and inserts what is new; the
// insert's RETURNING is the set of first sightings. The first run on an empty registry seeds it from SeedLookback and
// pre-acknowledges the streams first seen before the overlap, so a deploy does not announce every stream that already exists.
package oraclestreams

import (
	"context"
	"errors"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/obs"
	"github.com/Stellar-Index/StellarIndex/internal/rwa"
	"github.com/Stellar-Index/StellarIndex/internal/storage/timescale"
)

const (
	// DefaultInterval is the run cadence: a new stream is reported within one interval of its first row landing.
	DefaultInterval = 5 * time.Minute
	// SeedLookback is how far back the first run on an empty registry reads; it also caps every later window.
	SeedLookback = 7 * 24 * time.Hour
	// Overlap re-reads the tail of the previous window: `ts` is the oracle's publication time, so a row can land after a
	// window that should have held it closed, as when the indexer catches up after an outage. Six hours covers a
	// routine indexer restart and keeps each read to a few hours of rows.
	Overlap = 6 * time.Hour
	// runTimeout bounds one run's reads and insert.
	runTimeout = 2 * time.Minute
)

// Store is the registry's storage seam (*timescale.Store).
type Store interface {
	OracleStreamsObserved(ctx context.Context, from, to time.Time) ([]timescale.OracleStream, error)
	RegisterOracleStreams(ctx context.Context, streams []timescale.OracleStream, acknowledgedAt *time.Time) ([]timescale.OracleStream, error)
	OracleStreamRegistryState(ctx context.Context) (timescale.OracleStreamRegistryState, error)
	OracleStreamFirstSeen(ctx context.Context) (map[timescale.OracleStreamKey]time.Time, error)
	ForgetOracleStreams(ctx context.Context, keys []timescale.OracleStreamKey) (int64, error)
}

// Worker runs the registry job.
type Worker struct {
	store  Store
	logger *slog.Logger
	now    func() time.Time
	// readTo is the end of the last successful window; zero before this process's first success.
	readTo time.Time
}

// Options configures [New].
type Options struct {
	// Logger is the service's structured logger; the first-sighting lines are what the runbook searches. Defaults to slog.Default.
	Logger *slog.Logger
}

// New builds a Worker.
func New(store Store, opts Options) *Worker {
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	return &Worker{store: store, logger: logger, now: func() time.Time { return time.Now().UTC() }}
}

// Run executes a run immediately, then every DefaultInterval, until ctx is cancelled.
func (w *Worker) Run(ctx context.Context) error {
	tick := time.NewTicker(DefaultInterval)
	defer tick.Stop()
	for {
		runCtx, cancel := context.WithTimeout(ctx, runTimeout)
		err := w.RunOnce(runCtx)
		cancel()
		if err != nil && ctx.Err() == nil {
			w.logger.Warn("oracle stream registry: run failed; the next run re-reads the window", "err", err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		}
	}
}

// RunOnce reads one window, records new streams and publishes the metrics. A failed run changes nothing but the error count.
func (w *Worker) RunOnce(ctx context.Context) error {
	if err := w.runOnce(ctx); err != nil {
		if !errors.Is(err, context.Canceled) {
			obs.OracleStreamRegistryRunsTotal.WithLabelValues("error").Inc()
		}
		return err
	}
	obs.OracleStreamRegistryRunsTotal.WithLabelValues("ok").Inc()
	obs.OracleStreamRegistryLastSuccessUnix.Set(float64(w.now().Unix()))
	return nil
}

func (w *Worker) runOnce(ctx context.Context) error {
	before, err := w.store.OracleStreamRegistryState(ctx)
	if err != nil {
		return err
	}
	now := w.now()
	seed := before.Rows == 0 && w.readTo.IsZero()
	from := WindowStart(now, before.LastSeen, w.readTo, seed)
	observed, err := w.store.OracleStreamsObserved(ctx, from, now)
	if err != nil {
		return err
	}
	observed = oracleStreamsOnly(observed)
	for i := range observed {
		observed[i].Mapped = Mapped(observed[i].Asset, observed[i].Quote)
	}
	var settled, fresh []timescale.OracleStream
	if seed {
		settled, fresh = SplitSeed(observed, now)
	} else {
		fresh = observed
	}
	seeded, err := w.store.RegisterOracleStreams(ctx, settled, &now)
	if err != nil {
		return err
	}
	added, err := w.store.RegisterOracleStreams(ctx, fresh, nil)
	if err != nil {
		return err
	}
	if err := w.forgetIssuerNAV(ctx); err != nil {
		return err
	}
	after, err := w.store.OracleStreamRegistryState(ctx)
	if err != nil {
		return err
	}
	if seed {
		w.logger.Info("oracle stream registry: seeded from the bounded lookback; streams first seen before the overlap are pre-acknowledged",
			"pre_acknowledged", len(seeded), "reported", len(added), "from", from, "to", now)
	}
	w.report(before, after, added)
	w.readTo = now
	return nil
}

// IsIssuerNAV reports a bound issuer NAV series: the issuer's own NAV per share, kept `raw:` so no price path reads it and
// tied to its Stellar identity by the curated binding in internal/rwa. It is not an oracle stream awaiting a mapping.
func IsIssuerNAV(st timescale.OracleStream) bool {
	return st.ContractID == "" && rwa.IsIssuerNAVStream(st.Source, st.Asset, st.Quote)
}

// oracleStreamsOnly drops the issuer NAV series from observed, in place.
func oracleStreamsOnly(observed []timescale.OracleStream) []timescale.OracleStream {
	out := observed[:0]
	for _, st := range observed {
		if !IsIssuerNAV(st) {
			out = append(out, st)
		}
	}
	return out
}

// forgetIssuerNAV deletes any issuer NAV series the registry holds, so a row registered before they were told apart stops
// counting as an unmapped stream.
func (w *Worker) forgetIssuerNAV(ctx context.Context) error {
	held, err := w.store.OracleStreamFirstSeen(ctx)
	if err != nil {
		return err
	}
	var keys []timescale.OracleStreamKey
	for k := range held {
		if IsIssuerNAV(timescale.OracleStream{Source: k.Source, ContractID: k.ContractID, Asset: k.Asset, Quote: k.Quote}) {
			keys = append(keys, k)
		}
	}
	n, err := w.store.ForgetOracleStreams(ctx, keys)
	if err != nil {
		return err
	}
	if n > 0 {
		w.logger.Info("oracle stream registry: removed issuer NAV series; they are not oracle streams", "removed", n)
	}
	return nil
}

// SplitSeed divides a seed run's streams: those first seen before now-Overlap existed before this registry and are
// pre-acknowledged; a newer one may be genuinely new (an empty registry after a restart, a re-created table) and is reported.
func SplitSeed(observed []timescale.OracleStream, now time.Time) (settled, fresh []timescale.OracleStream) {
	cut := now.Add(-Overlap)
	for _, st := range observed {
		if st.FirstTS.Before(cut) {
			settled = append(settled, st)
		} else {
			fresh = append(fresh, st)
		}
	}
	return settled, fresh
}

// report counts and logs the first sightings and sets the unmapped gauge for every registered source.
func (w *Worker) report(before, after timescale.OracleStreamRegistryState, added []timescale.OracleStream) {
	// A source's counter series exist at 0 before its first increment, so increase() sees the step from 0 to 1.
	for source := range before.UnackedUnmapped {
		obs.OracleStreamFirstSeenTotal.WithLabelValues(source, "true")
		obs.OracleStreamFirstSeenTotal.WithLabelValues(source, "false")
	}
	for _, st := range added {
		obs.OracleStreamFirstSeenTotal.WithLabelValues(st.Source, strconv.FormatBool(st.Mapped)).Inc()
		attrs := []any{
			"source", st.Source, "contract_id", st.ContractID, "asset", st.Asset, "quote", st.Quote,
			"mapped", st.Mapped, "first_seen_ledger", st.FirstLedger, "first_seen_ts", st.FirstTS,
		}
		if st.Mapped {
			w.logger.Info("oracle stream first seen", attrs...)
		} else {
			w.logger.Warn("oracle stream first seen", attrs...)
		}
	}
	// A source whose last row was removed this run is absent from after; its gauge must not keep the old count.
	for source := range before.UnackedUnmapped {
		if _, held := after.UnackedUnmapped[source]; !held {
			obs.OracleUnmappedStreams.WithLabelValues(source).Set(0)
		}
	}
	for source, n := range after.UnackedUnmapped {
		obs.OracleUnmappedStreams.WithLabelValues(source).Set(float64(n))
	}
}

// WindowStart is where a run's read of oracle_updates begins: SeedLookback back on a seed, else Overlap before the later of
// the last window's end and the registry's newest publication time (a future time counts as now), never more than
// SeedLookback back.
func WindowStart(now, lastSeen, readTo time.Time, seed bool) time.Time {
	floor := now.Add(-SeedLookback)
	if seed {
		return floor
	}
	mark := readTo
	if lastSeen.After(mark) {
		mark = lastSeen
	}
	if mark.After(now) {
		mark = now
	}
	if start := mark.Add(-Overlap); start.After(floor) {
		return start
	}
	return floor
}

// Mapped reports whether neither leg is a `raw:` id; it is the definition migration 0242's CHECK pins.
func Mapped(asset, quote string) bool {
	return !strings.HasPrefix(asset, "raw:") && !strings.HasPrefix(quote, "raw:")
}
