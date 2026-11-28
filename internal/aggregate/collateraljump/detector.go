// Package collateraljump watches every lending-pool collateral asset's on-chain price for a 5-minute move against its trailing
// 24h average. It is a shadow detector: it sets a gauge and logs a line, and never writes a row, freezes or excludes a price,
// changes a served value, labels an account or sends a webhook.
//
// Prices are in USDC. Each asset is read on its USDC book and, when it has one, on its XLM book multiplied by XLM/USDC over
// the same windows, so a move of XLM itself cancels out of the XLM route; the larger move of the two is reported. USDC is the
// numeraire and gets no observation.
package collateraljump

import (
	"context"
	"errors"
	"log/slog"
	"math/big"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/canonical"
	"github.com/Stellar-Index/StellarIndex/internal/divergence"
	"github.com/Stellar-Index/StellarIndex/internal/obs"
	"github.com/Stellar-Index/StellarIndex/internal/sources/blend"
	"github.com/Stellar-Index/StellarIndex/internal/sources/blnt"
	"github.com/Stellar-Index/StellarIndex/internal/storage/timescale"
)

const (
	// Window and Baseline are the rule's two VWAP windows; the baseline is the 24h before the window, so the window's own trades
	// cannot pull the average toward them.
	Window   = 5 * time.Minute
	Baseline = 24 * time.Hour
	// closeLag keeps a window clear of prices_1m's refresh (30 s end_offset plus its schedule) before it is read.
	closeLag = 2 * time.Minute
	// collateralRefresh re-reads which reserves are collateral; reserve configs change by admin event, rarely.
	collateralRefresh = time.Hour
	// runTimeout bounds one window's reads.
	runTimeout = 2 * time.Minute
)

// Circle's USDC: classic issuer and the pubnet SAC that the Reflector DEX feed quotes in.
const (
	usdcClassic = "USDC-GA5ZSEJYB37JRC5AVCIA5MOP4RHTM335X2KGX3IHOJAPP5RE34K4KZVN"
	usdcSAC     = "CCW67TSZV3SSS2HXMBQ5JFGCKJNXKZM7UQUWUZPUTHXSTZLEO7SJMI75"
)

// LendingReader lists the registered lending pools and their applied reserve configs (*timescale.Store).
type LendingReader interface {
	ListProtocolContracts(ctx context.Context, source string) ([]timescale.ProtocolContract, error)
	BlendReserveConfigs(ctx context.Context, pool string) (map[string]blend.ReserveConfig, error)
	BLNTReserveConfigMetadata(ctx context.Context, pool string) (map[string][]byte, error)
}

// PriceReader is the served-tier price seam (*timescale.Store).
type PriceReader interface {
	PairWindowSums(ctx context.Context, baseKeys, quoteKeys []string, baselineStart, windowStart, windowEnd time.Time) (window, baseline timescale.PairWindowSums, err error)
	LatestOracleObservationSince(ctx context.Context, source string, baseKeys, quoteKeys []string, since time.Time) (*canonical.OracleUpdate, error)
}

// Reserve is one collateral reserve: its token contract and decimals from the reserve config.
type Reserve struct {
	ID       string
	Decimals uint32
}

// Detector evaluates each closed 5-minute window once.
type Detector struct {
	lending    LendingReader
	prices     PriceReader
	resolveSAC atomic.Pointer[func(ctx context.Context, contractID string) (string, bool)]
	logger     *slog.Logger
	now        func() time.Time

	reserves   []Reserve
	reservesAt time.Time
	lastWindow time.Time
	emitted    map[series]bool
}

type series struct{ asset, rule string }

// Options configures [New].
type Options struct {
	// Logger defaults to slog.Default.
	Logger *slog.Logger
}

// New builds a Detector.
func New(lending LendingReader, prices PriceReader, opts Options) *Detector {
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	return &Detector{lending: lending, prices: prices, logger: logger, now: func() time.Time { return time.Now().UTC() }, emitted: map[series]bool{}}
}

// SetResolveSAC wires the lake's SAC-to-classic lookup once it answers; until then a classic asset's SAC reserve is read
// through the alias registry only. Safe concurrently with Run.
func (d *Detector) SetResolveSAC(f func(ctx context.Context, contractID string) (string, bool)) {
	d.resolveSAC.Store(&f)
}

// Run evaluates every newly closed window, checking once a minute, until ctx is cancelled.
func (d *Detector) Run(ctx context.Context) error {
	tick := time.NewTicker(time.Minute)
	defer tick.Stop()
	for {
		if end := d.now().Add(-closeLag).Truncate(Window); end.After(d.lastWindow) {
			d.lastWindow = end
			runCtx, cancel := context.WithTimeout(ctx, runTimeout)
			d.EvaluateWindow(runCtx, end)
			cancel()
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		}
	}
}

// EvaluateWindow observes the window [end-5m, end) for every collateral asset and replaces the gauge's series with this
// window's observations; an asset without one has no series.
func (d *Detector) EvaluateWindow(ctx context.Context, end time.Time) {
	d.refreshReserves(ctx)
	memo := map[string]legSums{}
	got := map[series]*big.Rat{}
	for _, r := range d.reserves {
		d.observe(ctx, r, end, memo, got)
	}
	for s := range d.emitted {
		if _, ok := got[s]; !ok {
			obs.LendingCollateralPriceJump.DeleteLabelValues(s.asset, s.rule)
			delete(d.emitted, s)
		}
	}
	for s, m := range got {
		f, _ := m.Float64() // i128:ok a fractional move exported to a gauge; the firing decision is made on the exact big.Rat
		obs.LendingCollateralPriceJump.WithLabelValues(s.asset, s.rule).Set(f)
		d.emitted[s] = true
		if Fires(m) {
			d.logger.Warn("collateral price moved against its 24h average",
				"asset", s.asset, "rule", s.rule, "move_pct", new(big.Rat).Mul(m, big.NewRat(100, 1)).FloatString(2), "window_end", end)
		}
	}
}

// refreshReserves re-reads the collateral set when it is older than collateralRefresh; a failed read keeps the last good set.
func (d *Detector) refreshReserves(ctx context.Context) {
	if d.reserves != nil && d.now().Sub(d.reservesAt) < collateralRefresh {
		return
	}
	rs, dropped, err := CollateralReserves(ctx, d.lending)
	if err != nil {
		obs.LendingCollateralPriceJumpReadErrorsTotal.WithLabelValues(obs.CollateralJumpStageCollateral).Inc()
		if !errors.Is(err, context.Canceled) {
			d.logger.Warn("collateral jump: collateral read failed; keeping the last set", "err", err, "reserves", len(d.reserves))
		}
		return
	}
	if dropped > 0 {
		d.logger.Warn("collateral jump: collateral set over its cap; the rest are not observed",
			"observed", len(rs), "dropped", dropped, "cap", MaxCollateralAssets)
	}
	d.reserves, d.reservesAt = rs, d.now()
}

// MaxCollateralAssets caps the observed set and so the gauge's asset labels: pool deployment through a factory is
// permissionless, so the set is not bounded by the pools alone.
const MaxCollateralAssets = 64

// CollateralReserves is every reserve with a collateral factor above zero in a pool whose reserves /v1/lending serves (a
// Blend pool deployed by a known Blend factory, or a pool of the BLNT factory), sorted by id and cut at MaxCollateralAssets;
// dropped counts the reserves past the cap.
func CollateralReserves(ctx context.Context, l LendingReader) (out []Reserve, dropped int, err error) {
	byID := map[string]Reserve{}
	if err := addBlendCollateral(ctx, l, byID); err != nil {
		return nil, 0, err
	}
	if err := addBLNTCollateral(ctx, l, byID); err != nil {
		return nil, 0, err
	}
	out = make([]Reserve, 0, len(byID))
	for _, r := range byID {
		out = append(out, r)
	}
	slices.SortFunc(out, func(a, b Reserve) int { return strings.Compare(a.ID, b.ID) })
	if len(out) > MaxCollateralAssets {
		return out[:MaxCollateralAssets], len(out) - MaxCollateralAssets, nil
	}
	return out, 0, nil
}

func addCollateral(byID map[string]Reserve, asset string, cfg blend.ReserveConfig) {
	if _, seen := byID[asset]; !seen && cfg.CFactor > 0 {
		byID[asset] = Reserve{ID: asset, Decimals: cfg.Decimals}
	}
}

// addBlendCollateral reads the registry's Blend pools with a known factory lineage, the pools BlendPoolVersion serves.
func addBlendCollateral(ctx context.Context, l LendingReader, byID map[string]Reserve) error {
	pools, err := l.ListProtocolContracts(ctx, blend.SourceName)
	if err != nil {
		return err
	}
	for _, p := range pools {
		if blend.PoolVersionForFactory(p.FactoryID) == blend.PoolVersionUnknown {
			continue
		}
		cfgs, err := l.BlendReserveConfigs(ctx, p.ContractID)
		if err != nil {
			return err
		}
		for a, c := range cfgs {
			addCollateral(byID, a, c)
		}
	}
	return nil
}

// addBLNTCollateral reads the registry's pools deployed by the BLNT pool factory.
func addBLNTCollateral(ctx context.Context, l LendingReader, byID map[string]Reserve) error {
	pools, err := l.ListProtocolContracts(ctx, blnt.SourceName)
	if err != nil {
		return err
	}
	for _, p := range pools {
		if p.FactoryID != blnt.MainnetPoolFactory {
			continue
		}
		meta, err := l.BLNTReserveConfigMetadata(ctx, p.ContractID)
		if err != nil {
			return err
		}
		for a, b := range meta {
			if c, err := blnt.ParseReserveConfigMetadata(b); err == nil {
				addCollateral(byID, a, c)
			}
		}
	}
	return nil
}

// observe records the reserve's Rule 1 and Rule 2 moves into got; a read error is counted and leaves that rule unobserved.
func (d *Detector) observe(ctx context.Context, r Reserve, end time.Time, memo map[string]legSums, got map[series]*big.Rat) {
	asset, ok := d.assetOf(ctx, r.ID)
	if !ok || asset.String() == usdcClassic || r.ID == usdcSAC {
		return
	}
	keys := onChainKeys(asset, r.ID)
	routes, err := d.routes(ctx, asset, keys, end, memo)
	if err != nil {
		obs.LendingCollateralPriceJumpReadErrorsTotal.WithLabelValues(obs.CollateralJumpStageVWAP).Inc()
		d.logger.Warn("collateral jump: VWAP read failed", "asset", asset.String(), "err", err)
		return
	}
	if m, ok := vwapMove(routes); ok {
		got[series{asset.String(), RuleVWAP}] = m
	}
	m, ok, err := d.oracleMove(ctx, keys, routes, r.Decimals, end)
	if err != nil {
		obs.LendingCollateralPriceJumpReadErrorsTotal.WithLabelValues(obs.CollateralJumpStageOracle).Inc()
		d.logger.Warn("collateral jump: oracle round read failed", "asset", asset.String(), "err", err)
		return
	}
	if ok {
		got[series{asset.String(), RuleOracle}] = m
	}
}

// assetOf resolves a reserve's token contract to the asset its trades are keyed by: the lake's SAC lookup, else the alias registry.
func (d *Detector) assetOf(ctx context.Context, id string) (canonical.Asset, bool) {
	a, err := canonical.ParseAsset(id)
	if err != nil {
		return canonical.Asset{}, false
	}
	if f := d.resolveSAC.Load(); f != nil {
		if name, ok := (*f)(ctx, id); ok {
			if c, err := canonical.ParseAsset(name); err == nil {
				return c, true
			}
		}
	}
	return canonical.CanonicalAsset(a), true
}

// onChainKeys is every on-chain form of the asset (its alias family without the off-chain crypto/fiat tickers) plus extra ids.
func onChainKeys(a canonical.Asset, extra ...string) []string {
	var out []string
	for _, f := range canonical.AssetAliases(a) {
		if f.Type != canonical.AssetCrypto && f.Type != canonical.AssetFiat {
			out = append(out, f.String())
		}
	}
	for _, e := range extra {
		if !slices.Contains(out, e) {
			out = append(out, e)
		}
	}
	return out
}

// routes reads the USDC route and, for a non-XLM asset, the XLM route; the XLM/USDC leg is shared across assets through memo.
func (d *Detector) routes(ctx context.Context, asset canonical.Asset, keys []string, end time.Time, memo map[string]legSums) ([][]legSums, error) {
	usdc, xlm := onChainKeys(mustAsset(usdcClassic), usdcSAC), onChainKeys(canonical.NativeAsset())
	direct, err := d.leg(ctx, keys, usdc, end, memo)
	if err != nil {
		return nil, err
	}
	out := [][]legSums{{direct}}
	if asset.Type == canonical.AssetNative {
		return out, nil
	}
	viaXLM, err := d.leg(ctx, keys, xlm, end, memo)
	if err != nil {
		return nil, err
	}
	xlmUSDC, err := d.leg(ctx, xlm, usdc, end, memo)
	if err != nil {
		return nil, err
	}
	return append(out, []legSums{viaXLM, xlmUSDC}), nil
}

func (d *Detector) leg(ctx context.Context, base, quote []string, end time.Time, memo map[string]legSums) (legSums, error) {
	k := strings.Join(base, ",") + "|" + strings.Join(quote, ",")
	if l, ok := memo[k]; ok {
		return l, nil
	}
	start := end.Add(-Window)
	w, b, err := d.prices.PairWindowSums(ctx, base, quote, start.Add(-Baseline), start, end)
	if err != nil {
		return legSums{}, err
	}
	memo[k] = legSums{window: w, baseline: b}
	return memo[k], nil
}

// oracleMove is Rule 2: the latest Reflector DEX round, no older than the feed's staleness ceiling, against the baseline in
// USDC per whole token. Unknown decimals, no baseline or no fresh round is no observation.
func (d *Detector) oracleMove(ctx context.Context, keys []string, routes [][]legSums, decimals uint32, end time.Time) (*big.Rat, bool, error) {
	ref, ok := baselineUSD(routes, decimals)
	if !ok || decimals == 0 {
		return nil, false, nil
	}
	since := end.Add(-divergence.DefaultOracleMaxAgeReflector)
	u, err := d.prices.LatestOracleObservationSince(ctx, divergence.OracleSourceReflectorDEX, keys, onChainKeys(mustAsset(usdcClassic), usdcSAC), since)
	if err != nil {
		return nil, false, err
	}
	if u == nil || !u.Asset.IsMapped() || !u.Quote.IsMapped() || u.Price.Sign() <= 0 || u.Timestamp.Before(since) {
		return nil, false, nil
	}
	round := new(big.Rat).SetFrac(u.Price.BigInt(), new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(u.Decimals)), nil))
	return Move(round, ref), true, nil
}

func mustAsset(s string) canonical.Asset {
	a, err := canonical.ParseAsset(s)
	if err != nil {
		panic("collateraljump: " + s + ": " + err.Error())
	}
	return a
}
