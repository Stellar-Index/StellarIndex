// Substance gate: the serving-side thin-market floor.
//
// The trailing-baseline guard in guard.go is blind to a market whose ENTIRE history is
// attacker-authored: anyone can mint a token and seed a "market" with dust trades. This gate
// refuses an AGGREGATED price claim for an on-chain pair whose trailing activity is below an
// operator-set floor (USD volume, distinct 1-minute buckets, wall-clock span). /v1/ohlc,
// /v1/observations and /v1/history are not substance-gated (ADR-0018); /v1/ohlc is still
// scam-gated, since candles are an aggregated price trajectory.
//
// Fail postures are asymmetric: below floor withholds (fail-closed); a substance query ERROR
// serves (fail-open), so a DB blip cannot 404 the price surface. Pairs with no on-chain leg
// (fiat/fiat, CEX tickers) are exempt: their trades come from vendor APIs, so mint-and-dust does
// not apply.
package pricingguard

import (
	"context"
	"log/slog"
	"math"
	"math/big"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/canonical"
	"github.com/Stellar-Index/StellarIndex/internal/obs"
	"github.com/Stellar-Index/StellarIndex/internal/storage/timescale"
)

// MarketSubstanceReader is the storage seam the substance gate needs; *timescale.Store satisfies it.
type MarketSubstanceReader interface {
	PairMarketSubstance(ctx context.Context, bases, quotes []canonical.Asset, window time.Duration) (timescale.MarketSubstance, error)
}

// MarketSubstanceSetReader is the optional one-statement form of [MarketSubstanceReader] behind [SubstanceGate.Prefetch].
type MarketSubstanceSetReader interface {
	PairMarketSubstanceSet(ctx context.Context, reads []timescale.SubstanceRead, window time.Duration) ([]timescale.KeyResult[timescale.MarketSubstance], error)
}

// MarketSubstanceAtReader is the storage seam for the POINT-IN-TIME question ([SubstanceGate.AllowedAt]): the same three legs, measured over the window ending at `asOf` at the named grain.
type MarketSubstanceAtReader interface {
	PairMarketSubstanceAt(ctx context.Context, bases, quotes []canonical.Asset, asOf time.Time, window time.Duration, g timescale.HistoryGranularity) (timescale.MarketSubstance, error)
}

// SubstanceStore is the store [NewSubstanceGate] requires: both questions, so a store that answers only the live one fails to compile instead of silently judging history by today's market.
type SubstanceStore interface {
	MarketSubstanceReader
	MarketSubstanceAtReader
}

var _ SubstanceStore = (*timescale.Store)(nil)

// SubstancePolicy is the serve floor.
type SubstancePolicy struct {
	// MinVolumeUSD is the minimum trailing-window USD volume (exact-rational compare, ADR-0003).
	// Default $1,000: above dust-seeding volumes, low enough for genuinely-traded small assets.
	MinVolumeUSD *big.Rat
	// MinBuckets is the minimum count of distinct closed 1-minute buckets with a trade. Default
	// 20: a single-burst wash session produces few buckets however large it is.
	MinBuckets int64
	// MinSpan is the minimum wall-clock spread (max bucket - min bucket). Default 6h: it forces an
	// attacker to sustain a consistent fake market for hours, not minutes.
	MinSpan time.Duration
	// Window is the trailing measurement window. Default 24h.
	Window time.Duration
}

// Default substance floors; rationale is on the [SubstancePolicy] fields.
const (
	DefaultSubstanceMinVolumeUSD = 1000
	DefaultSubstanceMinBuckets   = 20
	DefaultSubstanceMinSpan      = 6 * time.Hour
	DefaultSubstanceWindow       = 24 * time.Hour
)

// withDefaults fills zero-valued policy fields.
func (p SubstancePolicy) withDefaults() SubstancePolicy {
	if p.MinVolumeUSD == nil {
		p.MinVolumeUSD = new(big.Rat).SetInt64(DefaultSubstanceMinVolumeUSD)
	}
	if p.MinBuckets == 0 {
		p.MinBuckets = DefaultSubstanceMinBuckets
	}
	if p.MinSpan == 0 {
		p.MinSpan = DefaultSubstanceMinSpan
	}
	if p.Window == 0 {
		p.Window = DefaultSubstanceWindow
	}
	return p
}

// SubstancePolicyFromValues maps raw [pricing_guard] config values onto a policy; zero, NaN/Inf and overflowing values fall back to the defaults, never zero or negative.
func SubstancePolicyFromValues(minVolumeUSD float64, minBuckets, minSpanMinutes, windowHours int) SubstancePolicy {
	pol := SubstancePolicy{
		MinBuckets: int64(minBuckets),
		MinSpan:    durationOrZero(minSpanMinutes, time.Minute),
		Window:     durationOrZero(windowHours, time.Hour),
	}
	if minVolumeUSD > 0 {
		pol.MinVolumeUSD = new(big.Rat).SetFloat64(minVolumeUSD)
	}
	return pol
}

// durationOrZero is n*unit, or 0 (use the default) on overflow; a wrapped window would fail open.
func durationOrZero(n int, unit time.Duration) time.Duration {
	if int64(n) > math.MaxInt64/int64(unit) || int64(n) < math.MinInt64/int64(unit) {
		return 0
	}
	return time.Duration(n) * unit
}

// substanceCacheTTL caps verdict staleness: ~1 substance query per pair per minute regardless of
// request rate, and a pair crossing the floor flips within a minute.
const substanceCacheTTL = 60 * time.Second

// substanceCacheMax bounds the verdict cache. An explorer build measures more pairs than this
// within a TTL, so overflow first sweeps expired verdicts and drops the whole map only if still full.
const substanceCacheMax = 8192

// substanceLoggedMax bounds the last-logged-state map; a key costs a string and a bool.
const substanceLoggedMax = 1 << 16

type substanceVerdict struct {
	allowed  bool
	floor    SubstanceFloor
	evidence SubstanceEvidence
	expires  time.Time
	// unlogged marks a prefetched verdict no caller has read yet: its transition is logged on first use, so the log names only
	// markets a request was judged on.
	unlogged bool
}

// verdict returns the cached entry as a [SubstanceVerdict]; the evidence
// is a copy, so a caller cannot write through it into the cache.
func (e substanceVerdict) verdict() SubstanceVerdict {
	ev := e.evidence
	return SubstanceVerdict{Allowed: e.allowed, Measured: true, Floor: e.floor, Evidence: &ev}
}

// SubstanceEvidence is the measurement a verdict was reached on (the alias union of Base and Quote, its figures, the policy applied).
type SubstanceEvidence struct {
	Base, Quote canonical.Asset
	// Window is the trailing measurement window (Policy.Window).
	Window     time.Duration
	MeasuredAt time.Time
	// WindowEnd is the measurement instant for a live verdict and the
	// grain-truncated instant for a point-in-time one.
	WindowEnd time.Time
	// VolumeUSD is the store's decimal string, verbatim (ADR-0003).
	VolumeUSD     string
	Buckets       int64
	ValuedBuckets int64
	SpanSeconds   int64
	// Policy is the policy actually applied: the hour-grain one for an old
	// point-in-time instant, not the gate's live policy.
	Policy SubstancePolicy
	Floor  SubstanceFloor
}

// SubstanceVerdict is one pair's substance answer with its evidence.
type SubstanceVerdict struct {
	Allowed  bool
	Measured bool
	Floor    SubstanceFloor
	Evidence *SubstanceEvidence
}

// SubstanceGate is the serving-side thin-market gate.
type SubstanceGate struct {
	store  SubstanceStore
	policy SubstancePolicy
	logger *slog.Logger
	now    func() time.Time // nil → time.Now

	mu    sync.Mutex
	cache map[string]substanceVerdict
	// atCache holds point-in-time verdicts, keyed by pair + grain + truncated instant. Separate
	// from `cache` because the instant is caller-chosen: a client walking timestamps can fill
	// this map at will, and its overflow reset must not evict the LIVE verdicts.
	atCache map[string]substanceVerdict
	// logged is the last verdict logged per pair, kept apart from `cache` so an eviction does not
	// re-log every withheld pair as a first observation.
	logged map[string]bool
}

// SubstanceGateOptions configures [NewSubstanceGate]; a nil Logger disables logging only.
type SubstanceGateOptions struct {
	Policy SubstancePolicy
	Logger *slog.Logger
}

// Policy returns the resolved (defaults-applied) policy, for deriving a RELATED policy from the same operator-configured floor.
func (g *SubstanceGate) Policy() SubstancePolicy {
	if g == nil {
		return SubstancePolicy{}.withDefaults()
	}
	return g.policy
}

// NewSubstanceGate builds a gate and logs the floors it enforces, defaults resolved, since an unset key runs at a value no config file shows.
func NewSubstanceGate(store SubstanceStore, opts SubstanceGateOptions) *SubstanceGate {
	g := &SubstanceGate{
		store:   store,
		policy:  opts.Policy.withDefaults(),
		logger:  opts.Logger,
		cache:   make(map[string]substanceVerdict),
		atCache: make(map[string]substanceVerdict),
		logged:  make(map[string]bool),
	}
	if g.logger != nil {
		g.logger.Info("substance gate armed",
			"min_volume_usd", g.policy.MinVolumeUSD.RatString(), "min_buckets", g.policy.MinBuckets,
			"min_span", g.policy.MinSpan.String(), "window", g.policy.Window.String())
	}
	return g
}

// SubstanceGated reports whether the pair is in scope: at least one leg is on-chain (native / classic / soroban), which anyone can author trades for.
func SubstanceGated(base, quote canonical.Asset) bool {
	onChain := func(a canonical.Asset) bool {
		switch a.Type {
		case canonical.AssetNative, canonical.AssetClassic, canonical.AssetSoroban:
			return true
		default:
			return false
		}
	}
	return onChain(base) || onChain(quote)
}

// SubstanceVerdicter is the per-pair seam [AssetSubstanceVerdict] folds over.
type SubstanceVerdicter interface {
	Probe(ctx context.Context, base, quote canonical.Asset) (allowed, measured bool, floor SubstanceFloor)
}

// fiatUSD is the USD quote every asset-level verdict tries.
var fiatUSD = func() canonical.Asset {
	a, err := canonical.NewFiatAsset("USD")
	if err != nil {
		panic(err)
	}
	return a
}()

// AssetSubstanceVerdict is the gate's answer for one asset's USD price rather than one pair: allowed when out of scope, XLM in any spelling, or ANY backing quote clears the floor; a nil gate allows.
func AssetSubstanceVerdict(
	ctx context.Context, gate SubstanceVerdicter, asset canonical.Asset,
	usdPegs []canonical.Asset, surface string,
) (allowed, measured bool) {
	allowed, measured, floor, _ := assetSubstance(ctx, gate, asset, usdPegs)
	if !allowed {
		countVerdict(surface, false, measured, floor)
	}
	return allowed, measured
}

// PairSubstanceVerdict is the strict single-pair answer: allowed only when (base, quote) was measured and cleared the floor.
// A refusal is counted on `surface`.
func PairSubstanceVerdict(ctx context.Context, gate SubstanceVerdicter, base, quote canonical.Asset, surface string) bool {
	allowed, measured, floor := gate.Probe(ctx, base, quote)
	if allowed && measured {
		return true
	}
	countVerdict(surface, false, measured, floor)
	return false
}

// AssetSubstanceVerdictThinServed is [AssetSubstanceVerdict] for include_thin callers.
func AssetSubstanceVerdictThinServed(
	ctx context.Context, gate SubstanceVerdicter, asset canonical.Asset,
	usdPegs []canonical.Asset, surface string,
) (allowed, measured bool, floor SubstanceFloor) {
	allowed, measured, floor, _ = assetSubstance(ctx, gate, asset, usdPegs)
	if !allowed && !measured {
		countVerdict(surface, false, false, floor)
	}
	return allowed, measured, floor
}

// AssetSubstanceBook is [AssetSubstanceVerdictThinServed] naming, on a measured refusal, the backing quote whose market got
// furthest, for a caller that judges that one book at its own chokepoint and so counts the refusal once.
func AssetSubstanceBook(
	ctx context.Context, gate SubstanceVerdicter, asset canonical.Asset,
	usdPegs []canonical.Asset, surface string,
) (allowed, measured bool, book canonical.Asset) {
	allowed, measured, floor, book := assetSubstance(ctx, gate, asset, usdPegs)
	if !allowed && !measured {
		countVerdict(surface, false, false, floor)
	}
	return allowed, measured, book
}

// assetSubstance is the uncounted fold shared by the asset verdicts; book is the refused quote whose market got furthest.
func assetSubstance(
	ctx context.Context, gate SubstanceVerdicter, asset canonical.Asset, usdPegs []canonical.Asset,
) (allowed, measured bool, floor SubstanceFloor, book canonical.Asset) {
	if gate == nil {
		return true, true, FloorNone, canonical.Asset{}
	}
	switch asset.Type {
	case canonical.AssetNative:
		return true, true, FloorNone, canonical.Asset{}
	case canonical.AssetClassic, canonical.AssetSoroban:
	default:
		return true, true, FloorNone, canonical.Asset{}
	}
	// The XLM SAC is XLM, whose USD price is native's.
	if slices.ContainsFunc(canonical.AssetAliases(asset), func(a canonical.Asset) bool { return a.Type == canonical.AssetNative }) {
		return true, true, FloorNone, canonical.Asset{}
	}
	quotes := append([]canonical.Asset{canonical.NativeAsset(), fiatUSD}, usdPegs...)
	measured = true
	for _, quote := range quotes {
		if asset.Equal(quote) {
			continue
		}
		ok, m, f := gate.Probe(ctx, asset, quote)
		if ok && m {
			return true, true, FloorNone, canonical.Asset{}
		}
		if !m {
			measured = false
			continue
		}
		if book.IsZero() || floorRank[f] > floorRank[floor] {
			book = quote
		}
		floor = furthestFloor(floor, f)
	}
	return false, measured, floor, book
}

// SubstanceFloor names the floor a withheld market failed (the `floor` label on obs.PriceServeSubstanceWithheldTotal).
type SubstanceFloor string

const (
	// FloorNone: every floor cleared.
	FloorNone SubstanceFloor = ""
	// FloorBuckets: too few distinct active buckets in the window.
	FloorBuckets SubstanceFloor = "buckets"
	// FloorSpan: the active buckets span too little wall-clock.
	FloorSpan SubstanceFloor = "span"
	// FloorVolume: USD volume below the floor over a mostly USD-valued market.
	FloorVolume SubstanceFloor = "volume"
	// FloorVolumeUnvalued: volume below the floor AND under half the active buckets carried a USD
	// valuation (a SEP-41/SEP-41 pair, or an XLM anchor outage). Still withheld: an unvaluable
	// market's volume cannot be verified, and waiving the floor would admit exactly the
	// self-minted pair the gate exists for.
	FloorVolumeUnvalued SubstanceFloor = "volume_unvalued"
)

// floorRank orders floors by how far a market got through the checks.
var floorRank = map[SubstanceFloor]int{
	FloorNone: 0, FloorBuckets: 1, FloorSpan: 2, FloorVolume: 3, FloorVolumeUnvalued: 4,
}

// furthestFloor picks the floor of the refused quote that got further; the best market names why.
func furthestFloor(a, b SubstanceFloor) SubstanceFloor {
	if floorRank[b] > floorRank[a] {
		return b
	}
	return a
}

// countVerdict records a withheld/unmeasured decision; an allowed one is not counted.
func countVerdict(surface string, allowed, measured bool, floor SubstanceFloor) {
	switch {
	case !measured:
		obs.PriceServeSubstanceUnmeasuredTotal.WithLabelValues(surface).Inc()
	case !allowed:
		obs.PriceServeSubstanceWithheldTotal.WithLabelValues(surface, string(floor)).Inc()
	}
}

// SubstanceOK is the pure decision: does the measured substance clear the policy floor? Exact-rational volume compare; an unparseable volume counts as zero (fail-closed).
func SubstanceOK(volumeUSD *big.Rat, buckets, spanSeconds int64, policy SubstancePolicy) bool {
	return FailedFloor(volumeUSD, buckets, buckets, spanSeconds, policy) == FloorNone
}

// FailedFloor is [SubstanceOK] naming the first failed floor, or [FloorNone].
func FailedFloor(volumeUSD *big.Rat, buckets, valuedBuckets, spanSeconds int64, policy SubstancePolicy) SubstanceFloor {
	if volumeUSD == nil {
		volumeUSD = new(big.Rat)
	}
	switch {
	case buckets < policy.MinBuckets:
		return FloorBuckets
	case time.Duration(spanSeconds)*time.Second < policy.MinSpan:
		return FloorSpan
	case volumeUSD.Cmp(policy.MinVolumeUSD) < 0:
		if 2*valuedBuckets < buckets {
			return FloorVolumeUnvalued
		}
		return FloorVolume
	}
	return FloorNone
}

// Allowed reports whether an aggregated price claim for (base, quote) may be served, measured over the ALIAS UNION of the pair's spellings; `surface` is a low-cardinality metric label, never a pair string.
func (g *SubstanceGate) Allowed(ctx context.Context, base, quote canonical.Asset, surface string) bool {
	allowed, measured := g.Verdict(ctx, base, quote, surface)
	return allowed || !measured
}

// Verdict is [SubstanceGate.Allowed] without the fail-open: measured is false (and allowed false) when a store error or deadline prevented a verdict.
func (g *SubstanceGate) Verdict(ctx context.Context, base, quote canonical.Asset, surface string) (allowed, measured bool) {
	allowed, measured, floor := g.Probe(ctx, base, quote)
	countVerdict(surface, allowed, measured, floor)
	return allowed, measured
}

// Probe is [SubstanceGate.Verdict] without the metrics, also naming the failed floor, for a caller that folds several pairs into one decision and counts it itself.
func (g *SubstanceGate) Probe(ctx context.Context, base, quote canonical.Asset) (allowed, measured bool, floor SubstanceFloor) {
	v := g.Measure(ctx, base, quote)
	return v.Allowed, v.Measured, v.Floor
}

// Measure is the live verdict with its evidence, uncounted.
func (g *SubstanceGate) Measure(ctx context.Context, base, quote canonical.Asset) SubstanceVerdict {
	if g == nil || !SubstanceGated(base, quote) {
		return SubstanceVerdict{Allowed: true, Measured: true}
	}
	key := pairCacheKey(base, quote)
	now := g.clock()
	g.mu.Lock()
	if prior, ok := g.cache[key]; ok && now.Before(prior.expires) {
		if !prior.unlogged {
			g.mu.Unlock()
			return prior.verdict()
		}
		prior.unlogged = false
		g.cache[key] = prior
		priorAllowed, hadPrior := g.noteLogged(key, prior.allowed)
		g.mu.Unlock()
		g.logTransition(base, quote, prior.allowed, prior.floor, hadPrior, priorAllowed)
		return prior.verdict()
	}
	g.mu.Unlock()

	entry, measured := g.measureUnion(ctx, base, quote, g.policy, now, now,
		func(ctx context.Context, bases, quotes []canonical.Asset) (timescale.MarketSubstance, error) {
			return g.store.PairMarketSubstance(ctx, bases, quotes, g.policy.Window)
		})
	if !measured {
		// Not cached, so the next request re-measures.
		return SubstanceVerdict{}
	}
	g.remember(key, base, quote, &entry, now)
	return entry.verdict()
}

// remember caches a live verdict measured at now for [substanceCacheTTL] and logs a transition.
func (g *SubstanceGate) remember(key string, base, quote canonical.Asset, entry *substanceVerdict, now time.Time) {
	entry.expires = now.Add(substanceCacheTTL)
	g.mu.Lock()
	g.cache = sweepOrReset(g.cache, now)
	g.cache[key] = *entry
	priorAllowed, hadPrior := g.noteLogged(key, entry.allowed)
	g.mu.Unlock()
	g.logTransition(base, quote, entry.allowed, entry.floor, hadPrior, priorAllowed)
}

// noteLogged records allowed as key's last logged verdict and returns the one before; g.mu must be held.
func (g *SubstanceGate) noteLogged(key string, allowed bool) (priorAllowed, hadPrior bool) {
	priorAllowed, hadPrior = g.logged[key]
	if len(g.logged) >= substanceLoggedMax {
		g.logged = make(map[string]bool)
	}
	g.logged[key] = allowed
	return priorAllowed, hadPrior
}

// unmeasured is the distinct gated pairs of pairs with no live verdict at now, each with its alias-union read.
func (g *SubstanceGate) unmeasured(pairs []canonical.Pair, now time.Time) (todo []canonical.Pair, reads []timescale.SubstanceRead) {
	seen := make(map[string]bool, len(pairs))
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, p := range pairs {
		key := pairCacheKey(p.Base, p.Quote)
		if seen[key] || !SubstanceGated(p.Base, p.Quote) {
			continue
		}
		seen[key] = true
		if prior, ok := g.cache[key]; ok && now.Before(prior.expires) {
			continue
		}
		todo = append(todo, p)
		reads = append(reads, timescale.SubstanceRead{Bases: canonical.AssetAliases(p.Base), Quotes: canonical.AssetAliases(p.Quote)})
	}
	return todo, reads
}

// Prefetch measures, in one statement, every gated pair that has no live verdict and caches each exactly as
// [SubstanceGate.Measure] would have at this instant, its transition logged when a caller first reads it. It decides nothing: a pair it does not fill (a store without the set
// form, a failed read, a rejected key) is measured by its own Measure as before.
func (g *SubstanceGate) Prefetch(ctx context.Context, pairs []canonical.Pair) {
	if g == nil {
		return
	}
	set, ok := g.store.(MarketSubstanceSetReader)
	if !ok {
		return
	}
	now := g.clock()
	todo, reads := g.unmeasured(pairs, now)
	if len(todo) == 0 {
		return
	}
	res, err := set.PairMarketSubstanceSet(ctx, reads, g.policy.Window)
	if err != nil || len(res) != len(todo) {
		if g.logger != nil && ctx.Err() == nil {
			g.logger.Warn("substance gate: set measurement failed — pairs fall back to single reads", "pairs", len(todo), "err", err)
		}
		return
	}
	for i, p := range todo {
		if res[i].Err != nil {
			continue
		}
		entry := substanceVerdictOf(res[i].Value, p.Base, p.Quote, g.policy, now, now)
		entry.expires, entry.unlogged = now.Add(substanceCacheTTL), true
		key := pairCacheKey(p.Base, p.Quote)
		g.mu.Lock()
		// A verdict a Measure cached while the statement ran is at least as new.
		if prior, ok := g.cache[key]; !ok || !now.Before(prior.expires) {
			g.cache = sweepOrReset(g.cache, now)
			g.cache[key] = entry
		}
		g.mu.Unlock()
	}
}

// sweepOrReset makes room in a full verdict cache: expired entries go first, so a burst of cold
// pairs does not evict the live hot set; the map is dropped only when every entry is still live.
func sweepOrReset(m map[string]substanceVerdict, now time.Time) map[string]substanceVerdict {
	if len(m) < substanceCacheMax {
		return m
	}
	for k, v := range m {
		if !now.Before(v.expires) {
			delete(m, k)
		}
	}
	if len(m) >= substanceCacheMax {
		return make(map[string]substanceVerdict)
	}
	return m
}

// logTransition logs a verdict on TRANSITIONS only (first observation, or a flip): the steady
// state of hundreds of thin pairs re-measured every TTL is too noisy. The metric is the volume
// signal, the log the change signal.
func (g *SubstanceGate) logTransition(base, quote canonical.Asset, allowed bool, floor SubstanceFloor, hadPrior, priorAllowed bool) {
	if g.logger == nil {
		return
	}
	if !allowed && (!hadPrior || priorAllowed) {
		g.logger.Warn("substance gate: aggregated price withheld — trailing market below serve floor",
			"base", base.String(), "quote", quote.String(), "floor", string(floor))
	} else if allowed && hadPrior && !priorAllowed {
		g.logger.Info("substance gate: pair recovered above the serve floor — price serving resumed",
			"base", base.String(), "quote", quote.String())
	}
}

// measureUnion is the alias-union measurement shared by the live and point-in-time gates: `read` measures all spellings of base
// against all of quote as ONE market (a per-spelling fold would count legs trading in the same minutes repeatedly). measured=false
// means an infrastructure error; the entry's expiry is unset.
func (g *SubstanceGate) measureUnion(
	ctx context.Context, base, quote canonical.Asset, policy SubstancePolicy, measuredAt, windowEnd time.Time,
	read func(ctx context.Context, bases, quotes []canonical.Asset) (timescale.MarketSubstance, error),
) (entry substanceVerdict, measured bool) {
	sub, err := read(ctx, canonical.AssetAliases(base), canonical.AssetAliases(quote))
	if err != nil {
		if g.logger != nil && ctx.Err() == nil {
			g.logger.Warn("substance gate: measurement failed — no verdict for the pair",
				"base", base.String(), "quote", quote.String(), "err", err)
		}
		return substanceVerdict{}, false
	}
	return substanceVerdictOf(sub, base, quote, policy, measuredAt, windowEnd), true
}

// substanceVerdictOf judges one alias-union measurement against policy; the expiry is unset.
func substanceVerdictOf(
	sub timescale.MarketSubstance, base, quote canonical.Asset, policy SubstancePolicy, measuredAt, windowEnd time.Time,
) substanceVerdict {
	vol, ok := new(big.Rat).SetString(sub.VolumeUSD)
	if !ok {
		// An unparsable volume verifies nothing, so it fails the volume leg.
		vol = new(big.Rat)
	}
	floor := FailedFloor(vol, sub.Buckets, sub.ValuedBuckets, sub.SpanSeconds, policy)
	return substanceVerdict{
		allowed: floor == FloorNone,
		floor:   floor,
		evidence: SubstanceEvidence{
			Base: base, Quote: quote, Window: policy.Window,
			MeasuredAt: measuredAt.UTC(), WindowEnd: windowEnd.UTC(),
			VolumeUSD: sub.VolumeUSD, Buckets: sub.Buckets, ValuedBuckets: sub.ValuedBuckets,
			SpanSeconds: sub.SpanSeconds, Policy: policy, Floor: floor,
		},
	}
}

// hourGrainPolicy is the floor for legs counted at HOUR grain ([SubstanceGate.AllowedAt]): the strictest floor that never refuses a
// market the minute-grain policy p admits. n distinct minutes fill at least ceil(n/60) hours; minutes S apart sit at least floor(S/1h)
// hours apart; volume is grain-independent.
func hourGrainPolicy(p SubstancePolicy) SubstancePolicy {
	const minutesPerHour = int64(time.Hour / time.Minute)
	h := p
	h.MinBuckets = (p.MinBuckets + minutesPerHour - 1) / minutesPerHour
	h.MinSpan = p.MinSpan.Truncate(time.Hour)
	if h.MinSpan >= time.Hour && h.MinBuckets < 2 {
		h.MinBuckets = 2
	}
	return h
}

// policyAt returns the grain a point-in-time measurement is counted at and its floor, for an instant `age` behind now. Inside
// [timescale.PriceAtMinuteRungMaxAge] the served number can be a raw prices_1m bucket (attacker-authorable), so live grain applies;
// past it the reader serves hour/day bars and legs are counted on prices_1h.
func (g *SubstanceGate) policyAt(age time.Duration) (timescale.HistoryGranularity, SubstancePolicy) {
	if age <= timescale.PriceAtMinuteRungMaxAge {
		return timescale.Granularity1m, g.policy
	}
	return timescale.Granularity1h, hourGrainPolicy(g.policy)
}

// AllowedAt reports whether an aggregated price claim for (base, quote) AS OF `at` may be served: substance is measured over the window ending at `at` (closed buckets, alias union), not now.
func (g *SubstanceGate) AllowedAt(ctx context.Context, base, quote canonical.Asset, at time.Time, surface string) bool {
	v := g.MeasureAt(ctx, base, quote, at)
	countVerdict(surface, v.Allowed, v.Measured, v.Floor)
	return v.Allowed || !v.Measured
}

// MeasureAt is [SubstanceGate.AllowedAt]'s verdict with its evidence, uncounted.
func (g *SubstanceGate) MeasureAt(ctx context.Context, base, quote canonical.Asset, at time.Time) SubstanceVerdict {
	if g == nil || !SubstanceGated(base, quote) {
		return SubstanceVerdict{Allowed: true, Measured: true}
	}
	now := g.clock()
	asOf := at.UTC()
	if asOf.After(now) {
		asOf = now.UTC()
	}
	grain, policy := g.policyAt(now.Sub(asOf))
	// Truncating changes no verdict's upper edge, makes the window whole buckets and the key shareable.
	asOf = asOf.Truncate(grain.BucketDuration())
	key := pairCacheKey(base, quote) + "\x00" + string(grain) + "\x00" + strconv.FormatInt(asOf.Unix(), 10)

	g.mu.Lock()
	prior, hadPrior := g.atCache[key]
	g.mu.Unlock()
	if hadPrior && now.Before(prior.expires) {
		return prior.verdict()
	}

	entry, measured := g.measureUnion(ctx, base, quote, policy, now, asOf,
		func(ctx context.Context, bases, quotes []canonical.Asset) (timescale.MarketSubstance, error) {
			return g.store.PairMarketSubstanceAt(ctx, bases, quotes, asOf, policy.Window, grain)
		})
	if !measured {
		return SubstanceVerdict{}
	}
	entry.expires = now.Add(substanceCacheTTL)
	g.mu.Lock()
	g.atCache = sweepOrReset(g.atCache, now)
	g.atCache[key] = entry
	g.mu.Unlock()
	return entry.verdict()
}

func (g *SubstanceGate) clock() time.Time {
	if g.now != nil {
		return g.now()
	}
	return time.Now()
}

// pairCacheKey is direction-insensitive: (A,B) and (B,A) share a verdict.
func pairCacheKey(base, quote canonical.Asset) string {
	b, q := base.String(), quote.String()
	if b > q {
		b, q = q, b
	}
	return b + "\x00" + q
}
