package orchestrator

import (
	"context"
	"fmt"
	"math/big"
	"sort"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/cachekeys"
	"github.com/Stellar-Index/StellarIndex/internal/canonical"
	"github.com/Stellar-Index/StellarIndex/internal/obs"
	"github.com/Stellar-Index/StellarIndex/internal/sources/external"
	"github.com/Stellar-Index/StellarIndex/internal/storage/timescale"
)

// fetchTradesDetectTruncation wraps the store fetch with the per-query cap. A capped leg's older minutes are filled from minute sums
// ([Orchestrator.fillFromMinuteSums]); what stays uncovered is warned, counted and returned as coveredFrom (zero when whole).
// `target` is the aggregation target, `fetch` the pair actually queried (a stablecoin-backer pair under proxy expansion). weights maps a
// minute row's Trade.ID() to the trades it stands for. This leg alone draws on a fresh [wideRowBudget].
//
// Invariant: a served window VWAP equals the VWAP of the uncapped read after class, unpriceable and outlier filtering. It is truncated
// only if the per-tick row budget ([wideRowBudget]) is exhausted or a read fails, and then it carries covered_from.
func (o *Orchestrator) fetchTradesDetectTruncation(
	ctx context.Context, target, fetch canonical.Pair, window time.Duration, from, to time.Time,
) ([]canonical.Trade, map[string]int64, time.Time, error) {
	budget := wideRowBudget
	return o.fetchLegDetectTruncation(ctx, target, fetch, window, from, to, &budget)
}

// fetchLegDetectTruncation is [Orchestrator.fetchTradesDetectTruncation] drawing the wide-minute re-reads from budget, which one
// target's legs share for a window.
func (o *Orchestrator) fetchLegDetectTruncation(
	ctx context.Context, target, fetch canonical.Pair, window time.Duration, from, to time.Time, budget *int,
) (trades []canonical.Trade, weights map[string]int64, coveredFrom time.Time, err error) {
	t, err := o.store.TradesInRange(ctx, fetch, from, to, o.cfg.MaxTradesPerWindow)
	if err != nil {
		return nil, nil, time.Time{}, err
	}
	if len(t) == 0 || len(t) < o.cfg.MaxTradesPerWindow {
		return t, nil, time.Time{}, nil
	}
	coveredFrom = t[0].Timestamp
	for i := range t {
		if t[i].Timestamp.Before(coveredFrom) {
			coveredFrom = t[i].Timestamp
		}
	}
	filled, w, cf, reason, wideCause := o.fillFromMinuteSums(ctx, fetch, from, to, t, coveredFrom, budget)
	if filled != nil {
		t, weights, coveredFrom = filled, w, cf
	}
	if !coveredFrom.IsZero() {
		obs.AggregatorWindowTruncatedTotal.WithLabelValues(target.String(), windowLabel(window)).Inc()
		if wideCause != "" {
			obs.AggregatorWindowWideMinutesUnresolvedTotal.WithLabelValues(target.String(), windowLabel(window), wideCause).Inc()
		}
		o.logger.Warn("trade window truncated at MaxTradesPerWindow — VWAP over the newest slice only",
			"pair", target.String(),
			"window", windowLabel(window),
			"fetch_pair", fetch.String(),
			"cap", o.cfg.MaxTradesPerWindow,
			"rows", len(t),
			"from", from.UTC(),
			"to", to.UTC(),
			"covered_from", coveredFrom.UTC(),
			"reason", reason,
		)
	}
	return t, weights, coveredFrom, nil
}

// TradeSumsStore is the optional minute-sums read a Store may also implement; without it a capped leg stays truncated.
// TradeSums1mLive computes the same rows from raw trades for the minutes the view has not materialised yet.
type TradeSumsStore interface {
	TradeSums1mInRange(ctx context.Context, p canonical.Pair, from, to time.Time) ([]timescale.TradeMinuteSum, time.Time, error)
	TradeSums1mLive(ctx context.Context, p canonical.Pair, from, to time.Time) ([]timescale.TradeMinuteSum, error)
	// TradesInMinutes is TradesInRange over a set of whole minutes in one read, keyset-paged by before.
	TradesInMinutes(ctx context.Context, p canonical.Pair, minutes []time.Time, before timescale.TradeKey, limit int) ([]canonical.Trade, error)
}

// tradeSumsHorizon is the longest window minute sums stand in for: trade_sums_1m re-materialises late inserts 26 hours back (0217).
const tradeSumsHorizon = 25 * time.Hour

// wideRowBudget caps the raw rows the wide minutes of one (target, window) stand on per tick, shared by all its stablecoin-proxy
// legs and memoised minutes included, so it bounds the rows the window holds and the outlier filter scores, and its re-reads at
// wideRowBudget/page queries. A market-wide sell-off put ~447,000 rows in BTC/USD's wide minutes over 24h; this leaves a third spare.
// A var so tests can exhaust it with a small fixture.
var wideRowBudget = 600_000

// Why a wide minute stayed unresolved: the cause label of [obs.AggregatorWindowWideMinutesUnresolvedTotal].
const (
	wideCauseRowBudget = "row_budget"
	wideCauseReadError = "read_error"
)

// minuteSumTxPrefix marks a minute row's TxHash; with the fetched pair it keeps Trade.ID() unique per (source, leg, minute).
const minuteSumTxPrefix = "sum1m:"

// fillFromMinuteSums replaces a capped read's older part with one row per (source, minute) from trade_sums_1m. Raw rows are kept from
// the minute after coveredFrom's, since the cap can cut inside a minute or a timestamp. A minute whose prints spread wider than the
// outlier band is re-read raw (an off-price print must not hide inside honest volume); one that cannot be resolved ends coverage there.
// Unmaterialised or invalidated minutes up to the raw part are computed from raw trades ([Orchestrator.minuteSums]).
// nil trades leave the raw read as is; reason then names the refusal, or else why coverage still ends at newCoveredFrom. wideCause
// is set when coverage ends at an unresolved wide minute.
func (o *Orchestrator) fillFromMinuteSums(
	ctx context.Context, fetch canonical.Pair, from, to time.Time, raw []canonical.Trade, coveredFrom time.Time, budget *int,
) (trades []canonical.Trade, weights map[string]int64, newCoveredFrom time.Time, reason, wideCause string) {
	ss, isSums := o.store.(TradeSumsStore)
	switch {
	case !isSums:
		return nil, nil, time.Time{}, "no minute-sums reader", ""
	case to.Sub(from) > tradeSumsHorizon:
		return nil, nil, time.Time{}, "window longer than the minute-sums horizon " + tradeSumsHorizon.String(), ""
	case !from.Equal(from.Truncate(time.Minute)):
		return nil, nil, time.Time{}, "window start not minute-aligned", ""
	}
	m := coveredFrom.Truncate(time.Minute).Add(time.Minute)
	if m.After(to) {
		return nil, nil, time.Time{}, "raw part starts inside the window's last minute", ""
	}
	sums, reason := o.minuteSums(ctx, ss, fetch, from, m)
	if reason != "" {
		return nil, nil, time.Time{}, reason, ""
	}
	rows := foldMinuteSums(sums)
	cut, extra, wideCause, rerr := o.resolveWideMinutes(ctx, ss, fetch, rows, budget)
	if cut.After(coveredFrom) {
		// An unresolved seam minute would end coverage after the plain capped read does.
		return nil, nil, time.Time{}, "wide seam minute left unresolved: " + wideDetail(wideCause, rerr), wideCause
	}
	if !cut.IsZero() {
		reason = "wide minutes left unresolved: " + wideDetail(wideCause, rerr)
	}

	weights = make(map[string]int64, len(rows))
	trades = make([]canonical.Trade, 0, len(rows)+len(extra)+len(raw))
	for _, r := range rows {
		if r.bucket.Before(cut) || r.wide {
			continue
		}
		t := canonical.Trade{
			Source:      r.source,
			TxHash:      minuteSumTxPrefix + fetch.String(),
			Timestamp:   r.bucket,
			Pair:        fetch,
			BaseAmount:  canonical.NewAmount(r.base),
			QuoteAmount: canonical.NewAmount(r.quote),
		}
		weights[t.ID()] = r.count
		trades = append(trades, t)
	}
	for i := range extra {
		if !extra[i].Timestamp.Before(cut) { // safety net: resolveWideMinutes returns only minutes at or after cut
			trades = append(trades, extra[i])
		}
	}
	for i := range raw {
		if !raw[i].Timestamp.Before(m) {
			trades = append(trades, raw[i])
		}
	}
	sort.SliceStable(trades, func(i, j int) bool { return trades[i].Timestamp.Before(trades[j].Timestamp) })
	return trades, weights, cut, reason, wideCause
}

func wideDetail(cause string, err error) string {
	if cause == wideCauseReadError && err != nil {
		return "re-read failed: " + err.Error()
	}
	return fmt.Sprintf("row budget of %d exhausted", wideRowBudget)
}

// minuteRow is one (source, minute) of a leg, both stored directions folded together.
type minuteRow struct {
	source      string
	bucket      time.Time
	base, quote *big.Int
	count       int64
	lo, hi      *big.Rat
	wide        bool
}

// foldMinuteSums merges a leg's two stored directions into one row per (source, minute), oldest first.
func foldMinuteSums(sums []timescale.TradeMinuteSum) []*minuteRow {
	idx := make(map[string]*minuteRow, len(sums))
	out := make([]*minuteRow, 0, len(sums))
	for i := range sums {
		s := &sums[i]
		key := s.Source + "|" + s.Bucket.UTC().Format(time.RFC3339)
		r, seen := idx[key]
		if !seen {
			r = &minuteRow{
				source: s.Source, bucket: s.Bucket.UTC(), base: new(big.Int), quote: new(big.Int),
				lo: new(big.Rat).Set(s.MinPrice), hi: new(big.Rat).Set(s.MaxPrice),
			}
			idx[key] = r
			out = append(out, r)
		}
		r.base.Add(r.base, s.BaseSum.BigInt())
		r.quote.Add(r.quote, s.QuoteSum.BigInt())
		r.count += s.Count
		if s.MinPrice.Cmp(r.lo) < 0 {
			r.lo.Set(s.MinPrice)
		}
		if s.MaxPrice.Cmp(r.hi) > 0 {
			r.hi.Set(s.MaxPrice)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].bucket.Before(out[j].bucket) })
	return out
}

// resolveWideMinutes marks rows whose spread exceeds the outlier band and re-reads those minutes raw, newest first: as many minutes
// per read as their summed counts fit under the row cap, each read paged on the primary key until its minutes are exhausted, so
// no minute is too busy to resolve. A minute resolved earlier for this pair is taken from [Orchestrator.pairWideMinutes]. The rows
// stood on, memoised ones included, stay within [wideRowBudget]. It returns the raw rows of the resolved minutes and cut, the start
// of coverage: the zero time when every wide minute was resolved, else the end of the newest one that was not, with its cause and
// the read error if any.
func (o *Orchestrator) resolveWideMinutes(
	ctx context.Context, ss TradeSumsStore, fetch canonical.Pair, rows []*minuteRow, budget *int,
) (cut time.Time, extra []canonical.Trade, cause string, err error) {
	buckets, counts := o.markWideMinutes(rows)
	page := min(o.cfg.MaxTradesPerWindow, timescale.MaxTradesInRangeLimit)
	memo := o.pairWideMinutes[fetch.String()]
	if memo == nil && o.pairWideMinutes != nil {
		memo = map[time.Time][]canonical.Trade{}
		o.pairWideMinutes[fetch.String()] = memo
	}
	for len(buckets) > 0 {
		if hit, ok := memo[buckets[0]]; ok {
			if len(hit) > *budget {
				return buckets[0].Add(time.Minute), extra, wideCauseRowBudget, nil
			}
			*budget -= len(hit)
			extra = append(extra, hit...)
			buckets = buckets[1:]
			continue
		}
		n := packWideMinutes(buckets, counts, memo, page)
		k, t, err := pageWideMinutes(ctx, ss, fetch, buckets[:n], page, budget)
		extra = append(extra, t...)
		if memo != nil {
			memoiseMinutes(memo, buckets[:k], t)
		}
		if k < n {
			if err != nil {
				return buckets[k].Add(time.Minute), extra, wideCauseReadError, err
			}
			return buckets[k].Add(time.Minute), extra, wideCauseRowBudget, nil
		}
		buckets = buckets[n:]
	}
	return time.Time{}, extra, "", nil
}

// packWideMinutes is how many of the newest buckets one read takes: at least one, more while their summed counts stay under page,
// stopping at a memoised minute.
func packWideMinutes(buckets []time.Time, counts map[time.Time]int64, memo map[time.Time][]canonical.Trade, page int) int {
	n, sum := 1, counts[buckets[0]]
	for n < len(buckets) && sum+counts[buckets[n]] < int64(page) {
		if _, hit := memo[buckets[n]]; hit {
			break
		}
		sum += counts[buckets[n]]
		n++
	}
	return n
}

// memoiseMinutes files the ascending rows of the whole minutes by minute, an empty minute included, as capacity-capped sub-slices
// of rows rather than copies.
func memoiseMinutes(memo map[time.Time][]canonical.Trade, whole []time.Time, rows []canonical.Trade) {
	for _, b := range whole {
		memo[b] = nil
	}
	for i := 0; i < len(rows); {
		b := rows[i].Timestamp.Truncate(time.Minute)
		j := i + 1
		for j < len(rows) && rows[j].Timestamp.Truncate(time.Minute).Equal(b) {
			j++
		}
		memo[b.UTC()] = rows[i:j:j]
		i = j
	}
}

// markWideMinutes flags every row of a minute some VWAP source of which spreads wider than the outlier band, since the raw re-read
// covers every source of the minute, and returns those minutes newest first with their summed trade counts.
func (o *Orchestrator) markWideMinutes(rows []*minuteRow) ([]time.Time, map[time.Time]int64) {
	band := o.minuteSpreadBand()
	if band == nil {
		return nil, nil
	}
	wide := map[time.Time]bool{}
	for _, r := range rows {
		if o.votesInVWAP(r.source) && spreadExceeds(r.lo, r.hi, band) {
			wide[r.bucket] = true
		}
	}
	counts := make(map[time.Time]int64, len(wide))
	for _, r := range rows {
		r.wide = wide[r.bucket]
		if r.wide {
			counts[r.bucket] += r.count
		}
	}
	buckets := make([]time.Time, 0, len(wide))
	for b := range wide {
		buckets = append(buckets, b)
	}
	sort.Slice(buckets, func(i, j int) bool { return buckets[i].After(buckets[j]) })
	return buckets, counts
}

// pageWideMinutes reads the raw rows of group (whole minutes, newest first) newest first, in pages of at most page rows keyed on the
// primary key, until a page comes back short; each page's rows are taken from budget, and a page never asks for more than is left.
// It returns how many leading minutes of group came back whole and their rows, ascending. A read stopped by the budget or an error
// is whole only after the minute of its oldest row, which stays unresolved.
func pageWideMinutes(
	ctx context.Context, ss TradeSumsStore, fetch canonical.Pair, group []time.Time, page int, budget *int,
) (int, []canonical.Trade, error) {
	var pages [][]canonical.Trade
	var before timescale.TradeKey
	var err error
	for {
		limit := min(page, *budget)
		if limit <= 0 {
			break
		}
		var t []canonical.Trade
		if t, err = ss.TradesInMinutes(ctx, fetch, group, before, limit); err != nil {
			break
		}
		*budget -= len(t)
		pages = append(pages, t)
		if len(t) < limit {
			return len(group), concatOldestFirst(pages), nil
		}
		before = timescale.KeyOf(&t[0])
	}
	rows := concatOldestFirst(pages)
	if len(rows) == 0 {
		return 0, nil, err
	}
	next := rows[0].Timestamp.Truncate(time.Minute).Add(time.Minute)
	i := sort.Search(len(rows), func(i int) bool { return !rows[i].Timestamp.Before(next) })
	k := 0
	for k < len(group) && !group[k].Before(next) {
		k++
	}
	return k, rows[i:], err
}

// concatOldestFirst joins ascending pages read newest page first into one ascending slice.
func concatOldestFirst(pages [][]canonical.Trade) []canonical.Trade {
	n := 0
	for _, p := range pages {
		n += len(p)
	}
	out := make([]canonical.Trade, 0, n)
	for i := len(pages) - 1; i >= 0; i-- {
		out = append(out, pages[i]...)
	}
	return out
}

// minuteSpreadBand is the largest r·(r−1), r = max/min price, at which every print of a minute scores within sigma of any centre inside
// [min, max] against the local scale floor (aggregate's 0.25%): sigma/400. nil when the outlier filter is off.
func (o *Orchestrator) minuteSpreadBand() *big.Rat {
	if o.cfg.OutlierSigmaThreshold <= 0 {
		return nil
	}
	sigma := new(big.Rat).SetFloat64(o.cfg.OutlierSigmaThreshold)
	if sigma == nil {
		return nil
	}
	return sigma.Quo(sigma, big.NewRat(400, 1))
}

func spreadExceeds(lo, hi, band *big.Rat) bool {
	r := new(big.Rat).Quo(hi, lo)
	rm1 := new(big.Rat).Sub(r, big.NewRat(1, 1))
	return r.Mul(r, rm1).Cmp(band) > 0
}

// votesInVWAP reports whether decideBucket keeps a source's trades past its source filters; a wide minute of a dropped source costs no re-read.
func (o *Orchestrator) votesInVWAP(source string) bool {
	for _, s := range o.cfg.ExcludedSources {
		if s == source {
			return false
		}
	}
	if o.cfg.DisableClassFilter {
		return true
	}
	md := external.Lookup(source)
	return md.Class == external.ClassExchange && md.IncludeInVWAP
}

// widenCoverage folds one source pair's capped-read point into c.
func widenCoverage(c cachekeys.WindowCoverage, coveredFrom time.Time) cachekeys.WindowCoverage {
	if coveredFrom.IsZero() {
		return c
	}
	if !c.Truncated || coveredFrom.After(c.CoveredFrom) {
		return cachekeys.WindowCoverage{Truncated: true, CoveredFrom: coveredFrom.UTC()}
	}
	return c
}
