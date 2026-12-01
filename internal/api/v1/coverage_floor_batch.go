package v1

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/canonical"
	"github.com/Stellar-Index/StellarIndex/internal/obs"
	"github.com/Stellar-Index/StellarIndex/internal/worker"
)

// CoverageFloorLookup is one floor of a [CoverageFloorBatchReader] batch: AsStored matches EarliestBucketAsStored,
// LiteralQuote EarliestBucketLiteralQuote, neither EarliestBucket.
type CoverageFloorLookup struct {
	Pair                   canonical.Pair
	AsStored, LiteralQuote bool
}

// CoverageFloorResult is one lookup's floor, and whether there is one.
type CoverageFloorResult struct {
	Floor time.Time
	Found bool
}

// CoverageFloorBatchReader answers many floors in one statement, each exactly as its single [CoverageFloorReader] read would;
// result i is lookup i's. A [CoverageFloorReader] that implements it has a response's uncached floors read in one statement.
type CoverageFloorBatchReader interface {
	EarliestBuckets(ctx context.Context, lookups []CoverageFloorLookup, granularity string, from, to time.Time) ([]CoverageFloorResult, error)
}

// probeCoverageBatch fills results (pre-set failed) for pairs: memoised floors from the memo, the rest from one batched
// statement shared with any response asking the same floors at once.
func (s *Server) probeCoverageBatch(
	ctx context.Context, batch CoverageFloorBatchReader, pairs []canonical.Pair, span coverageProbeSpan, results []coverageFloorProbeResult,
) {
	keys := make([]string, len(pairs))
	need := map[string]canonical.Pair{}
	now := s.coverageFloorCache.clock()
	for i, p := range pairs {
		keys[i] = coverageFloorKey(p, span)
		if e, ok := s.coverageFloorCache.lookup(keys[i], now); ok {
			obs.APICoverageFloorProbesTotal.WithLabelValues("hit").Inc()
			results[i] = coverageFloorProbeResult{floor: e.floor, outcome: e.outcome, finished: true}
			continue
		}
		need[keys[i]] = p
	}
	if len(need) == 0 {
		return
	}
	answers := s.coverageFloorBatch(ctx, batch, need, span)
	for i, k := range keys {
		if a, ok := answers[k]; ok {
			results[i] = a
		}
	}
}

// coverageFloorBatch reads the floors of need through one flight keyed by the set, so concurrent responses asking the same
// floors share one statement; a follower whose shared statement was cut short by its first asker leaving reads them itself.
func (s *Server) coverageFloorBatch(
	ctx context.Context, batch CoverageFloorBatchReader, need map[string]canonical.Pair, span coverageProbeSpan,
) map[string]coverageFloorProbeResult {
	keys := slices.Sorted(maps.Keys(need))
	flightKey := "batch\x00" + strings.Join(keys, "\x01")
	ch := s.coverageFloorCache.flight.DoChan(flightKey, func() (v any, _ error) {
		// DoChan re-panics a panic on a goroutine of its own, which would stop the process: a panicked read learned nothing.
		defer func() {
			if p := recover(); p != nil {
				worker.Report(s.logger, "api-coverage-floor-batch", p)
				v = coverageFloorBatchResult{}
			}
		}()
		return s.readCoverageFloorBatch(ctx, batch, keys, need, span), nil
	})
	select {
	case res := <-ch:
		r, _ := res.Val.(coverageFloorBatchResult)
		if !r.finished && res.Shared && ctx.Err() == nil {
			return s.readCoverageFloorBatch(ctx, batch, keys, need, span).floors
		}
		return r.floors
	case <-ctx.Done():
		return nil
	}
}

// coverageFloorBatchResult is one batched read through the flight; finished is false when it learned nothing (a context
// error, no slot in time, a panic).
type coverageFloorBatchResult struct {
	floors   map[string]coverageFloorProbeResult
	finished bool
}

// readCoverageFloorBatch reads, in one statement under one of the process's probe slots, every floor of keys the memo still
// lacks, and memoises each: found and absent for [coverageFloorTTL], every floor failed for [coverageFloorFailedTTL] when the
// statement fails. One that ends on a context error is not memoised.
func (s *Server) readCoverageFloorBatch(
	ctx context.Context, batch CoverageFloorBatchReader, keys []string, need map[string]canonical.Pair, span coverageProbeSpan,
) coverageFloorBatchResult {
	out := coverageFloorBatchResult{floors: make(map[string]coverageFloorProbeResult, len(keys)), finished: true}
	now := s.coverageFloorCache.clock()
	var missing []string
	for _, k := range keys {
		if e, ok := s.coverageFloorCache.lookup(k, now); ok {
			out.floors[k] = coverageFloorProbeResult{floor: e.floor, outcome: e.outcome, finished: true}
			continue
		}
		missing = append(missing, k)
	}
	if len(missing) == 0 {
		return out
	}
	gate := s.coverageFloorCache.slots()
	select {
	case gate <- struct{}{}:
		defer func() { <-gate }()
	case <-ctx.Done():
		obs.APICoverageFloorProbesTotal.WithLabelValues("error").Add(float64(len(missing)))
		return coverageFloorBatchResult{}
	}
	lookups := make([]CoverageFloorLookup, len(missing))
	for i, k := range missing {
		lookups[i] = CoverageFloorLookup{Pair: need[k], AsStored: span == spanAliasedAsStored, LiteralQuote: span == spanLiteralQuote}
	}
	got, err := batch.EarliestBuckets(ctx, lookups, coverageFloorGranularity, coverageFloorEpoch, now)
	if err == nil && len(got) != len(lookups) {
		err = errors.New("v1: coverage floor batch answered the wrong number of lookups")
	}
	if err != nil {
		obs.APICoverageFloorProbesTotal.WithLabelValues("error").Add(float64(len(missing)))
		// A driver can report the caller leaving as the server's cancellation (57014), not a context error.
		if ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return coverageFloorBatchResult{}
		}
		s.logger.Warn("coverage-floor batch failed", "err", err, "floors", len(missing), "span", span.String())
		for _, k := range missing {
			s.coverageFloorCache.store(k, coverageFloorEntry{outcome: coverageFloorFailed, expires: now.Add(coverageFloorFailedTTL)}, now)
			out.floors[k] = coverageFloorProbeResult{outcome: coverageFloorFailed, finished: true}
		}
		return out
	}
	for i, k := range missing {
		outcome, result := coverageFloorAbsent, "absent"
		if got[i].Found {
			outcome, result = coverageFloorFound, "found"
		}
		obs.APICoverageFloorProbesTotal.WithLabelValues(result).Inc()
		s.coverageFloorCache.store(k, coverageFloorEntry{floor: got[i].Floor, outcome: outcome, expires: now.Add(coverageFloorTTL)}, now)
		out.floors[k] = coverageFloorProbeResult{floor: got[i].Floor, outcome: outcome, finished: true}
	}
	return out
}
