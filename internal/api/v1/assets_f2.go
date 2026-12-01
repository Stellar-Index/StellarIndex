package v1

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/canonical"
	"github.com/Stellar-Index/StellarIndex/internal/storage/timescale"
	"github.com/Stellar-Index/StellarIndex/internal/supply"
	"github.com/Stellar-Index/StellarIndex/internal/worker"
)

// SupplyLooker is the read side behind the F2 fields on /v1/assets/{id}; LatestSupply returns [ErrSupplyNotFound] or propagates real errors (F2 stays null).
type SupplyLooker interface {
	LatestSupply(ctx context.Context, assetKey string) (supply.Supply, error)
	// DailyCirculatingSupply returns daily last-known circulating
	// supply for the asset_key from the supply_1d CAGG within [from,
	// to], plus the carry-in point before `from` for forward-filling.
	// Backs crypto market-cap-over-time (/v1/chart?price_type=market_cap).
	DailyCirculatingSupply(ctx context.Context, assetKey string, from, to time.Time) ([]timescale.SupplyDayPoint, error)
}

// ErrSupplyNotFound is returned by [SupplyLooker.LatestSupply] when no snapshot exists; the handler leaves F2 fields null and logs nothing.
var ErrSupplyNotFound = errors.New("api: supply snapshot not found")

// Change24hReader returns the asset's USD price about 24h ago for change_24h_pct; [ErrChange24hUnavailable] means no closed bucket, so the field stays null silently.
type Change24hReader interface {
	USDPrice24hAgo(ctx context.Context, asset canonical.Asset) (string, error)
}

// ErrChange24hUnavailable is returned when no comparison price exists in the 24h-ago window; unlike real errors the handler falls through silently.
var ErrChange24hUnavailable = errors.New("api: change_24h_pct comparison price unavailable")

// VolumeReader backs volume_24h_usd as a decimal string ("0" is valid); trades without a usd_volume contribute 0 and lowerBound reports the exclusion.
type VolumeReader interface {
	Volume24hUSDForAsset(ctx context.Context, assetKey string) (usd string, lowerBound bool, err error)
}

// SorobanVolumeReader is optionally implemented by [VolumeReader] to give SEP-41 assets an XLM-anchored 24h USD volume; SEP-41/SEP-41 legs still contribute 0.
type SorobanVolumeReader interface {
	SorobanVolume24hUSDForAsset(ctx context.Context, assetKey string) (usd string, lowerBound bool, err error)
}

// contractSupplySnapshot is the detail's supply for a Soroban token with no fresh observer snapshot, by the
// one preference order [Server.contractSupplyReadingChecked] owns: the lake's flow sum, or held balances for a
// contract with no flows. ok=false leaves the supply fields absent: an incomplete flow sum is not negative
// supply, and "no event seen" is not zero (ADR-0003). unread means the read did not answer; floor that the
// figure is an event net storage could not check.
//
// Bounded by tokenMetadataReadTimeout: it runs on the handler goroutine after the parallel reads, so an
// unbounded slow sum would extend /v1/assets/{id} for a mere null field.
func (s *Server) contractSupplySnapshot(ctx context.Context, contractID string) (snap supply.Supply, floor, ok, unread bool) {
	sctx, cancel := context.WithTimeout(ctx, tokenMetadataReadTimeout)
	defer cancel()
	figure, basis, floor, ok, unread := s.contractSupplyReadingChecked(sctx, contractID, 0)
	if !ok {
		return supply.Supply{}, false, false, unread
	}
	total, parsed := new(big.Int).SetString(figure, 10)
	if !parsed {
		return supply.Supply{}, false, false, false
	}
	snap = supply.Supply{AssetKey: contractID, CirculatingSupply: total, Basis: basis}
	// total_supply carries no floor qualifier: a floor is left absent there rather than served as an exact total.
	if !floor && !basis.LowerBound() {
		snap.TotalSupply = total
	}
	return snap, floor, true, false
}

// withContractSupply replaces a missing or stale observer snapshot with the contract's own reading when there
// is one, and counts a reading that did not answer as a failed supply read. floor is the replacement's.
func (s *Server) withContractSupply(
	ctx context.Context, contractID string, snap supply.Supply, haveSnap, supplyFailed bool,
) (out supply.Supply, have, failed, floor bool) {
	// A last-good reading kept by a failed refresh is a failed supply read: stale, and never cached as the detail.
	// A failed observer read stays failed: the lake figure is another basis, served but not cached.
	sctx, reads := withReadReport(ctx)
	lake, floor, ok, unread := s.contractSupplySnapshot(sctx, contractID)
	if ok {
		return lake, true, supplyFailed || reads.stale.Load(), floor
	}
	return snap, haveSnap, supplyFailed || unread || reads.stale.Load(), false
}

// applyF2Fields fills the F2 supply/market-cap/FDV fields best-effort; nothing is fabricated (ADR-0011): no max_supply means no
// fdv_usd, no USD price means no market_cap_usd/fdv_usd, no supply snapshot leaves all six nil.
func (s *Server) applyF2Fields(ctx context.Context, detail *AssetDetail, asset canonical.Asset) {
	key, keyErr := supply.AssetKey(asset)

	// The overlay fans out to up to four independent DB reads that write disjoint AssetDetail
	// fields, so a cold /v1/assets/{id} does not pay the sum. Each populate* helper is
	// best-effort: a failure logs, leaves its field null and folds into detail.f2ReadFailed.
	//
	// IMPORTANT: pass asset.String() to populateVolume24h (the wire form trades.base_asset stores),
	// NOT supply.AssetKey(asset): for native AssetKey returns "XLM" but trades stores "native", so
	// the supply key would match no trade rows.
	var (
		snap             supply.Supply
		haveSnap         bool
		priceSourceCount int
		volFailed        bool
		changeFailed     bool
		supplyFailed     bool
		wg               sync.WaitGroup
	)
	run := func(fn func()) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			// Child goroutines are not covered by middleware.Recoverer, so an unrecovered panic
			// would take down the whole API process. Degrade to best-effort: log and leave the
			// field unset.
			defer func() {
				if p := recover(); p != nil {
					// worker.Report feeds the stellarindex_worker_panics_total page rule, so a
					// populator that panics on every request is visible to an operator.
					worker.Report(s.logger, "api-asset-detail-populator", p)
				}
			}()
			fn()
		}()
	}
	run(func() { volFailed = s.populateVolume24h(ctx, detail, asset) })
	run(func() { changeFailed = s.populateChange24h(ctx, detail, asset) })
	// price_usd is inlined independent of supply so wallet UIs need no second /v1/price round
	// trip; populateMarketCap (phase 2) reuses it plus the venue count for the dust-liquidity guard.
	run(func() { priceSourceCount = s.populatePriceUSD(ctx, detail, asset) })
	// Only with a supply reader and a supply key: off-chain assets have no snapshot.
	if s.Supply != nil && keyErr == nil {
		run(func() { snap, haveSnap, supplyFailed = s.fetchSupplySnapshot(ctx, key) })
	}
	wg.Wait()

	// SEP-41 fallback: a Soroban token has no observer snapshot unless its contract is on the
	// operator watch-list, impractical at 10k+ tokens, so use the lake-derived supply
	// (stellar.supply_flows: mint minus burn minus clawback) that /v1/assets/{id}/supply uses.
	// The ClickHouse read is Soroban-only; a stale snapshot yields to the lake reading.
	now := time.Now()
	if !haveSnap || supplyObservationStale(snap, now) {
		snap, haveSnap, supplyFailed = s.withLakeSupply(ctx, detail, asset, key, keyErr, snap, haveSnap, supplyFailed)
	}
	detail.f2ReadFailed = volFailed || changeFailed || supplyFailed || detail.priceUnread

	// max_supply precedence step 2: an operator override already shows as a non-nil snap.MaxSupply;
	// otherwise overlay the issuer's stellar.toml max_number / fixed_number (DISPLAY units, scaled
	// to raw by detail.Decimals). max_supply_basis="sep1_declared_max" tells consumers the cap and
	// the FDV derived from it are issuer-declared, not on-chain enforced.
	if haveSnap && snap.MaxSupply == nil {
		overlaid, applied, err := supply.Overlay(ctx, snap, asset, sep1DeclaredMaxResolver{detail: detail})
		if err != nil {
			s.logger.Debug("sep1 max_supply overlay failed", "asset", asset.String(), "err", err)
		} else if applied {
			snap = overlaid
		}
	}

	// Phase 2 is pure compute, run once the parallel reads have joined; the wg.Wait barrier makes
	// detail.PriceUSD and the snapshot safely visible to populateMarketCap.
	if haveSnap {
		s.applySupplyAndMarketCap(ctx, detail, asset, snap, key, priceSourceCount, now)
	}
}

// capRefusedOnSupplyBasis is the one cap-refusal rule by supply basis for the detail and the RWA contract arm: held balances
// are a floor, so the supply serves under its basis and no cap is built on it.
func capRefusedOnSupplyBasis(b supply.Basis) bool { return b == supply.BasisContractStorageBalances }

// capRefusedOnPriceBasis names why the row's price values no cap ("" when it may): a thin market, a whole-token fill (declared
// peg, global market) that is no market in this token, or a ticker-collision look-alike's manipulable market.
func capRefusedOnPriceBasis(d *AssetDetail) MarketCapWithheldReason {
	switch {
	case d.ThinMarket:
		return MarketCapWithheldThinMarket
	case d.PriceBasis == priceBasisDeclaredPeg || d.PriceBasis == priceBasisGlobalMarket:
		return MarketCapWithheldPriceBasis
	case d.UnverifiedTickerCollision:
		return MarketCapWithheldTickerCollision
	}
	return ""
}

// applySupplyAndMarketCap is applyF2Fields' compute phase: the snapshot's supply fields, then the market cap and FDV valued on them.
func (s *Server) applySupplyAndMarketCap(ctx context.Context, detail *AssetDetail, asset canonical.Asset, snap supply.Supply, key string, priceSourceCount int, now time.Time) {
	detail.SupplyStale = supplyObservationStale(snap, now)
	populateSupplyFields(detail, snap)
	detail.CirculatingSupplyLowerBound = detail.CirculatingSupply != nil && (detail.supplyFloor || snap.Basis.LowerBound())
	if capRefusedOnSupplyBasis(snap.Basis) {
		detail.MarketCapWithheldReason = MarketCapWithheldSupplyFloor
		return
	}
	s.populateMarketCap(ctx, detail, asset, snap, key, priceSourceCount)
	if detail.PriceUSD == nil {
		detail.capPending = &pendingMarketCap{snap: snap, key: key, withheld: detail.PriceWithheldReason, unread: detail.priceUnread}
	}
}

// populateVolume24h fills detail.VolumeUSD24h with the asset's own volume plus its derived SAC's ([Server.addDerivedSACVolume24h]).
// Reports whether the plain read or the derived SAC's arm failed.
func (s *Server) populateVolume24h(ctx context.Context, detail *AssetDetail, asset canonical.Asset) (failed bool) {
	failed = s.populateOwnVolume24h(ctx, detail, asset)
	if detail.VolumeUSD24h != nil {
		// A pre-filled figure standing in for a failed read omits the derived SAC's volume as the plain read does: timescale's
		// getAssetBySlugSQL (per_asset_24h_vol) and asset_volume_24h both sum prices_1m for the one asset_id, never its SAC.
		failed = s.addDerivedSACVolume24h(ctx, detail, asset) || failed
	}
	return failed
}

// addDerivedSACVolume24h adds the volume traded under a classic asset's lake-confirmed derived SAC, which the alias registry sums
// only for registered pairs. A SAC that could not be checked or whose volume could not be read flags the figure a lower bound;
// unread reports a failed read, so the floor is served degraded rather than cached as clean.
func (s *Server) addDerivedSACVolume24h(ctx context.Context, detail *AssetDetail, asset canonical.Asset) (unread bool) {
	if s.Volume == nil || asset.Type != canonical.AssetClassic {
		return false
	}
	sac, err := asset.SacContractID()
	if err != nil || slices.Contains(canonical.AssetAliasStrings(asset), sac) {
		return false
	}
	if s.Explorer == nil {
		// No lake reader: the derived SAC's trades are excluded unchecked.
		detail.VolumeLowerBound = true
		return false
	}
	wrapped, ok, err := s.sacWrappedAssetIDErr(ctx, sac)
	if err != nil {
		detail.VolumeLowerBound = true
		return true
	}
	if !ok || wrapped != asset.String() {
		return false
	}
	sacAsset, err := canonical.NewSorobanAsset(sac)
	if err != nil {
		detail.VolumeLowerBound = true
		return false
	}
	var twin AssetDetail
	failed := s.populateOwnVolume24h(ctx, &twin, sacAsset)
	if failed || twin.VolumeUSD24h == nil {
		detail.VolumeLowerBound = true
		return failed
	}
	mergeAliasVolume(detail, twin)
	return false
}

// populateOwnVolume24h fills detail.VolumeUSD24h for asset's own key. Pure-Soroban SEP-41 assets use the XLM-anchored
// [SorobanVolumeReader] (the plain reader reports a bogus "0"); on its ERROR the plain reader is used but flagged a lower bound,
// as it omits XLM-legged trades. Reports whether the plain read failed.
func (s *Server) populateOwnVolume24h(ctx context.Context, detail *AssetDetail, asset canonical.Asset) (failed bool) {
	if s.Volume == nil {
		return false
	}
	assetKey := asset.String()
	if asset.Type == canonical.AssetSoroban {
		if sv, ok := s.Volume.(SorobanVolumeReader); ok {
			v, lowerBound, err := sv.SorobanVolume24hUSDForAsset(ctx, assetKey)
			if err == nil {
				detail.VolumeUSD24h = &v
				detail.VolumeLowerBound = lowerBound
				return false
			}
			if ctx.Err() == nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
				s.logger.Warn("soroban volume_24h_usd lookup failed; falling back to plain reader",
					"err", err, "asset_key", assetKey)
			}
			// Fall through to the plain reader below.
		}
	}
	v, lowerBound, err := s.Volume.Volume24hUSDForAsset(ctx, assetKey)
	if err != nil {
		if ctx.Err() == nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			s.logger.Warn("volume_24h_usd lookup failed", "err", err, "asset_key", assetKey)
		}
		// A pre-filled figure (insert-time prices_1m) is as partial as the plain read, and keeps its own lower-bound flag.
		detail.VolumeLowerBound = detail.VolumeUSD24h != nil && (detail.VolumeLowerBound || asset.Type == canonical.AssetSoroban)
		return true
	}
	detail.VolumeUSD24h = &v
	// The plain reader never values a Soroban asset's XLM-legged trades.
	detail.VolumeLowerBound = lowerBound || asset.Type == canonical.AssetSoroban
	return false
}

// fetchSupplySnapshot wraps the SupplyLooker call with the best-effort error policy:
// ErrSupplyNotFound is silent, real errors log at WARN and report failed, client cancel is not logged.
func (s *Server) fetchSupplySnapshot(ctx context.Context, key string) (snap supply.Supply, ok, failed bool) {
	snap, err := s.Supply.LatestSupply(ctx, key)
	if errors.Is(err, ErrSupplyNotFound) {
		return supply.Supply{}, false, false
	}
	if err != nil {
		if ctx.Err() == nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			s.logger.Warn("supply lookup failed", "err", err, "asset_key", key)
		}
		return supply.Supply{}, false, true
	}
	return snap, true, false
}

// populateSupplyFields sets the raw supply integers and basis; a nil/zero source leaves its field unset (ADR-0011).
func populateSupplyFields(detail *AssetDetail, snap supply.Supply) {
	if snap.TotalSupply != nil {
		v := snap.TotalSupply.String()
		detail.TotalSupply = &v
	}
	if snap.CirculatingSupply != nil {
		v := snap.CirculatingSupply.String()
		detail.CirculatingSupply = &v
	}
	if snap.MaxSupply != nil {
		v := snap.MaxSupply.String()
		detail.MaxSupply = &v
		if snap.MaxSupplyBasis != "" {
			b := string(snap.MaxSupplyBasis)
			detail.MaxSupplyBasis = &b
		}
	}
	if snap.Basis != "" {
		v := string(snap.Basis)
		detail.SupplyBasis = &v
	}
	if !snap.ObservedAt.IsZero() {
		at := snap.ObservedAt.UTC()
		detail.SupplyAsOf = wireTimePtr(&at)
	}
	if snap.LedgerSequence != 0 {
		l := snap.LedgerSequence
		detail.SupplyAsOfLedger = &l
	}
}

// supplyObservationStale reports whether a snapshot is older than preciseSupplyMaxAge, the bound the listing's precise arm
// applies to the same rows; a reading with no vintage (lake-flows fallback) is live.
func supplyObservationStale(snap supply.Supply, now time.Time) bool {
	return !snap.ObservedAt.IsZero() && now.Sub(snap.ObservedAt) > preciseSupplyMaxAge
}

// populatePriceUSD inlines detail.PriceUSD via lookupUSDPrice (no-op if already set) and returns the number of DISTINCT venues
// behind it, the liquidity signal for the dust-liquidity guard; 0 if none found or already set.
func (s *Server) populatePriceUSD(ctx context.Context, detail *AssetDetail, asset canonical.Asset) int {
	if s.Prices == nil || detail.PriceUSD != nil {
		return 0
	}
	if asset.Equal(defaultPriceQuote) {
		// USD in USD is 1 by definition — the same identity the catalogue
		// view serves; no market is read, so no venue count backs it.
		identity := "1.00000000000000"
		detail.PriceUSD = &identity
		return 0
	}
	l := s.lookupUSDPriceWithSources(ctx, asset)
	detail.priceUnread = l.unread
	if l.withheld != "" {
		detail.PriceWithheldReason = l.withheld
		return 0
	}
	if l.price == "" {
		return 0
	}
	if l.basis == priceBasisDeclaredPeg {
		// A declaration observed no market: held back so no cap, FDV or change pill is built on it and a vetted global_market
		// price, which fills before the declared pegs, can still take its place.
		detail.declaredUSDPeg = l.price
		return 0
	}
	priceCopy := l.price
	detail.PriceUSD = &priceCopy
	detail.PriceBasis = l.basis
	detail.priceStale = l.stale
	return l.sources
}

// fillDeclaredPegs is the detail's declared fills, after every market producer and the global-market fill: the USD-peg
// declaration [Server.populatePriceUSD] held back, then the fiat peg x FX.
func (s *Server) fillDeclaredPegs(ctx context.Context, row *AssetDetail, memo map[string]*string, fx fiatUSDRead) {
	if p := row.declaredUSDPeg; p != "" && (row.PriceUSD == nil || row.ThinMarket) && fillMayReplace(row.PriceWithheldReason, fillDeclaredPeg) {
		row.PriceUSD, row.PriceBasis, row.PriceWithheldReason, row.ThinMarket, row.Substance = &p, priceBasisDeclaredPeg, "", false, nil
	}
	s.fillFixedPegPrice(ctx, row, memo, fx)
}

// assetDetailCacheKey keys the opt-in apart: its body can carry a thin
// price the default body must never replay.
func assetDetailCacheKey(asset canonical.Asset, includeThin bool) string {
	if includeThin {
		return asset.String() + "|thin"
	}
	return asset.String()
}

// clearThinWhenUnpriced drops the thin markers from a detail a later
// suppressor unpriced, so no response is flagged thin without a price.
func clearThinWhenUnpriced(d *AssetDetail) {
	if d.PriceUSD == nil {
		d.ThinMarket = false
		d.Substance = nil
	}
}

// thinDetailPricePass is the opted-in second pass: re-read the price with thin legs released after pass 1 withheld it. It runs
// only price producers, never applyF2Fields, so no market cap, FDV or change derives from a thin price. "unattributed" is
// excluded: on detail it labels issuer suppression, which no thin release may override.
func (s *Server) thinDetailPricePass(ctx context.Context, detail *AssetDetail, asset canonical.Asset, off *ThinAdmission) {
	if detail.PriceUSD != nil || off.Evidence() == nil || !fillMayReplace(detail.PriceWithheldReason, fillThinRelease) {
		return
	}
	onCtx, on := WithThinAdmission(ctx, asset, defaultPriceQuote, true)
	trial := *detail
	trial.PriceWithheldReason = ""
	s.populatePriceUSD(onCtx, &trial, asset)
	s.fillTransitivePrice(onCtx, &trial, asset, asset.String())
	// A read the trial could not make is not "no thin price": the null must not be cached as clean.
	detail.f2ReadFailed = detail.f2ReadFailed || trial.priceUnread
	detail.extensionUnread = detail.extensionUnread || trial.extensionUnread
	if trial.PriceUSD == nil {
		return
	}
	detail.PriceUSD = trial.PriceUSD
	detail.PriceBasis = trial.PriceBasis
	detail.priceStale = trial.priceStale
	detail.PriceWithheldReason = ""
	if on.Admitted() {
		detail.ThinMarket = true
		detail.Substance = substanceEvidenceWire(on.Evidence())
	}
}

// marketCapRefused is the pre-figure half of the valuation guards shared by the detail cap and the market-cap chart so they
// cannot disagree. An unverified ticker collision refuses outright; single-venue sub-floor trading refuses as low liquidity.
// Callers apply [capExceedsObservedTurnover] themselves, since it tests the computed figure.
func (s *Server) marketCapRefused(asset canonical.Asset, priceSourceCount int, volume24hUSD *string) (refused, lowLiquidity bool) {
	if s.VerifiedCurrencies != nil && asset.Type == canonical.AssetClassic {
		if _, collision := s.VerifiedCurrencies.StellarCollision(asset.Code, asset.Issuer); collision {
			return true, false
		}
	}
	if !asset.Equal(canonical.NativeAsset()) &&
		dustLiquiditySuppressed(priceSourceCount, volume24hUSD, s.MinMarketCapVolumeUSD) {
		return true, true
	}
	return false, false
}

// turnoverCeilingApplies is false for XLM in any alias form (keyed on identity, never the code): its on-network volume is
// not its market, so the listing, detail and chart never judge its cap by [capExceedsObservedTurnover].
func turnoverCeilingApplies(asset canonical.Asset) bool {
	return !normalizeXLMAliases(asset).Equal(canonical.NativeAsset())
}

// MarketCapWithheldReason says why market_cap_usd is null beside a served price_usd and circulating_supply. A direct-price
// verdict reuses its [PriceWithheldReason] value: the cap is withheld because that price was.
type MarketCapWithheldReason string

const (
	MarketCapWithheldPriceUnread     MarketCapWithheldReason = "price_unread"
	MarketCapWithheldSupplyStale     MarketCapWithheldReason = "supply_stale"
	MarketCapWithheldDecimalsUnknown MarketCapWithheldReason = "decimals_unknown"
	MarketCapWithheldDecimalsDiffer  MarketCapWithheldReason = "decimals_mismatch"
	MarketCapWithheldTickerCollision MarketCapWithheldReason = "ticker_collision"
	MarketCapWithheldLowLiquidity    MarketCapWithheldReason = "low_liquidity"
	MarketCapWithheldSupplyFloor     MarketCapWithheldReason = "supply_floor"
	MarketCapWithheldThinMarket      MarketCapWithheldReason = "thin_market"
	MarketCapWithheldPriceBasis      MarketCapWithheldReason = "price_basis"
)

// scaleWithheldReason names a refused cross-scale product, "" when supply and price share a known scale.
func (d *AssetDetail) scaleWithheldReason() MarketCapWithheldReason {
	switch {
	case d.MarketCapDecimalsMismatch:
		return MarketCapWithheldDecimalsDiffer
	case d.scaleUnknown():
		return MarketCapWithheldDecimalsUnknown
	}
	return ""
}

// withholdContradictedScalePrice withholds a market price, and every figure derived from it, only on positive evidence: a
// successful decimals read contradicting the scale it was normalised on. An unread or undeclared scale is no such evidence.
// A global-market or declared-peg price is quoted per whole token, so no token scale enters it.
func withholdContradictedScalePrice(d *AssetDetail) {
	if !d.MarketCapDecimalsMismatch || d.PriceUSD == nil ||
		d.PriceBasis == priceBasisDeclaredPeg || d.PriceBasis == priceBasisGlobalMarket {
		return
	}
	d.PriceBasis, d.PriceWithheldReason = "", PriceWithheldDecimalsMismatch
	d.ThinMarket, d.Substance = false, nil
	unpublishPrice(d)
}

// unpublishPrice nulls a withheld price and every figure derived from or crediting it: caps, change pills and provenance (a
// withheld row credits no vendor and stamps no time), and the price series, whose last bucket IS the price and whose ATH is a
// USD claim from the same CAGG.
func unpublishPrice(d *AssetDetail) {
	d.PriceUSD, d.priceStale = nil, false
	d.MarketCapUSD, d.MarketCapLowerBound, d.FDVUSD = nil, false, nil
	d.Change1hPct, d.Change24hPct, d.Change7dPct = nil, nil, nil
	d.PriceAuthority, d.PriceSources, d.PriceAsOf, d.PriceCredit = "", nil, nil, ""
	withholdPriceSeriesWhenUnpriced(d)
}

// unpricedRWAValuationStatus names a null-price RWA valuation; a decimals_mismatch withholding is a scale gap, not a missing market.
func unpricedRWAValuationStatus(reason PriceWithheldReason) string {
	if reason == PriceWithheldDecimalsMismatch {
		return RWAValuationDecimalsUnknown
	}
	return RWAValuationUnpriced
}

// withholdContradictedScalePrices is [withholdContradictedScalePrice] over a listing page.
func withholdContradictedScalePrices(rows []AssetDetail) {
	for i := range rows {
		withholdContradictedScalePrice(&rows[i])
	}
}

// capRefusalReason maps a [Server.marketCapRefused] verdict onto the wire reason.
func capRefusalReason(lowLiquidity bool) MarketCapWithheldReason {
	if lowLiquidity {
		return MarketCapWithheldLowLiquidity
	}
	return MarketCapWithheldTickerCollision
}

// populateMarketCap fills market_cap_usd and fdv_usd from the supply snapshot and the already-populated detail.PriceUSD (no
// second prices_1m lookup); failures log at WARN and leave the field nil.
func (s *Server) populateMarketCap(ctx context.Context, detail *AssetDetail, asset canonical.Asset, snap supply.Supply, key string, priceSourceCount int) {
	if detail.PriceUSD == nil {
		// No price (no reader wired, or lookup found none): nothing to compute against.
		return
	}
	// A low-volume day against the whole XLM float would trip the turnover ratio; the listing exempts native too.
	ceiling := turnoverCeilingApplies(asset)
	if detail.SupplyStale {
		// Today's price times a supply unobserved for longer than preciseSupplyMaxAge is not a
		// market cap; supply_as_of says how old it is and flags.stale marks the body.
		detail.MarketCapWithheldReason = MarketCapWithheldSupplyStale
		return
	}
	if r := detail.scaleWithheldReason(); r != "" {
		detail.MarketCapWithheldReason = r
		// scaleUnknown: the lake read failed or found no declaration and no projection row vouches
		// for the scale, so detail.Decimals is a placeholder.
		//
		// Decimals lockstep refusal (applyTokenDecimals): the price was normalised via the
		// nonstandard_decimals_assets projection but detail.Decimals disagrees, so usdMarketValue
		// would be off by 10^|difference|. price_usd and supply still serve. Not a liquidity
		// verdict, hence before the liquidity guards.
		return
	}
	usdPrice := *detail.PriceUSD
	_ = ctx
	// Valuation-integrity guard: single-venue price AND trailing-24h USD volume below the operator
	// floor suppresses market_cap_usd and fdv_usd (flagged), so one dust trade cannot make an
	// obscure asset look worth billions. price_usd still serves.
	//
	// Native is never dust-suppressed: the listing SQL forces its source_count to NULL; mirror
	// that. For other assets detail and listing count venues via different fallbacks, so they can
	// disagree; detail is deliberately the STRICTER and must not be weakened.
	if refused, lowLiquidity := s.marketCapRefused(asset, priceSourceCount, detail.VolumeUSD24h); refused {
		detail.MarketCapLowLiquidity = lowLiquidity
		detail.MarketCapWithheldReason = capRefusalReason(lowLiquidity)
		return
	}
	if snap.CirculatingSupply != nil {
		if mc, err := usdMarketValue(snap.CirculatingSupply, usdPrice, detail.Decimals); err != nil {
			s.logger.Warn("market_cap_usd compute failed",
				"err", err, "asset_key", key, "price", usdPrice)
		} else if ceiling && capExceedsObservedTurnover(mc, detail.VolumeUSD24h, s.MaxMarketCapVolumeRatio) {
			// The ceiling tests the computed FIGURE, so unlike the floor it can only run here;
			// detail and listing must agree on the verdict, XLM's exemption included.
			detail.MarketCapLowLiquidity = true
			detail.MarketCapWithheldReason = MarketCapWithheldLowLiquidity
		} else {
			detail.MarketCapUSD = &mc
			// A cap multiplied from a floor supply is itself a floor.
			detail.MarketCapLowerBound = detail.supplyFloor
		}
	}
	if snap.MaxSupply != nil {
		if fdv, err := usdMarketValue(snap.MaxSupply, usdPrice, detail.Decimals); err != nil {
			s.logger.Warn("fdv_usd compute failed",
				"err", err, "asset_key", key, "price", usdPrice)
		} else if ceiling && capExceedsObservedTurnover(fdv, detail.VolumeUSD24h, s.MaxMarketCapVolumeRatio) {
			// FDV is computed over MAX supply, so it can breach the ceiling even when the cap did
			// not. Flag it as the cap branch does: a withheld fdv_usd with no flag would read as
			// "no max_supply on record".
			detail.MarketCapLowLiquidity = true
			detail.FDVWithheldReason = MarketCapWithheldLowLiquidity
		} else {
			// FDV is the larger figure, so it clears the ceiling less often than the cap; withholding
			// the cap yet publishing a bigger FDV beside it would defeat the guard.
			detail.FDVUSD = &fdv
		}
	}
}

// pendingMarketCap is the supply applyF2Fields read for an asset it could not price, kept for a later price fill.
type pendingMarketCap struct {
	snap supply.Supply
	key  string
	// withheld and unread are the direct reader's verdict when F2 ended; a later fill clears the detail's copy, not this one.
	withheld PriceWithheldReason
	unread   bool
}

// capFilledPrice values a catalogue-row or transitive price the extension step filled after applyF2Fields found none, under
// populateMarketCap's guards. No direct venue backs that price, so the dust floor counts zero sources. A price the direct
// reader refused or could not read values no cap: the fill only closes a market that does not exist.
func (s *Server) capFilledPrice(ctx context.Context, detail *AssetDetail, asset canonical.Asset) {
	p := detail.capPending
	detail.capPending = nil
	if p == nil || detail.PriceUSD == nil {
		return
	}
	if r := filledPriceCapRefusal(p, detail); r != "" {
		detail.MarketCapWithheldReason = r
		return
	}
	s.populateMarketCap(ctx, detail, asset, p.snap, p.key, 0)
}

// filledPriceCapRefusal names why a filled price values no cap, "" when [Server.populateMarketCap]'s guards decide.
func filledPriceCapRefusal(p *pendingMarketCap, d *AssetDetail) MarketCapWithheldReason {
	switch {
	case p.withheld != "":
		return MarketCapWithheldReason(p.withheld)
	case p.unread:
		return MarketCapWithheldPriceUnread
	case d.ThinMarket:
		return MarketCapWithheldThinMarket
	case d.PriceBasis != "" && d.PriceBasis != priceBasisTransitive:
		return MarketCapWithheldPriceBasis
	}
	return ""
}

// nameLateCapRefusal names the refusal for a price filled after the cap was valued: neither the thin pass nor the declared
// peg or global-market fill values one.
func nameLateCapRefusal(d *AssetDetail) {
	if d.MarketCapWithheldReason == MarketCapWithheldThinMarket && !d.ThinMarket {
		// A peg or global-market fill replaced the thin price the cap was refused on.
		d.MarketCapWithheldReason = ""
	}
	if d.PriceUSD == nil || d.MarketCapUSD != nil || d.MarketCapWithheldReason != "" {
		return
	}
	switch r := capRefusedOnPriceBasis(d); {
	case r != "":
		d.MarketCapWithheldReason = r
	case d.priceUnread:
		// The thin pass re-read a price the cap pass could not.
		d.MarketCapWithheldReason = MarketCapWithheldPriceUnread
	}
}

// lookupUSDPrice returns the asset's USD price, ("", false) on any failure ("market_cap unavailable"). No on-chain trade quotes
// in fiat:USD, so on a miss it walks usd_pegged_classic_assets and rewrites asset/fiat:USD to asset/<peg>, mirroring the
// handler's tryStablecoinFiatProxy which the F2 paths bypass.
func (s *Server) lookupUSDPrice(ctx context.Context, asset canonical.Asset) (string, bool) {
	l := s.lookupUSDPriceWithSources(ctx, asset)
	return l.price, l.price != ""
}

// usdPriceLookup is [Server.lookupUSDPriceWithSources]'s verdict: served, withheld or absent. Withheld is its own state so a
// withheld asset cannot read as one that never traded.
type usdPriceLookup struct {
	price    string
	sources  int
	withheld PriceWithheldReason
	// stale is the reader's own verdict on a closed bucket (old, low-confidence or substituted);
	// for a proxy price, an observation older than usdProxyFreshness.
	stale bool
	// unread: a price read failed, so an empty price is not "no market".
	unread bool
	// anchor is the alias whose market served price; a trailing comparison must read the same market.
	anchor canonical.Asset
	// basis is [priceBasisDeclaredPeg] when price is the operator's peg declaration, "" for an observation.
	basis string
}

// usdProxyFreshness matches the price reader's default closed-bucket freshness.
const usdProxyFreshness = 15 * time.Minute

// lookupUSDPriceWithSources is [Server.lookupUSDPrice] plus the DISTINCT venue count (liquidity signal for
// [dustLiquiditySuppressed]) and the withholding verdict.
func (s *Server) lookupUSDPriceWithSources(ctx context.Context, asset canonical.Asset) usdPriceLookup {
	if s.Prices == nil {
		// Prices is independently optional, and populateChange24h reaches here without
		// populatePriceUSD's guard; a Prices==nil, Change24h!=nil wiring must not nil-panic.
		return usdPriceLookup{}
	}
	if asset.Equal(defaultPriceQuote) {
		// fiat:USD priced against fiat:USD is meaningless;
		// short-circuit before the reader rejects it.
		return usdPriceLookup{}
	}
	// Alias-aware read, the SAME resolution /v1/price uses. XLM has two canonical forms (`native`
	// and `crypto:XLM`) and the aggregator writes the fresh CEX VWAP under whichever matches its
	// pair set; a bare LatestPrice(native, fiat:USD) would miss it and fall to the SDEX proxy,
	// diverging /v1/assets/native from /v1/price by ~0.2%. Non-aliased assets are unaffected.
	snap, sources, stale, served, err := s.readPriceWithAliasesServed(ctx, s.Prices, asset, defaultPriceQuote)
	if errors.Is(err, ErrPriceWithheld) {
		// Withheld beats every fallback, as on /v1/price: the proxy below
		// would re-serve the refused market through a side door.
		return usdPriceLookup{withheld: priceWithheldReason(err), unread: priceWithheldUnread(err)}
	}
	if err == nil && snap.Price != "" {
		// readPriceWithAliases returns the RAW asset/fiat:USD ratio. This is the chokepoint for all
		// THREE F2 USD fields (price_usd, market_cap_usd, fdv_usd), so normalizing decimals here
		// fixes each at once; it is a no-op for a 7dp asset. The proxy branch below normalizes
		// itself.
		s.normalizeRawPriceSnapshot(&snap, asset, defaultPriceQuote)
		return usdPriceLookup{price: snap.Price, sources: len(sources), stale: stale, anchor: served}
	}
	unread := err != nil && (isPriceReadFailure(err) || aliasUnread(err) != nil)
	if unread && ctx.Err() == nil {
		s.logger.Warn("usd price read failed", "err", err, "asset", asset.String())
	}
	// Stablecoin-fiat proxy fallback, already decimals-normalized inside tryStablecoinFiatProxy:
	// do NOT re-apply.
	proxy, proxySources, ok, withheld, err := s.tryStablecoinFiatProxy(ctx, asset, defaultPriceQuote)
	if err != nil {
		// Unread is unpriced here, never the 1.0 declaration.
		if ctx.Err() == nil {
			s.logger.Warn("usd price proxy read failed", "err", err, "asset", asset.String())
		}
		return usdPriceLookup{unread: true}
	}
	if ok && proxy.Price != "" {
		// A declaration (no sources) is not an observation and has no age.
		old := len(proxySources) > 0 && s.now().Sub(proxy.ObservedAt.Time()) > usdProxyFreshness
		l := usdPriceLookup{price: proxy.Price, sources: len(proxySources), stale: old, unread: unread, anchor: asset}
		if proxy.PriceType == "peg" {
			l.basis = priceBasisDeclaredPeg
		}
		return l
	}
	if withheld != "" {
		// The walk's own verdict, so the detail agrees with the listing: this asset's thin market is
		// `substance`; a refused XLM leg behind a declared peg is `upstream_leg`.
		return usdPriceLookup{withheld: withheld, unread: unread}
	}
	return usdPriceLookup{unread: unread}
}

// populateChange24h fills detail.Change24hPct via the [Change24hReader] and market-cap [PriceReader]; no current price or
// 24h-ago bucket leaves it null and only real read errors log at WARN. Reports whether the 24h-ago read failed.
func (s *Server) populateChange24h(ctx context.Context, detail *AssetDetail, asset canonical.Asset) (failed bool) {
	if s.Change24h == nil {
		return false
	}
	l := s.lookupUSDPriceWithSources(ctx, asset)
	if l.price == "" || l.basis != "" {
		// A declaration observed no move.
		return false
	}
	currStr := l.price
	thenStr, err := s.Change24h.USDPrice24hAgo(ctx, l.anchor)
	if errors.Is(err, ErrChange24hUnavailable) {
		// Asset first traded < 24h ago, or retention pruned the row.
		// Silent — feature unavailable for this asset.
		return false
	}
	if err != nil {
		if ctx.Err() == nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			s.logger.Warn("change_24h_pct lookup failed", "err", err, "asset", asset.String())
		}
		return true
	}
	pct, err := pctChange(currStr, thenStr)
	if err != nil {
		s.logger.Warn("change_24h_pct compute failed",
			"err", err, "asset", asset.String(), "now", currStr, "then", thenStr)
		return false
	}
	detail.Change24hPct = &pct
	return false
}

// pctChange returns (now - then) / then * 100 as a signed 2-dp decimal string ("+1.27", "0.00"); `then` must be > 0. big.Rat
// math keeps extreme prices precise; the explicit "+" separates "0.00" (no change) from a missing field.
func pctChange(nowStr, thenStr string) (string, error) {
	now, ok := new(big.Rat).SetString(nowStr)
	if !ok {
		return "", fmt.Errorf("pctChange: parse now %q", nowStr)
	}
	then, ok := new(big.Rat).SetString(thenStr)
	if !ok {
		return "", fmt.Errorf("pctChange: parse then %q", thenStr)
	}
	if then.Sign() <= 0 {
		return "", fmt.Errorf("pctChange: then %q must be > 0", thenStr)
	}
	delta := new(big.Rat).Sub(now, then)
	pct := new(big.Rat).Quo(delta, then)
	pct.Mul(pct, big.NewRat(100, 1))
	out := pct.FloatString(2)
	// FloatString takes the '-' from the Rat's sign, not the rounded digits, so a sub-cent negative
	// delta must collapse "-0.00" to "0.00", as the positive branch never emits "+0.00".
	switch {
	case out == "-0.00":
		out = "0.00"
	case pct.Sign() > 0 && out != "0.00":
		out = "+" + out
	}
	return out, nil
}

// sep1DeclaredMaxResolver adapts SEP-1 [[CURRENCIES]] fields on the AssetDetail into [supply.MetadataResolver] (no second
// issuers read). max_number beats fixed_number; is_unlimited=true blocks both. SEP-1 declares DISPLAY units but snapshots are
// RAW, so it scales by 10^detail.Decimals, else max_supply and FDV are understated 10^7 for classic assets.
type sep1DeclaredMaxResolver struct {
	detail *AssetDetail
}

// SEP1MaxSupply implements [supply.MetadataResolver]; it never errors and degrades every junk shape to ok=false.
func (r sep1DeclaredMaxResolver) SEP1MaxSupply(_ context.Context, _ canonical.Asset) (string, bool, error) {
	d := r.detail
	if d == nil || d.scaleUnknown() {
		return "", false, nil
	}
	if d.IsUnlimited != nil && *d.IsUnlimited {
		return "", false, nil
	}
	declared := ""
	if d.MaxNumber != nil {
		declared = strings.TrimSpace(*d.MaxNumber)
	}
	if declared == "" && d.FixedNumber != nil {
		declared = strings.TrimSpace(*d.FixedNumber)
	}
	if declared == "" {
		return "", false, nil
	}
	raw, ok := sep1DisplayToRawUnits(declared, d.Decimals)
	if !ok {
		return "", false, nil
	}
	return raw, true, nil
}

// sep1PlainDecimal bounds the parse: an i128 amount has at most 39 integer digits.
var sep1PlainDecimal = regexp.MustCompile(`^[0-9]{1,40}(\.[0-9]{1,40})?$`)

// sep1DisplayToRawUnits converts a SEP-1 display decimal to a raw-unit integer string; ok=false unless the result is a
// non-negative INTEGER (no negatives, no fractional stroops). Rational and e-notation are rejected because big.Rat.SetString
// would silently accept both.
func sep1DisplayToRawUnits(display string, decimals int) (string, bool) {
	// The string is issuer-authored: big.Rat also parses hex and binary exponents ("1p9999999" is 2^9999999), so only a
	// bounded plain decimal reaches it, and the result must fit the i128 every token amount lives in.
	if decimals < 0 || !sep1PlainDecimal.MatchString(display) {
		return "", false
	}
	rat, ok := new(big.Rat).SetString(display)
	if !ok {
		return "", false
	}
	scale := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(decimals)), nil)
	rat.Mul(rat, new(big.Rat).SetInt(scale))
	if !rat.IsInt() || rat.Num().BitLen() > 127 {
		return "", false
	}
	return rat.Num().String(), true
}

// usdValueRat is amountStroops x usdPriceStr / 10^decimals, exact and signed.
func usdValueRat(amountStroops *big.Int, usdPriceStr string, decimals int) (*big.Rat, error) {
	if amountStroops == nil {
		return nil, errors.New("amountStroops is nil")
	}
	if decimals < 0 {
		return nil, fmt.Errorf("negative decimals (%d)", decimals)
	}
	price, ok := new(big.Rat).SetString(usdPriceStr)
	if !ok {
		return nil, fmt.Errorf("parse price %q", usdPriceStr)
	}
	valueRat := new(big.Rat).Mul(new(big.Rat).SetInt(amountStroops), price)
	if decimals > 0 {
		divisor := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(decimals)), nil)
		valueRat.Quo(valueRat, new(big.Rat).SetInt(divisor))
	}
	return valueRat, nil
}

// usdMarketValue computes amountStroops x usdPriceStr / 10^decimals as a 2-dp decimal string with big.Rat (exact for huge
// supplies); zero amount yields "0.00". A NEGATIVE result is an error, as in [computeMarketCapUSD]: burns exceeding mints is a
// data error and callers leave the field unset.
func usdMarketValue(amountStroops *big.Int, usdPriceStr string, decimals int) (string, error) {
	valueRat, err := usdValueRat(amountStroops, usdPriceStr, decimals)
	if err != nil {
		return "", fmt.Errorf("usdMarketValue: %w", err)
	}
	if valueRat.Sign() < 0 {
		return "", fmt.Errorf("usdMarketValue: negative market value (amount=%s price=%s)",
			amountStroops.String(), usdPriceStr)
	}

	return valueRat.FloatString(2), nil
}

// detailFreshness folds the detail's read outcomes into the envelope's stale and degraded flags. A price the reader called
// stale marks the answer stale only: it is the newest price there is, so the answer stays cacheable. So does a catalogue
// value merely past its TTL; one whose refresh failed or overran is a last-good copy, and degrades it.
func detailFreshness(stale bool, detail *AssetDetail, homeDomainDegraded, ctxDead bool) (staleOut, degraded bool) {
	degraded = stale || assetDetailCarried(detail, homeDomainDegraded, ctxDead) || detail.extensionLastGood != "" || detail.issuerDirectoryUnchecked
	return stale || assetDetailStale(detail, homeDomainDegraded, ctxDead) || detail.priceStale, degraded
}

// assetDetailCarried reports whether detail rests on a failed, cut-short or carried-forward read, an extension value merely
// past its TTL aside.
func assetDetailCarried(detail *AssetDetail, homeDomainDegraded, ctxDead bool) bool {
	return homeDomainDegraded || detail.DecimalsUnresolved || detail.decimalsLakeUnread || detail.SupplyStale || detail.f2ReadFailed || detail.extensionUnread || detail.sep1Unread || ctxDead
}
