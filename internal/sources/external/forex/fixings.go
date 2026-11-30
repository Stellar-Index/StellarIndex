package forex

import (
	"context"
	"errors"
	"math/big"
	"sort"
	"strconv"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/obs"
)

// FXFixingWriter is the optional append seam for fx_fixings, with no read method on purpose: the gate depends on the vendor series alone, so two regions store the same rows.
type FXFixingWriter interface {
	InsertFXFixingBatch(ctx context.Context, bars []FXBar) error
}

const (
	// FixingReferenceWindow and fixingReferenceBars define a bar's gate
	// reference: the median close of the ≤24 most recent raw vendor bars
	// starting in the 96h before it.
	FixingReferenceWindow = 96 * time.Hour
	fixingReferenceBars   = 24

	// FixingSettle keeps the vendor's still-open bar out: a bar is a
	// fixing only once it ended at least this long ago.
	FixingSettle = 5 * time.Minute

	// FixingBindLag is timescale.FXFixingLag: a bucket ending at E binds the row effective at or before E − lag.
	FixingBindLag = 3 * time.Hour

	// fixingMaxSettle is timescale.FXMaxSettle: the latest binds_at fx_fixings accepts is bar_end plus this.
	fixingMaxSettle = 72 * time.Hour

	// fixingLiveWindow is how far back each live cycle re-offers bars, so
	// a missed tick or a vendor late-fill still lands.
	fixingLiveWindow = 48 * time.Hour
)

// fixingBandLo and fixingBandHi are [maxRateDeviation]'s band as exact
// ratios: close ÷ reference must sit in [0.5, 1.5].
var (
	fixingBandLo = big.NewRat(1, 2)
	fixingBandHi = big.NewRat(3, 2)
)

// GateFixings scores each candidate bar (one ticker, one grain, ascending) against the median close of the raw bars before it; refused bars stay in later references, and a bar with no reference is accepted.
func GateFixings(series []FXBar, isCandidate func(FXBar) bool) (accepted, refused []FXBar) {
	closes := make([]*big.Rat, len(series))
	for i, b := range series {
		closes[i], _ = new(big.Rat).SetString(b.CloseText)
	}
	for i, b := range series {
		if !isCandidate(b) {
			continue
		}
		if closes[i] == nil || closes[i].Sign() <= 0 {
			refused = append(refused, b)
			continue
		}
		ref := fixingReference(series, closes, i)
		if ref == nil || withinFixingBand(closes[i], ref) {
			accepted = append(accepted, b)
		} else {
			refused = append(refused, b)
		}
	}
	return accepted, refused
}

// fixingReference is the median close of the up-to-[fixingReferenceBars] bars before series[i] that start within
// [FixingReferenceWindow] of it; nil when there are none.
func fixingReference(series []FXBar, closes []*big.Rat, i int) *big.Rat {
	floor := series[i].BarStart.Add(-FixingReferenceWindow)
	ref := make([]*big.Rat, 0, fixingReferenceBars)
	for j := i - 1; j >= 0 && len(ref) < fixingReferenceBars; j-- {
		if series[j].BarStart.Before(floor) {
			break
		}
		if !series[j].BarStart.Before(series[i].BarStart) || closes[j] == nil || closes[j].Sign() <= 0 {
			continue
		}
		ref = append(ref, closes[j])
	}
	return medianRat(ref)
}

// medianRat is the exact median; an even count averages the middle two.
func medianRat(xs []*big.Rat) *big.Rat {
	if len(xs) == 0 {
		return nil
	}
	s := append([]*big.Rat(nil), xs...)
	sort.Slice(s, func(a, b int) bool { return s[a].Cmp(s[b]) < 0 })
	n := len(s)
	if n%2 == 1 {
		return new(big.Rat).Set(s[n/2])
	}
	sum := new(big.Rat).Add(s[n/2-1], s[n/2])
	return sum.Quo(sum, big.NewRat(2, 1))
}

// withinFixingBand reports whether v ÷ ref ∈ [0.5, 1.5]; ref is positive.
func withinFixingBand(v, ref *big.Rat) bool {
	r := new(big.Rat).Quo(v, ref)
	return r.Cmp(fixingBandLo) >= 0 && r.Cmp(fixingBandHi) <= 0
}

// WithFixingWriter attaches the fx_fixings appender. nil leaves it off.
func (w *Worker) WithFixingWriter(fw FXFixingWriter) *Worker {
	w.fixingWriter = fw
	return w
}

// primaryTickers is the tickers of a raw snapshot the primary feed itself
// served; a fallback provider's tickers are never queried for bars.
func primaryTickers(raw *Snapshot, source, primary string) []string {
	if raw == nil || source != primary {
		return nil
	}
	out := make([]string, 0, len(raw.Currencies))
	for _, c := range raw.Currencies {
		if c.Ticker != anchorTicker {
			out = append(out, c.Ticker)
		}
	}
	return out
}

// guardedDailyRates indexes the served snapshot's guarded rates by ticker and UTC day (current rate on its publication day, admitted
// history on theirs); an accepted bar is compared with the rate for its own day.
func guardedDailyRates(snap *Snapshot) map[string]map[time.Time]*big.Rat {
	out := map[string]map[time.Time]*big.Rat{}
	if snap == nil {
		return out
	}
	add := func(ticker string, day time.Time, rate float64) {
		r := RateFromFloat(rate)
		if r == nil {
			return
		}
		if out[ticker] == nil {
			out[ticker] = map[time.Time]*big.Rat{}
		}
		out[ticker][day.UTC().Truncate(24*time.Hour)] = r
	}
	for ticker, points := range snap.History7d {
		for _, p := range points {
			add(ticker, p.Date, p.RateUSD)
		}
	}
	for _, c := range snap.Currencies {
		add(c.Ticker, c.UpdateAt, c.RateUSD)
	}
	return out
}

// RateFromFloat converts an in-memory feed rate to an exact Rat via its shortest round-trip decimal, adding no digits the float did not carry; nil for a non-positive or non-finite rate.
func RateFromFloat(f float64) *big.Rat {
	if f <= 0 || !isFiniteFloat(f) {
		return nil
	}
	r, ok := new(big.Rat).SetString(strconv.FormatFloat(f, 'g', -1, 64))
	if !ok {
		return nil
	}
	return r
}

// appendFixings offers the last [fixingLiveWindow] of closed hourly bars per ticker, compared with served's guarded rates. It runs
// after the cache install so serving never waits on it; a ticker failure is counted and the cycle continues, a 429 or dead context ends
// it.
func (w *Worker) appendFixings(ctx context.Context, tickers []string, served *Snapshot) {
	if w.fixingWriter == nil {
		return
	}
	defer obs.FXFixingsLastRefreshUnix.SetToCurrentTime()
	now := w.clock().UTC()
	guarded := guardedDailyRates(served)
	for _, ticker := range tickers {
		if ctx.Err() != nil {
			return
		}
		accepted, refused, err := w.primary.FixingCandidates(ctx, ticker, now)
		if err != nil {
			if errors.Is(err, context.Canceled) || ctx.Err() != nil {
				return
			}
			obs.FXFixingsFetchErrorsTotal.WithLabelValues(ticker).Inc()
			w.logger.Warn("forex: fx_fixings bar fetch failed", "ticker", ticker, "err", err)
			if IsRateLimited(err) {
				return
			}
			continue
		}
		w.writeFixings(ctx, ticker, accepted, refused, guarded[ticker])
	}
}

// liveFixingCandidates gates series and keeps the bars a live cycle may insert: started within [fixingLiveWindow] and closed
// [FixingSettle] ago. Earlier bars are reference only.
func liveFixingCandidates(series []FXBar, now time.Time) (accepted, refused []FXBar) {
	floor := now.Add(-fixingLiveWindow)
	settled := now.Add(-FixingSettle)
	return GateFixings(series, func(b FXBar) bool {
		return !b.BarStart.Before(floor) && !b.BarEnd.After(settled)
	})
}

// writeFixings records the gate's refusals, flags disagreement with the
// guarded daily rate, and inserts the accepted bars.
func (w *Worker) writeFixings(ctx context.Context, ticker string, accepted, refused []FXBar, guarded map[time.Time]*big.Rat) {
	for _, b := range refused {
		obs.FXFixingsBarsRefusedTotal.WithLabelValues(ticker).Inc()
		w.logger.Warn("forex: fx_fixings gate refused bar",
			"ticker", ticker, "bar_start", b.BarStart, "close", b.CloseText)
	}
	disagrees := 0.0
	for _, b := range accepted {
		day := b.BarStart.UTC().Truncate(24 * time.Hour)
		g := guarded[day]
		v, _ := new(big.Rat).SetString(b.CloseText)
		if g != nil && v != nil && !withinFixingBand(v, g) {
			disagrees = 1
			w.logger.Warn("forex: fx_fixings bar disagrees with the guarded daily rate",
				"ticker", ticker, "bar_start", b.BarStart, "close", b.CloseText, "guarded", g.FloatString(8))
		}
	}
	obs.FXFixingsQuoteDisagrees.WithLabelValues(ticker).Set(disagrees)
	if len(accepted) == 0 {
		return
	}
	start := time.Now()
	err := w.fixingWriter.InsertFXFixingBatch(ctx, accepted)
	obs.FXFixingsWriteTxSeconds.Observe(time.Since(start).Seconds())
	if err != nil {
		if !errors.Is(err, context.Canceled) {
			obs.FXFixingsWriteErrorsTotal.Inc()
			w.logger.Warn("forex: fx_fixings insert failed", "ticker", ticker, "bars", len(accepted), "err", err)
		}
		return
	}
	w.stampNewestFixing(accepted)
}

// stampNewestFixing advances the series-freshness gauges: the hourly vendor's newest bar_end, and the daily primary's newest
// binds_at less USD pegs, which are written a day ahead and would mask a stalled series. Each stays unset under the other primary.
func (w *Worker) stampNewestFixing(committed []FXBar) {
	hourly, daily := w.fixingNewest, w.dailyNewest
	for _, b := range committed {
		switch {
		case b.BindsAt.IsZero():
			w.fixingNewest = laterOf(w.fixingNewest, b.BarEnd)
		case b.Source != PegSource:
			w.dailyNewest = laterOf(w.dailyNewest, b.BindsAt)
		}
	}
	if !w.fixingNewest.Equal(hourly) {
		obs.FXFixingsNewestBarEndUnix.WithLabelValues(w.primaryName()).Set(float64(w.fixingNewest.Unix()))
	}
	if !w.dailyNewest.Equal(daily) {
		obs.FXFixingsNewestBindsAtUnix.WithLabelValues(w.primaryName()).Set(float64(w.dailyNewest.Unix()))
	}
}

// retireFixingSeries forgets the newest-row times of primary, which has been switched away, and deletes its gauges, so its
// frozen times stop reading as a stalled series and the new primary's first rows start its own.
func (w *Worker) retireFixingSeries(primary string) {
	w.fixingNewest, w.dailyNewest = time.Time{}, time.Time{}
	obs.FXFixingsNewestBarEndUnix.DeleteLabelValues(primary)
	obs.FXFixingsNewestBindsAtUnix.DeleteLabelValues(primary)
}

func laterOf(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

// clock is the worker's time source; tests pin it.
func (w *Worker) clock() time.Time {
	if w.now != nil {
		return w.now()
	}
	return time.Now()
}
