package forex

import (
	"context"
	"time"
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

// primaryName is the primary's label; a zero-value Worker (tests) reads as the hourly vendor, as before the seam.
func (w *Worker) primaryName() string {
	if w.primary == nil {
		return fxSource
	}
	return w.primary.Name()
}
