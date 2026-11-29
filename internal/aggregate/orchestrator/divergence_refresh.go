package orchestrator

import (
	"context"
	"errors"
	"math/big"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/cachekeys"
	"github.com/Stellar-Index/StellarIndex/internal/canonical"
	"github.com/Stellar-Index/StellarIndex/internal/divergence"
	"github.com/Stellar-Index/StellarIndex/internal/obs"
)

// refreshDivergenceAll asks the [DivergenceRefresher] to update each pair's `div:<base>/<quote>` entry from the shortest-window VWAP this
// Tick wrote (or the pinned last-known-good for a frozen pair).
// Best-effort: errors are counted in obs.DivergenceRefreshTotal{outcome} and logged; outcomes no_vwap, parse_error, refresh_error (entry
// NOT updated; old TTL keeps counting down).
func (o *Orchestrator) refreshDivergenceAll(ctx context.Context, now time.Time) {
	// Divergence is a SECONDARY best-effort guard; a panic in it must never take the PRIMARY VWAP refresh down. Compare recovers per-reference panics; this covers the outer per-pair loop.
	defer func() {
		if r := recover(); r != nil {
			o.logger.Error("divergence refresh panicked; VWAP tick protected", "panic", r)
		}
	}()
	if o.cfg.DivergenceRefresher == nil || len(o.cfg.Windows) == 0 {
		obs.DivergenceRefresherWired.Set(0)
		return
	}
	// Set before the interval gate and the per-pair loop, so a pass that
	// never reaches an outcome still arms stellarindex_divergence_no_ok_outcomes.
	obs.DivergenceRefresherWired.Set(1)
	// Gate behind a minimum interval so the external-reference quota (CMC free tier = 10K/month) isn't exhausted; skips are visible as the outcome rate going to zero. Zero interval = every tick.
	if o.cfg.DivergenceMinInterval > 0 && !o.lastDivergenceRefreshAt.IsZero() &&
		now.Sub(o.lastDivergenceRefreshAt) < o.cfg.DivergenceMinInterval {
		return
	}
	o.lastDivergenceRefreshAt = now
	// The shortest window gives the freshest VWAP as the divergence
	// input; New sorts Windows ascending, so it is Windows[0].
	shortest := o.cfg.Windows[0]

	// Configured spellings whose VWAP read lands on the same key are one market: compared once, recorded under the canonical
	// spelling (one fan-out, one observation row, one webhook), and mirrored to the others. Keyed by the VWAP's own pair.
	recorded := make(map[string]canonical.Pair)
	for _, pair := range o.cfg.Pairs {
		if err := ctx.Err(); err != nil {
			return
		}
		o.refreshOneDivergence(ctx, pair, shortest, now, recorded)
	}
}

// refreshOneDivergence runs one configured pair's step of [Orchestrator.refreshDivergenceAll].
func (o *Orchestrator) refreshOneDivergence(
	ctx context.Context, pair canonical.Pair, window time.Duration, now time.Time, recorded map[string]canonical.Pair,
) {
	// Time the full per-pair attempt (cache lookup, parse, HTTP fan-out), labelled by outcome so `ok` latency is charted apart from fast-fail paths.
	start := time.Now()
	raw, src, err := o.cachedVWAPAcrossAliases(ctx, pair, window)
	if err != nil {
		// Cache miss is normal-path on the first tick or after
		// a freeze; log at debug so an operator looking at INFO
		// doesn't see false noise.
		obs.DivergenceRefreshTotal.WithLabelValues("no_vwap").Inc()
		obs.DivergenceRefreshDurationSeconds.WithLabelValues("no_vwap").Observe(time.Since(start).Seconds())
		o.logger.Debug("divergence refresh: no vwap in cache",
			"pair", pair.String(), "window", window, "err", err)
		return
	}
	if _, ok := new(big.Rat).SetString(raw); !ok {
		obs.DivergenceRefreshTotal.WithLabelValues("parse_error").Inc()
		obs.DivergenceRefreshDurationSeconds.WithLabelValues("parse_error").Observe(time.Since(start).Seconds())
		o.logger.Warn("divergence refresh: vwap parse failed",
			"pair", pair.String(), "raw", raw)
		return
	}
	if rec, seen := recorded[src.String()]; seen {
		o.mirrorDivergence(ctx, rec, pair)
		return
	}
	rec := canonicalPair(pair)
	for _, used := range recorded {
		if used.Equal(rec) {
			// Another VWAP key already records under the canonical spelling: a distinct market keeps its own.
			rec = pair
			break
		}
	}
	recorded[src.String()] = rec
	// The freeze belongs to the pair that owns the VWAP key, which may be a spelling other than rec.
	pinned := o.frozenLeg(pair, window) || o.frozenLeg(src, window)
	// raw goes on verbatim: it is what /v1/price serves, so divergence_observations and the webhook must carry the same digits.
	err = o.refreshPairDivergence(ctx, rec, pinned, raw, now)
	if err == nil || errors.Is(err, divergence.ErrNoReferenceResponded) {
		o.mirrorDivergence(ctx, rec, pair)
	}
	if err != nil {
		// Distinguish "all references dark" from a real refresh
		// error so a total reference outage is alertable, not silently
		// folded into the healthy path.
		outcome := "refresh_error"
		if errors.Is(err, divergence.ErrNoReferenceResponded) {
			outcome = "no_reference"
		}
		obs.DivergenceRefreshTotal.WithLabelValues(outcome).Inc()
		obs.DivergenceRefreshDurationSeconds.WithLabelValues(outcome).Observe(time.Since(start).Seconds())
		o.logger.Warn("divergence refresh failed",
			"pair", pair.String(), "outcome", outcome, "err", err)
		return
	}
	obs.DivergenceRefreshTotal.WithLabelValues("ok").Inc()
	obs.DivergenceRefreshDurationSeconds.WithLabelValues("ok").Observe(time.Since(start).Seconds())
}

// canonicalPair is pair with each leg in its alias family's canonical form ([canonical.CanonicalAsset]).
func canonicalPair(pair canonical.Pair) canonical.Pair {
	p, err := canonical.NewPair(canonical.CanonicalAsset(pair.Base), canonical.CanonicalAsset(pair.Quote))
	if err != nil {
		return pair
	}
	return p
}

// mirrorDivergence copies rec's fresh entry to the configured spelling pair so per-spelling readers (/v1/price flags,
// confidence) keep a verdict; best-effort like the refresh itself.
func (o *Orchestrator) mirrorDivergence(ctx context.Context, rec, pair canonical.Pair) {
	if rec.Equal(pair) {
		return
	}
	if err := o.cfg.DivergenceRefresher.MirrorPair(ctx, rec, pair); err != nil {
		o.logger.Warn("divergence mirror failed", "from", rec.String(), "to", pair.String(), "err", err)
	}
}

// refreshPairDivergence hands the refresher the pair's cached VWAP, as a pinned price when frozen at that window ([Orchestrator.keepFrozenVWAPAlive]).
// Judged as fresh, the refused price would read as divergence, fire divergence_warning for a pair deliberately not updating, and feed a depressed input into the confidence that is itself a freeze leg. frozenLeg covers a freeze made this tick and one still in its hold.
func (o *Orchestrator) refreshPairDivergence(
	ctx context.Context, pair canonical.Pair, pinned bool, price string, now time.Time,
) error {
	if pinned {
		return o.cfg.DivergenceRefresher.RefreshPinnedPair(ctx, pair, price, now)
	}
	return o.cfg.DivergenceRefresher.RefreshPair(ctx, pair, price, now)
}

// cachedVWAPAcrossAliases reads the pair's cached VWAP under each alias spelling, self first, and names the spelling it was
// found under: native/fiat:USD's market is recorded under crypto:XLM, so a literal read never finds it.
func (o *Orchestrator) cachedVWAPAcrossAliases(
	ctx context.Context, pair canonical.Pair, window time.Duration,
) (string, canonical.Pair, error) {
	var firstErr error
	for _, base := range canonical.AssetAliases(pair.Base) {
		for _, quote := range canonical.AssetAliases(pair.Quote) {
			raw, err := o.cache.Get(ctx, cachekeys.VWAP(base, quote, window).String()).Result()
			if err == nil {
				return raw, canonical.Pair{Base: base, Quote: quote}, nil
			}
			if firstErr == nil {
				firstErr = err
			}
		}
	}
	return "", canonical.Pair{}, firstErr
}
