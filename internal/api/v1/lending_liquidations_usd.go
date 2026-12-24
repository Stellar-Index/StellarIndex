package v1

import (
	"context"
	"errors"
	"math/big"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/aggregate"
	"github.com/Stellar-Index/StellarIndex/internal/canonical"
	"github.com/Stellar-Index/StellarIndex/internal/sources/blend"
	"github.com/Stellar-Index/StellarIndex/internal/sources/blnt"
	"github.com/Stellar-Index/StellarIndex/internal/storage/clickhouse"
	"github.com/Stellar-Index/StellarIndex/internal/storage/timescale"
)

// liquidationPriceMaxAge bounds how long before a fill the price bucket may have closed: the /v1/price/at honesty cap.
const liquidationPriceMaxAge = priceAtMaxLookback

// Reasons a liquidation leg, or a whole fill, has no USD value.
const (
	liqReasonAmountsNotEmitted = "amounts_not_emitted"
	liqReasonBackstopToken     = "backstop_token_not_valued_at_event_time"
	liqReasonUnparseable       = "amount_unparseable"
	liqReasonRateUnrecorded    = "rate_at_fill_unrecorded"
	liqReasonPriceWithheld     = "price_withheld"
	liqReasonPriceThin         = "price_thin_market"
	liqReasonPriceThinAtFill   = "price_thin_at_fill"
	liqReasonPriceUnread       = "price_unread"
	liqReasonNoPrice           = "no_price_within_bound"
)

// Why filler_profit_usd is null on a fill with amounts.
const (
	liqProfitInputsPartial      = "inputs_partial"
	liqProfitNotContemporaneous = "prices_not_contemporaneous"
	liqProfitPriceSpread        = time.Hour // one hourly bucket
)

// liqPrice is one closed USD price bucket: its VWAP per whole token (at scale decimals) and the time it closed.
type liqPrice struct {
	close time.Time
	price string
	// traded: the bucket's own USD volume is known and clears [liqBucketTraded]'s floor; false refuses it.
	traded bool
}

// liqBucketTraded applies the live substance gate's trailing-24h USD floor whole to one bucket: no per-bucket floor exists, and
// pro-rating would invent one. A bucket with unknown volume is refused.
func liqBucketTraded(volumeUSD *string, floor *big.Rat) bool {
	if volumeUSD == nil {
		return false
	}
	v, ok := new(big.Rat).SetString(*volumeUSD)
	return ok && v.Cmp(floor) >= 0
}

// liqMarks is what one asset is valued with across a page: its closed USD price buckets and its reserve state per ledger.
type liqMarks struct {
	prices      []liqPrice // ascending by close
	priceReason string     // set when no series could be used at all
	scale       int
	// withheld: closes of the buckets an exclusion dropped, ascending; one that would have priced a fill withholds it.
	withheld []time.Time
	// cappedAt: the series is incomplete after it.
	cappedAt   time.Time
	rates      map[clickhouse.LendingTxRef]blend.ReserveData // reserve state each fill's transaction stored
	rateReason string
}

// priceAt is the latest bucket that closed at or before t and no more than liquidationPriceMaxAge before it.
func (m *liqMarks) priceAt(t time.Time) (liqPrice, string) {
	switch {
	case m == nil:
		return liqPrice{}, liqReasonPriceUnread
	case m.priceReason != "":
		return liqPrice{}, m.priceReason
	}
	i := sort.Search(len(m.prices), func(i int) bool { return m.prices[i].close.After(t) }) - 1
	found := i >= 0 && t.Sub(m.prices[i].close) <= liquidationPriceMaxAge
	after := t.Add(-liquidationPriceMaxAge - time.Nanosecond)
	if found {
		after = m.prices[i].close
	}
	// A dropped bucket closing after the one found (or within the bound when none is) is the price the fill should have had.
	j := sort.Search(len(m.withheld), func(j int) bool { return m.withheld[j].After(after) })
	switch {
	case j < len(m.withheld) && !m.withheld[j].After(t):
		return liqPrice{}, liqReasonPriceWithheld
	case !m.cappedAt.IsZero() && t.After(m.cappedAt):
		return liqPrice{}, liqReasonPriceUnread
	case !found:
		return liqPrice{}, liqReasonNoPrice
	case !m.prices[i].traded:
		return liqPrice{}, liqReasonPriceThinAtFill
	}
	return m.prices[i], ""
}

// underlying converts a b/dToken amount with the last reserve image the fill's own transaction stored: the fill accrues before
// moving positions, which changes no rate. A bad-debt write-off later in the same transaction would lower b_rate (unverified
// whether Blend V2 allows one there); an earlier write lacks the accrual, a later transaction may default debt.
func (m *liqMarks) underlying(kind string, tx clickhouse.LendingTxRef, amount *big.Int) (*big.Int, string) {
	if kind == auctionLegUnderlying {
		return amount, ""
	}
	if m == nil || m.rateReason != "" {
		return nil, auctionUSDRateUnread
	}
	d, ok := m.rates[tx]
	switch {
	case !ok:
		return nil, liqReasonRateUnrecorded
	case kind == auctionLegBToken && d.BRate != nil:
		return d.BTokensToUnderlying(amount), "" // floor, as the contract rounds
	case kind == auctionLegDToken && d.DRate != nil:
		return d.DTokensToUnderlying(amount), "" // ceiling, as the contract rounds
	}
	return nil, liqReasonRateUnrecorded
}

// liquidationLegKinds is auctionLegKinds plus BLNT user liquidation, proven from the two mainnet fills (wasm-audits/blnt.md
// "User-liquidation legs"): its bid is the d-tokens the filler's repay burns, its lot the b-tokens withdraw_collateral burns.
func liquidationLegKinds(protocol string, auctionType uint32) (bid, lot string) {
	if protocol == blnt.SourceName && auctionType == 0 {
		return auctionLegDToken, auctionLegBToken
	}
	return auctionLegKinds(protocol, auctionType)
}

// liqValuer values a page's fills against per-asset marks.
type liqValuer struct {
	protocol string
	marks    map[string]*liqMarks
}

// leg values one bid or lot entry at the fill.
func (lv liqValuer) leg(kind, asset, amount string, f timescale.LendingLiquidationFill) (LendingLiquidationLeg, *big.Rat) {
	l := LendingLiquidationLeg{Asset: asset, Kind: kind, Amount: amount}
	fail := func(reason string) (LendingLiquidationLeg, *big.Rat) {
		l.Reason = strRef(reason)
		return l, nil
	}
	switch kind {
	case auctionLegUnknown:
		return fail(auctionUSDKindUnknown)
	case auctionLegBackstop:
		return fail(liqReasonBackstopToken)
	}
	n, ok := parseBig(amount)
	if !ok || n.Sign() < 0 {
		return fail(liqReasonUnparseable)
	}
	m := lv.marks[asset]
	u, reason := m.underlying(kind, liqTxRef(f), n)
	if u == nil {
		return fail(reason)
	}
	l.Underlying = strRef(u.String())
	p, reason := m.priceAt(f.Ts)
	if reason != "" {
		return fail(reason)
	}
	usd, err := usdValueRat(u, p.price, m.scale)
	if err != nil {
		return fail(liqReasonNoPrice)
	}
	at := WireTime(p.close)
	l.PriceUSD, l.PriceAt, l.USD = strRef(p.price), &at, strRef(ratString(usd, 2))
	return l, usd
}

// side values one map in asset order: the exact sum of its valued legs, nil when none is valued, lowerBound when one is left out.
func (lv liqValuer) side(kind string, amounts map[string]string, f timescale.LendingLiquidationFill) ([]LendingLiquidationLeg, *big.Rat, bool) {
	assets := make([]string, 0, len(amounts))
	for a := range amounts {
		assets = append(assets, a)
	}
	sort.Strings(assets)
	legs := make([]LendingLiquidationLeg, 0, len(assets))
	var sum *big.Rat
	missing := false
	for _, a := range assets {
		l, usd := lv.leg(kind, a, amounts[a], f)
		legs = append(legs, l)
		if usd == nil {
			missing = true
			continue
		}
		if sum == nil {
			sum = new(big.Rat)
		}
		sum.Add(sum, usd)
	}
	if len(assets) == 0 {
		sum = new(big.Rat)
	}
	return legs, sum, missing && sum != nil
}

// value builds one fill's view; the filler's profit is lot - bid only when every leg of both sides is valued.
func (lv liqValuer) value(f timescale.LendingLiquidationFill) LendingLiquidationView {
	v := liquidationView(f)
	if !f.HasAmounts {
		v.USDReason = strRef(liqReasonAmountsNotEmitted)
		return v
	}
	bidKind, lotKind := liquidationLegKinds(lv.protocol, f.AuctionType)
	var lot, bid *big.Rat
	v.Lot, lot, v.LotUSDLowerBound = lv.side(lotKind, f.Lot, f)
	v.Bid, bid, v.BidUSDLowerBound = lv.side(bidKind, f.Bid, f)
	if lot != nil {
		v.LotUSD = strRef(ratString(lot, 2))
	}
	if bid != nil {
		v.BidUSD = strRef(ratString(bid, 2))
	}
	switch {
	case lot == nil || bid == nil || v.LotUSDLowerBound || v.BidUSDLowerBound:
		v.FillerProfitReason = strRef(liqProfitInputsPartial)
	case !liqPricesContemporaneous(v.Lot, v.Bid):
		v.FillerProfitReason = strRef(liqProfitNotContemporaneous)
	default:
		v.FillerProfitUSD = strRef(ratString(new(big.Rat).Sub(lot, bid), 2))
	}
	return v
}

// liqPricesContemporaneous: every valued leg of both sides was priced within one hourly bucket of the others, so the profit
// does not set a lot priced near the bound against a bid priced at the fill.
func liqPricesContemporaneous(sides ...[]LendingLiquidationLeg) bool {
	var first, last time.Time
	for _, legs := range sides {
		for _, l := range legs {
			if l.PriceAt == nil {
				continue
			}
			at := time.Time(*l.PriceAt)
			if first.IsZero() || at.Before(first) {
				first = at
			}
			if at.After(last) {
				last = at
			}
		}
	}
	return last.Sub(first) <= liqProfitPriceSpread
}

// liquidationAssets is each asset the page's fills need marks for, and whether it needs reserve rates.
func liquidationAssets(protocol string, fills []timescale.LendingLiquidationFill) map[string]bool {
	out := map[string]bool{}
	add := func(kind string, amounts map[string]string) {
		if kind != auctionLegBToken && kind != auctionLegDToken && kind != auctionLegUnderlying {
			return
		}
		for a := range amounts {
			out[a] = out[a] || kind != auctionLegUnderlying
		}
	}
	for _, f := range fills {
		if f.HasAmounts {
			bidKind, lotKind := liquidationLegKinds(protocol, f.AuctionType)
			add(bidKind, f.Bid)
			add(lotKind, f.Lot)
		}
	}
	return out
}

// liquidationReadConcurrency bounds one page's reads: each asset's series is several statements, so a page must not hold much of the pool.
const liquidationReadConcurrency = 4

// liqFillSpan is the times of the oldest and newest of the fills, which must not be empty.
func liqFillSpan(fills []timescale.LendingLiquidationFill) (oldest, newest time.Time) {
	oldest, newest = fills[0].Ts, fills[0].Ts
	for _, f := range fills {
		if f.Ts.Before(oldest) {
			oldest = f.Ts
		}
		if f.Ts.After(newest) {
			newest = f.Ts
		}
	}
	return oldest, newest
}

// liquidationMarks reads the marks of every asset the page's fills need, over the page's window.
func (s *Server) liquidationMarks(ctx context.Context, pool, protocol, model string, fills []timescale.LendingLiquidationFill, flags *Flags) map[string]*liqMarks {
	assets := liquidationAssets(protocol, fills)
	if len(assets) == 0 {
		return map[string]*liqMarks{}
	}
	oldest, newest := liqFillSpan(fills)
	var priced, rateAssets []string
	for asset, needRate := range assets {
		priced = append(priced, asset)
		if needRate {
			rateAssets = append(rateAssets, asset)
		}
	}
	rates := func(f *Flags) (map[clickhouse.LendingTxReserve]blend.ReserveData, string) {
		return s.liquidationRates(ctx, pool, model, rateAssets, fills, f)
	}
	return s.readLiqMarks(ctx, priced, rateAssets, oldest, newest, rates, flags)
}

// readLiqMarks reads one price series per priced asset and, when any asset needs rates, the one reserve read, concurrently.
func (s *Server) readLiqMarks(ctx context.Context, priced, rateAssets []string, oldest, newest time.Time,
	readRates func(*Flags) (map[clickhouse.LendingTxReserve]blend.ReserveData, string), flags *Flags,
) map[string]*liqMarks {
	var (
		out    = make(map[string]*liqMarks, len(priced))
		marks  = make([]*liqMarks, len(priced))
		rates  map[clickhouse.LendingTxReserve]blend.ReserveData
		reason = auctionUSDRateUnread
		// One slot per asset plus the reserve read; a read that panics leaves its slot degraded and its marks unread.
		degraded = make([]bool, len(priced)+1)
	)
	forEachBounded(s.logger, len(degraded), liquidationReadConcurrency, func(i int) {
		degraded[i] = true
		var f Flags
		if i < len(priced) {
			marks[i] = s.liquidationPrices(ctx, priced[i], oldest, newest, &f)
		} else if len(rateAssets) > 0 {
			rates, reason = readRates(&f)
		}
		degraded[i] = f.Degraded
	})
	for i, asset := range priced {
		if marks[i] == nil {
			marks[i] = &liqMarks{priceReason: liqReasonPriceUnread}
		}
		out[asset] = marks[i]
	}
	flags.Degraded = flags.Degraded || slices.Contains(degraded, true)
	for _, asset := range rateAssets {
		m := out[asset]
		m.rateReason = reason
		m.rates = map[clickhouse.LendingTxRef]blend.ReserveData{}
		for k, d := range rates {
			if k.Asset == asset {
				m.rates[k.LendingTxRef] = d
			}
		}
	}
	return out
}

// liqTxRef is the fill's transaction as the lake keys it.
func liqTxRef(f timescale.LendingLiquidationFill) clickhouse.LendingTxRef {
	return clickhouse.LendingTxRef{Ledger: f.Ledger, TxHash: strings.ToLower(f.TxHash)}
}

// liquidationStateModel is the lake reserve model of a pool's lineage; "" when none is known.
func liquidationStateModel(protocol, lineageReason string) string {
	switch {
	case protocol == blnt.SourceName:
		return clickhouse.LendingBLNT
	case protocol == blend.SourceName && lineageReason == backstopReasonV1:
		return clickhouse.LendingBlendV1
	case protocol == blend.SourceName:
		return clickhouse.LendingBlendV2
	}
	return ""
}

// liquidationPrices reads the asset's closed hourly USD series from before the oldest fill to the newest through the chart walk
// (alias spellings, stablecoin proxies, source exclusions) after the reserve page's SAC and issuer gates.
func (s *Server) liquidationPrices(ctx context.Context, assetC string, oldest, newest time.Time, flags *Flags) *liqMarks {
	asset, ok, unread := s.reserveTokenAsset(ctx, assetC)
	switch {
	case unread:
		flags.Degraded = true
		return &liqMarks{priceReason: liqReasonPriceUnread}
	case !ok:
		return &liqMarks{priceReason: liqReasonNoPrice}
	}
	if flagged, unread := s.reserveIssuerFlagged(ctx, asset); unread {
		flags.Degraded = true
		return &liqMarks{priceReason: liqReasonPriceUnread}
	} else if flagged {
		return &liqMarks{priceReason: liqReasonPriceWithheld}
	}
	return s.liquidationSeries(ctx, assetC, asset, oldest, newest, flags)
}

// liquidationSeries is the walk itself, read only up to the bucket after the newest fill, and refused whole when today's market
// stands on a thin book (the market-cap chart's guard): a dust market the live page will not price values no fill either.
func (s *Server) liquidationSeries(ctx context.Context, assetC string, asset canonical.Asset, oldest, newest time.Time, flags *Flags) *liqMarks {
	usd, err := canonical.NewFiatAsset("USD")
	pair, perr := canonical.NewPair(asset, usd)
	if s.History == nil || err != nil || perr != nil {
		return &liqMarks{priceReason: liqReasonNoPrice}
	}
	from := oldest.Add(-liquidationPriceMaxAge)
	gran := chartFitGranularity(chartVWAPGranularityLadder, string(timescale.Granularity1h), newest.Sub(from)+time.Hour)
	width, fixed := chartFixedBucketWidth(gran)
	if !fixed || width > liquidationPriceMaxAge {
		return &liqMarks{priceReason: liqReasonNoPrice}
	}
	points, walk, err := s.chartSeriesPoints(ctx, pair, chartWindow{from: from, gran: gran}, liqReadBefore(s.chartVWAPReader(gran), newest.Add(width)))
	if reason := s.liquidationWalkReason(assetC, err, flags); reason != "" {
		return &liqMarks{priceReason: reason}
	}
	if reason := liquidationPartialWalk(walk, flags); reason != "" {
		return &liqMarks{priceReason: reason}
	}
	if reason := s.liquidationLatestThin(ctx, assetC, pair, walk, flags); reason != "" {
		return &liqMarks{priceReason: reason}
	}
	m := &liqMarks{scale: aggregate.ResolveDecimals(s.NonstandardDecimals, asset), cappedAt: walk.cappedAt}
	floor := s.substanceMinVolumeUSD()
	for _, p := range points {
		m.prices = append(m.prices, liqPrice{close: p.Bucket.UTC().Add(width), price: p.VWAP, traded: liqBucketTraded(p.VolumeUSD, floor)})
	}
	for _, b := range walk.withheld {
		m.withheld = append(m.withheld, b.UTC().Add(width))
	}
	sort.Slice(m.prices, func(i, j int) bool { return m.prices[i].close.Before(m.prices[j].close) })
	slices.SortFunc(m.withheld, time.Time.Compare)
	return m
}

// liqReadBefore bounds a chart read's bucket range [from, to) above at `before`, so a page of old fills reads no series up to now.
func liqReadBefore(read chartRead, before time.Time) chartRead {
	return func(ctx context.Context, p canonical.Pair, from, to time.Time, limit int) ([]HistoryPoint, error) {
		if to.IsZero() || to.After(before) {
			to = before
		}
		return read(ctx, p, from, to, limit)
	}
}

// liquidationWalkReason is why a failed chart walk values nothing.
func (s *Server) liquidationWalkReason(assetC string, err error, flags *Flags) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, ErrPriceWithheld):
		return liqReasonPriceWithheld
	}
	s.logger.Warn("lending liquidations: price read failed", "asset", assetC, "err", err)
	flags.Degraded = true
	return liqReasonPriceUnread
}

// liquidationPartialWalk refuses a walk that stopped early: its missing spans can hold the bucket nearest a fill (or today's thin
// book), so the leg is price_unread rather than valued from an older bucket that only looks contemporaneous.
func liquidationPartialWalk(walk chartWalkResult, flags *Flags) string {
	if !walk.degraded {
		return ""
	}
	flags.Degraded = true
	return liqReasonPriceUnread
}

// liquidationLatestThin is the market-cap chart's guard on the asset's market today, in a read of its own: the books under the
// newest bucket of the last day; when none traded, every book the fills' walk served, measured now (where they are thin).
func (s *Server) liquidationLatestThin(ctx context.Context, assetC string, pair canonical.Pair, fillWalk chartWalkResult, flags *Flags) string {
	gran := string(timescale.Granularity1h)
	_, walk, err := s.chartSeriesPoints(ctx, pair, chartWindow{from: s.now().Add(-liquidationPriceMaxAge), gran: gran}, s.chartVWAPReader(gran))
	if reason := s.liquidationWalkReason(assetC, err, flags); reason != "" {
		return reason
	}
	if reason := liquidationPartialWalk(walk, flags); reason != "" {
		return reason
	}
	thin, unmeasured := s.chartLatestThin(ctx, pair, walk)
	if walk.latestAt.IsZero() && len(fillWalk.books) > 0 {
		ev, u := s.thinMarketMeasure(ctx, pair.Base, pair.Quote, fillWalk.books, "chart")
		thin, unmeasured = ev != nil, u
	}
	switch {
	case thin:
		return liqReasonPriceThin
	case unmeasured:
		flags.Degraded = true
		return liqReasonPriceUnread
	}
	return ""
}

// lendingTxReserveReader reads the reserve state given transactions stored, batched over a page.
type lendingTxReserveReader interface {
	LendingReservesAtTxs(ctx context.Context, pool, protocol string, assets []string, txs []clickhouse.LendingTxRef) (map[clickhouse.LendingTxReserve]blend.ReserveData, error)
}

var _ lendingTxReserveReader = (*clickhouse.ExplorerReader)(nil)

// liquidationRates reads, in one lake query, the reserve state each fill's transaction stored for each asset.
func (s *Server) liquidationRates(ctx context.Context, pool, model string, assets []string, fills []timescale.LendingLiquidationFill, flags *Flags) (map[clickhouse.LendingTxReserve]blend.ReserveData, string) {
	rr, ok := s.Explorer.(lendingTxReserveReader)
	if !ok || model == "" {
		return nil, auctionUSDRateUnread
	}
	txs := make([]clickhouse.LendingTxRef, 0, len(fills))
	for _, f := range fills {
		txs = append(txs, liqTxRef(f))
	}
	out, err := rr.LendingReservesAtTxs(ctx, pool, model, assets, txs)
	if err != nil {
		s.logger.Warn("lending liquidations: reserve state read failed", "pool", pool, "err", err)
		flags.Degraded = true
		return nil, auctionUSDRateUnread
	}
	return out, ""
}
