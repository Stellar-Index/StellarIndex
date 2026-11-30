package forex

import (
	"context"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/obs"
)

// PrimaryProvider is the worker's primary FX feed: the tip snapshot, its trailing history, the display names and the fixings it
// appends to fx_fixings. Standby feeds stay [RateProvider]s.
type PrimaryProvider interface {
	// Name is the source label stamped on fx_quotes rows, fixings and metrics.
	Name() string
	LatestUSDRates(ctx context.Context) (map[string]float64, time.Time, error)
	HistoricalUSDRates(ctx context.Context, date string) (map[string]float64, time.Time, error)
	CurrencyNames(ctx context.Context) (map[string]string, error)
	// FixingCandidates returns the gated bars of ticker a live cycle at now may insert, and the bars the gate refused.
	FixingCandidates(ctx context.Context, ticker string, now time.Time) (accepted, refused []FXBar, err error)
}

// massiveProvider is the hourly vendor feed behind [Client].
type massiveProvider struct {
	c *Client
}

func (m massiveProvider) Name() string { return fxSource }

func (m massiveProvider) LatestUSDRates(ctx context.Context) (map[string]float64, time.Time, error) {
	return m.c.LatestUSDRates(ctx)
}

func (m massiveProvider) HistoricalUSDRates(ctx context.Context, date string) (map[string]float64, time.Time, error) {
	return m.c.HistoricalUSDRates(ctx, date)
}

func (m massiveProvider) CurrencyNames(ctx context.Context) (map[string]string, error) {
	return m.c.CurrencyNames(ctx)
}

// FixingCandidates fetches the last [fixingLiveWindow] of hourly bars plus their gate reference.
func (m massiveProvider) FixingCandidates(ctx context.Context, ticker string, now time.Time) (accepted, refused []FXBar, err error) {
	series, err := m.c.ListAggBars(ctx, ticker, GrainHour, now.Add(-fixingLiveWindow-FixingReferenceWindow), now)
	if err != nil {
		return nil, nil, err
	}
	accepted, refused = liveFixingCandidates(series, now)
	return accepted, refused, nil
}

// exactRater is a primary that kept the decimal text behind each float it returned, so fx_quotes stores the published value.
type exactRater interface {
	ExactUSDRate(ticker string, day time.Time, rate float64) (string, bool)
}

// withExactText sets RateUSDText on each primary row whose float is the parse of the text the primary published.
func (w *Worker) withExactText(batch []FXQuote) {
	x, ok := w.primary.(exactRater)
	if !ok {
		return
	}
	for i, q := range batch {
		if q.Source != w.primaryName() {
			continue
		}
		if t, ok := x.ExactUSDRate(q.Ticker, q.Bucket, q.RateUSD); ok {
			batch[i].RateUSDText = t
		}
	}
}

// WithPrimary replaces the primary feed; the source label follows it.
func (w *Worker) WithPrimary(p PrimaryProvider) *Worker {
	w.primary = p
	w.activeSource = p.Name()
	return w
}

// SwitchPrimaryAt makes p the primary from at on: at once when at has passed, else from the first refresh at or after at, which
// [Worker.Run] starts at at itself. Until then the current primary serves unchanged.
func (w *Worker) SwitchPrimaryAt(p PrimaryProvider, at time.Time) *Worker {
	if !w.clock().Before(at) {
		return w.WithPrimary(p)
	}
	w.pending, w.pendingAt = p, at
	return w
}

// adoptPending installs the pending primary once its instant has come, and leaves the worker as a restart after the switch would:
// band state and raw history are dropped, and the served snapshot is re-seeded from fx_quotes under the read policy now in force,
// so no rate the old feed alone published (a currency the new policy withholds) is carried forward as held.
func (w *Worker) adoptPending(ctx context.Context) {
	if w.pending == nil || w.clock().Before(w.pendingAt) {
		return
	}
	old := w.primaryName()
	obs.SourceEnabled.WithLabelValues(old).Set(0)
	w.WithPrimary(w.pending)
	w.pending = nil
	obs.SourceEnabled.WithLabelValues(w.primaryName()).Set(1)
	w.guards = map[string]*rateGuard{}
	w.rawHistory, w.rawHistoryFetchedAt = nil, time.Time{}
	w.retireFixingSeries(old)
	if w.cache != nil {
		w.cache.Set(w.reseed(ctx))
	}
	w.logger.Info("forex: primary switched", "primary", w.primaryName(), "switch_at", w.pendingAt)
}

// reseed is the snapshot a process starting now would hold before its first refresh: the held rates [Worker.seedSnapshot] reads,
// with the previous snapshot's names and circulation, or an empty snapshot when nothing can be read (fail closed).
func (w *Worker) reseed(ctx context.Context) *Snapshot {
	now := w.clock().UTC()
	prev := w.cache.Latest()
	var names map[string]string
	if prev != nil {
		names = make(map[string]string, len(prev.Currencies))
		for _, c := range prev.Currencies {
			names[c.Ticker] = c.Name
		}
	}
	seed := w.seedSnapshot(ctx, names, now)
	if seed == nil {
		seed = &Snapshot{}
	}
	seed.FetchedAt = now
	if prev != nil {
		seed.Circulation = prev.Circulation
	}
	return seed
}

// switchTimer fires at the pending switch instant; it never fires when no switch is pending.
func (w *Worker) switchTimer() *time.Timer {
	if w.pending == nil {
		t := time.NewTimer(time.Hour)
		t.Stop()
		return t
	}
	return time.NewTimer(max(w.pendingAt.Sub(w.clock()), 0))
}

// primaryName is the primary's label; a zero-value Worker (tests) reads as the hourly vendor, as before the seam.
func (w *Worker) primaryName() string {
	if w.primary == nil {
		return fxSource
	}
	return w.primary.Name()
}
