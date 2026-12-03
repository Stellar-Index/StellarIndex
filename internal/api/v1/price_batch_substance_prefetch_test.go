package v1_test

import (
	"context"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	v1 "github.com/Stellar-Index/StellarIndex/internal/api/v1"
	"github.com/Stellar-Index/StellarIndex/internal/canonical"
	"github.com/Stellar-Index/StellarIndex/internal/pricingguard"
	"github.com/Stellar-Index/StellarIndex/internal/storage/timescale"
)

// thinSetStore is a thinStore with the one-statement form, each key answered as its single read would be.
type thinSetStore struct {
	thinStore
	grouped *atomic.Int64
}

func (s thinSetStore) PairMarketSubstanceSet(
	_ context.Context, reads []timescale.SubstanceRead, _ time.Duration,
) ([]timescale.KeyResult[timescale.MarketSubstance], error) {
	s.grouped.Add(1)
	uncounted := s.thinStore
	uncounted.calls = nil
	out := make([]timescale.KeyResult[timescale.MarketSubstance], len(reads))
	for i, r := range reads {
		out[i].Value = uncounted.measure(r.Bases, r.Quotes)
	}
	return out, nil
}

// substanceOptions is spec's server behind a substance gate that withholds every other id, with or without the one-statement form.
func substanceOptions(t *testing.T, spec eqSpec, oneStatement bool) (o v1.Options, singles, grouped *atomic.Int64) {
	t.Helper()
	o = pfOptions(t, spec, newPfStats(pfOK))
	thin := map[string]bool{}
	for i, id := range spec.ids {
		if a, err := canonical.ParseAsset(id); err == nil && i%2 == 1 {
			thin[a.String()] = true
		}
	}
	singles, grouped = new(atomic.Int64), new(atomic.Int64)
	store := thinStore{thin: thin, pairs: map[string]bool{}, calls: singles}
	var s pricingguard.SubstanceStore = store
	if oneStatement {
		s = thinSetStore{thinStore: store, grouped: grouped}
	}
	o.Substance = pricingguard.NewSubstanceGate(s, pricingguard.SubstanceGateOptions{})
	return o, singles, grouped
}

// Every golden batch answers byte-identically whether its substance verdicts were measured one pair at a time or in the
// planner's one statement, and a planned batch measures no pair on its own.
func TestPriceBatchPrefetch_SubstanceVerdictsComeFromOneStatement(t *testing.T) {
	var planned, measured int64
	answered := 0
	for _, spec := range eqSpecs() {
		t.Run(spec.name, func(t *testing.T) {
			for _, req := range eqGoldenRequests(spec) {
				req = pfPadded(req)
				single, singleReads, _ := substanceOptions(t, spec, false)
				one, stray, grouped := substanceOptions(t, spec, true)
				if m := batchEnvelopeMismatch(t, v1.New(single).Handler(), v1.New(one).Handler(), req); m != "" {
					t.Errorf("%+v: grouped verdicts differ: %s", req, m)
				}
				measured += singleReads.Load()
				planned += grouped.Load()
				// A batch that fails on an id is planned for nothing, as before.
				if status, _, _ := eqDoBatch(t, v1.New(single).Handler(), req); status != http.StatusOK {
					continue
				}
				answered++
				if n := stray.Load(); n != 0 {
					t.Errorf("%+v: %d pairs measured one at a time behind a planned batch (%d without the planner)", req, n, singleReads.Load())
				}
			}
		})
	}
	if planned == 0 || measured == 0 || answered == 0 {
		t.Errorf("%d grouped reads, %d single reads without the planner, %d answered batches; the fixtures must exercise the gate", planned, measured, answered)
	}
}
