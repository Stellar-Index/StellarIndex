package v1

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/aggregate"
	"github.com/Stellar-Index/StellarIndex/internal/api/v1/middleware"
	"github.com/Stellar-Index/StellarIndex/internal/cachekeys"
	"github.com/Stellar-Index/StellarIndex/internal/canonical"
	"github.com/Stellar-Index/StellarIndex/internal/obs"
	"github.com/Stellar-Index/StellarIndex/internal/pricing/readset"
	"github.com/Stellar-Index/StellarIndex/internal/pricingguard"
	"github.com/Stellar-Index/StellarIndex/internal/storage/timescale"
)

// priceBatchMaxAssets is the upper bound on asset_ids per /v1/price/batch GET (mirrors the OpenAPI
// spec).
const priceBatchMaxAssets = 100

// priceBatchMaxAssetsPOST is the asset_ids ceiling for the POST variant, which exists to raise the
// GET limit without bloating query strings.
const priceBatchMaxAssetsPOST = 1000

// DivergenceLooker consults cached divergence results when serving /v1/price; absence and read errors both leave the warning unset.
type DivergenceLooker interface {
	// DivergenceFiringFor reports whether the divergence warning is firing for the EXACT
	// (asset, quote) pair. `checked` is true only when a cached result met the worker's own
	// min_sources_for_warning quorum, so a false `firing` with checked=false is not "prices agree".
	// The verdict is quote-specific: XLM/GBP's must never leak onto an XLM/USD response.
	// window is the aggregation window the verdict compared, 0 when the record names none.
	DivergenceFiringFor(ctx context.Context, asset, quote canonical.Asset) (firing, checked bool, window time.Duration, err error)
}

// FrozenLooker reports whether a pair's latest bucket was frozen by the anomaly checker (ADR-0019); it reports the MARKER only, and read errors fall through with frozen=false.
type FrozenLooker interface {
	FrozenForPair(ctx context.Context, asset, quote canonical.Asset) (bool, error)
}

// FrozenWindowLooker is the optional per-window half of [FrozenLooker]: the aggregation windows a pair's freeze holds.
// No windows beside frozen=true means the freeze covers every window.
type FrozenWindowLooker interface {
	FrozenWindows(ctx context.Context, asset, quote canonical.Asset) (frozen bool, windows []time.Duration, err error)
}

// PriceReader is the storage-side interface for /v1/price: Redis hot path (ADR-0007) with a Timescale last-trade fallback flagged stale=true.
type PriceReader interface {
	// LatestPrice returns the most recent known price of asset in terms of quote, or
	// [ErrPriceNotFound] when the pair has no observation. sources lists the contributing
	// connectors (one for a last-trade fallback, several for VWAP); stale is true when no fresh
	// aggregated price existed and a fallback (last trade older than the freshness target) is served.
	LatestPrice(ctx context.Context, asset, quote canonical.Asset) (snapshot PriceSnapshot, sources []string, stale bool, err error)

	// RecentClosedSnapshots returns up to `n` most-recent CLOSED 1-minute VWAP snapshots, newest
	// first, for the SEP-40 `prices` passthrough. An empty slice with nil error (not
	// ErrPriceNotFound) means no closed buckets yet, so the caller can tell "unknown asset" from
	// "no history" via the asset-existence check. n is clamped to 1..200 by the caller.
	RecentClosedSnapshots(ctx context.Context, asset, quote canonical.Asset, n int) ([]PriceSnapshot, error)
}

// ErrPriceNotFound is returned by PriceReader.LatestPrice when no data exists for the pair (404).
var ErrPriceNotFound = errors.New("api: price not found for pair")

// ErrPriceWithheld means the pair has data but the thin-market substance gate refuses to publish; handlers map it to a 404 price-withheld, and the fallback chain is deliberately NOT consulted.
var ErrPriceWithheld = errors.New("api: price withheld — trailing market substance below serve floor")

// PriceWithheldReason says WHY a price was withheld (substance, scam-issuer, upstream leg); errors.Is(err, ErrPriceWithheld) still matches via Unwrap.
type PriceWithheldReason string

const (
	// PriceWithheldSubstance: the thin-market substance gate refused —
	// trailing market activity below the serve floor.
	PriceWithheldSubstance PriceWithheldReason = "substance"
	// PriceWithheldScamIssuer: a directory-flagged issuer sits on
	// either leg of the pair.
	PriceWithheldScamIssuer PriceWithheldReason = "scam_issuer"
	// PriceWithheldUpstreamLeg: a derived cross-rate's upstream leg was itself withheld.
	PriceWithheldUpstreamLeg PriceWithheldReason = "upstream_leg"
	// PriceWithheldUnattributed: a verdict that arrived without its cause; its wording claims
	// neither cause.
	PriceWithheldUnattributed PriceWithheldReason = "unattributed"
	// PriceWithheldManipulationGuard: the serving-sanity guard could not validate the bucket at
	// the requested instant ([ErrPriceAtGuarded]).
	PriceWithheldManipulationGuard PriceWithheldReason = "manipulation_guard"
	// PriceWithheldFXLeg: a closed-bucket fiat cross found no vendor FX fixing in the lookback, or the tip's fiat/fiat cross
	// found its forex snapshot past the same bound. The live rate is no substitute on a closed answer, which would depend on
	// when it was read.
	PriceWithheldFXLeg PriceWithheldReason = "fx_leg_unavailable"
	// PriceWithheldDecimalsMismatch: asset payloads only. A successful decimals read contradicts the scale the market
	// price was normalised on, so the per-whole-token figure would be off by a power of ten.
	PriceWithheldDecimalsMismatch PriceWithheldReason = "decimals_mismatch"
	// PriceWithheldSourceExcluded: a source an operator excluded (`stellarindex-ops source-exclude`) contributed to the
	// served bucket (which pools every source) or trade, and no price can be recomputed without that source.
	PriceWithheldSourceExcluded PriceWithheldReason = "source_excluded"
)

// priceWithheldReasons lists every PriceWithheldReason constant above; add a new one here too, which the fill-policy table reads.
var priceWithheldReasons = []PriceWithheldReason{
	PriceWithheldSubstance, PriceWithheldScamIssuer, PriceWithheldUpstreamLeg, PriceWithheldUnattributed,
	PriceWithheldManipulationGuard, PriceWithheldFXLeg, PriceWithheldDecimalsMismatch, PriceWithheldSourceExcluded,
}

// withheldError pairs ErrPriceWithheld with the reason it fired for.
type withheldError struct {
	reason PriceWithheldReason
	// unread: the verdict rests on a failed read (the exclusion table), so the refusal is transient, not a market fact.
	unread bool
}

func (e *withheldError) Error() string { return ErrPriceWithheld.Error() }
func (e *withheldError) Unwrap() error { return ErrPriceWithheld }

// newPriceWithheld builds an ErrPriceWithheld-compatible error carrying
// reason, for raise sites that know WHY they are withholding.
func newPriceWithheld(reason PriceWithheldReason) error {
	return &withheldError{reason: reason}
}

// PriceWithheldError is the ErrPriceWithheld a reader returns for a pricingguard verdict, carrying which gate fired.
func PriceWithheldError(w pricingguard.Withholding) error {
	return &withheldError{reason: withheldReasonFor(w), unread: w == pricingguard.WithheldExclusionsUnread}
}

func withheldReasonFor(w pricingguard.Withholding) PriceWithheldReason {
	switch w {
	case pricingguard.WithheldFlaggedIssuer:
		return PriceWithheldScamIssuer
	case pricingguard.WithheldThinMarket:
		return PriceWithheldSubstance
	case pricingguard.WithheldSourceExcluded:
		return PriceWithheldSourceExcluded
	case pricingguard.WithheldExclusionsUnread, pricingguard.NotWithheld:
	}
	return PriceWithheldUnattributed
}

// withheldBy folds the two gate seams into one verdict with pricingguard's precedence: scam gate FIRST (flagged pairs withheld
// unmeasured); a covered thin leg is released under the request's [ThinAdmission]. With scamWithheld it is the only permitted
// gate-half caller (cmd/stellarindex-api TestWithholdingGatesAreSpelledOnlyAtTheChokepoint).
func withheldBy(ctx context.Context, substance PriceSubstanceGate, scam PriceScamGate, asset, quote canonical.Asset, surface string) pricingguard.Withholding {
	if scamWithheld(ctx, scam, asset, quote, surface) {
		return pricingguard.WithheldFlaggedIssuer
	}
	if substance == nil {
		return pricingguard.NotWithheld
	}
	m, ok := substance.(PriceSubstanceMeasurer)
	if !ok {
		return pricingguard.WithholdingFor(false, substance.Allowed(ctx, asset, quote, surface))
	}
	adm := ThinAdmissionFrom(ctx)
	admit := adm.Requested() && adm.Covers(asset, quote)
	v := pricingguard.Fold(false, m.Measure(ctx, asset, quote), admit, surface)
	adm.Record(asset, quote, v)
	return v.Withholding
}

// priceWithheldReason extracts the reason err carries, or
// [PriceWithheldUnattributed] when err is the bare sentinel.
func priceWithheldReason(err error) PriceWithheldReason {
	var e *withheldError
	if errors.As(err, &e) {
		return e.reason
	}
	return PriceWithheldUnattributed
}

// PriceWithheldReasonOf is [priceWithheldReason] for producers outside this package that put a withholding on a stream.
func PriceWithheldReasonOf(err error) PriceWithheldReason { return priceWithheldReason(err) }

// PriceSubstanceGate is the serving-side thin-market gate seam, consulted directly only on paths that skip PriceReader; Allowed fails open when unmeasurable and Probe reports measured=false.
type PriceSubstanceGate interface {
	Allowed(ctx context.Context, base, quote canonical.Asset, surface string) bool
	Probe(ctx context.Context, base, quote canonical.Asset) (allowed, measured bool, floor pricingguard.SubstanceFloor)
}

// PriceSubstanceMeasurer is the optional evidence-carrying form of [PriceSubstanceGate]; a gate without it is folded through Allowed with no evidence.
type PriceSubstanceMeasurer interface {
	Measure(ctx context.Context, base, quote canonical.Asset) pricingguard.SubstanceVerdict
}

// PriceScamGate withholds the price for an asset whose ISSUER is flagged scam-class; it is the base-only half of the decision, so handlers must ask via [scamWithheld].
type PriceScamGate interface {
	Withheld(ctx context.Context, base canonical.Asset, surface string) bool
}

// PriceScamPairGate is the pair-aware [PriceScamGate]: it withholds when EITHER leg's issuer is flagged, since withholding is a property of the market, not one orientation.
type PriceScamPairGate interface {
	PriceScamGate
	WithheldPair(ctx context.Context, base, quote canonical.Asset, surface string) bool
}

// scamWithheld is the ONE spelling of the scam decision: handlers pass BOTH legs and pricingguard folds them, since per-handler
// `Withheld(base) || Withheld(quote)` drifts.
// Gates without the pair form answer base-only.
func scamWithheld(ctx context.Context, gate PriceScamGate, base, quote canonical.Asset, surface string) bool {
	if gate == nil {
		return false
	}
	if pair, ok := gate.(PriceScamPairGate); ok {
		return pair.WithheldPair(ctx, base, quote, surface)
	}
	return gate.Withheld(ctx, base, surface)
}

// writeIfScamWithheld is [scamWithheld] plus the problem write with the scam reason; a reason-free problem would tell the client the
// market is merely thin and to recompute from raw trades.
func (s *Server) writeIfScamWithheld(w http.ResponseWriter, r *http.Request, base, quote canonical.Asset, surface string) bool {
	if !scamWithheld(r.Context(), s.Scam, base, quote, surface) {
		return false
	}
	writePriceWithheldProblem(w, r, base, quote, PriceWithheldScamIssuer)
	return true
}

// writePriceWithheldProblem is the single serializer for the withheld verdict: one problem type (clients branch on it), wording by the
// gate that fired; only thin-market points at raw surfaces.
func writePriceWithheldProblem(w http.ResponseWriter, r *http.Request, asset, quote canonical.Asset, reason PriceWithheldReason) {
	writePriceWithheldProblemEvidence(w, r, asset, quote, reason, nil)
}

// writePriceWithheldProblemEvidence is [writePriceWithheldProblem] plus the substance measurement (nil: none) in the `substance` member;
// the wording never carries the numbers.
func writePriceWithheldProblemEvidence(w http.ResponseWriter, r *http.Request, asset, quote canonical.Asset, reason PriceWithheldReason, ev *SubstanceEvidence) {
	title, detail := priceWithheldWording(asset.String()+" / "+quote.String(), reason)
	if reason == "" {
		reason = PriceWithheldUnattributed
	}
	writeProblemCoverage(w, r,
		"https://api.stellarindex.io/errors/price-withheld",
		title, http.StatusNotFound, detail, nil, false, ev, reason)
}

func priceWithheldWording(pair string, reason PriceWithheldReason) (title, detail string) {
	switch reason {
	case PriceWithheldSubstance:
		return "Price withheld — market too thin to aggregate",
			"trades exist for " + pair +
				" but trailing market activity is below the serve floor, so no aggregated price is published" +
				" — read the raw market via /v1/observations, /v1/ohlc or /v1/history and apply your own judgement"
	case PriceWithheldScamIssuer:
		return "Price withheld — issuer flagged",
			"a directory-flagged issuer is on one leg of " + pair +
				", so no price is published for this market and its trades should not be used to derive one"
	case PriceWithheldUpstreamLeg:
		return "Price withheld — upstream leg withheld",
			"the price used to derive " + pair + " depends on a leg that is itself withheld, so no price is published"
	case PriceWithheldManipulationGuard:
		return "Price withheld — bucket failed the serving-sanity guard",
			"a closed bucket exists for " + pair +
				" at the requested instant, but it deviates grossly from the buckets before it (or has none to be checked against)" +
				" and no clean bucket falls within the lookback, so no price is published"
	case PriceWithheldFXLeg:
		return "Price withheld — FX leg unavailable",
			"no FX rate for " + pair + " is recent enough to serve (a closed bucket binds a vendor fixing at its close within the" +
				" lookback; /v1/price/tip needs a live forex snapshot within the same bound), so no converted price is published"
	case PriceWithheldSourceExcluded:
		return "Price withheld — contributing source excluded",
			"the latest price for " + pair + " includes, or may include, a source an operator has excluded" +
				" (a pooled bucket or trade from it, or a cached or multi-hop value that records no sources)" +
				" and cannot be recomputed without it, so no price is published"
	case PriceWithheldUnattributed, PriceWithheldDecimalsMismatch: // decimals_mismatch is asset payloads' own; /v1/price never sets it
	}
	return "Price withheld",
		"a serving-side gate (thin market or flagged issuer) declined to publish a price for " + pair
}

// writeNoPriceProblem emits the 404 for an exhausted lookup: WITHHELD when some leg reached a withholding verdict, else plain not-found
// ("we have none" vs "we decline to publish").
func writeNoPriceProblem(w http.ResponseWriter, r *http.Request, asset, quote canonical.Asset, withheld PriceWithheldReason, ev *SubstanceEvidence) {
	if withheld != "" {
		writePriceWithheldProblemEvidence(w, r, asset, quote, withheld, ev)
		return
	}
	writeProblem(w, r,
		"https://api.stellarindex.io/errors/price-not-found",
		"No price data for pair", http.StatusNotFound,
		"no trades or oracle observations for "+asset.String()+" / "+quote.String())
}

// defaultPriceQuote is /v1/price's implicit quote; parsed at init so dropping USD from the fiat allow-list panics instead of silently
// 400ing no-quote requests.
var defaultPriceQuote = mustParseAsset("fiat:USD")

// parsePriceLeg parses one leg of a price request. A `raw:<symbol>` id is a record of an unmapped oracle symbol,
// never a pair leg: asking for its price is a malformed request, not a read that failed.
func parsePriceLeg(raw string) (canonical.Asset, error) {
	a, err := canonical.ParseAsset(raw)
	if err == nil && !a.IsMapped() {
		return canonical.Asset{}, fmt.Errorf("%w: %s is an unmapped oracle symbol and has no price", canonical.ErrInvalidAsset, raw)
	}
	return a, err
}

func mustParseAsset(s string) canonical.Asset {
	a, err := canonical.ParseAsset(s)
	if err != nil {
		panic("api/v1: defaultPriceQuote " + s + " must parse: " + err.Error())
	}
	return a
}

// PriceTypeReferenceRate labels a fiat/fiat cross, as price_authority reference_rate labels a fiat listing row: a vendor's FX
// reference rates divided, never a volume-weighted average of trades, so never "vwap". A cross whose rate is past the age bound
// is withheld (fx_leg_unavailable) or flagged stale, never served unflagged.
const PriceTypeReferenceRate = "reference_rate"

// PriceSnapshot is the neutral shape returned by [PriceReader]; the handler wraps it in [Envelope].
type PriceSnapshot struct {
	// AssetID + Quote canonical strings match the request parameters.
	AssetID string `json:"asset_id"`
	Quote   string `json:"quote"`

	// Price as a decimal string — ADR-0003 forbids float here.
	// Computed by the reader from the underlying trade or CAGG row.
	Price string `json:"price"`

	// PriceType is one of "vwap", "twap", "last_trade", "peg", [PriceTypeReferenceRate]; the reader picks the best available
	// (VWAP > TWAP > last_trade). "peg" is the ONLY non-observation: the operator's standing 1:1
	// declaration, served when the direct fiat:USD read AND the XLM cross both missed.
	PriceType string `json:"price_type"`

	// PriceTier is [PriceTierStellarIssuance] on a crypto ticker read from its vetted issuance's market, which
	// IssuanceAssetID names; absent on every other price.
	PriceTier       string `json:"price_tier,omitempty"`
	IssuanceAssetID string `json:"issuance_asset_id,omitempty"`

	// ObservedAt is when the underlying trade closed (last_trade) or the aggregation-window end
	// (VWAP/TWAP). On a "peg" price nothing was observed, so it carries the declaration's
	// adoption time ([Server.declaredPegSnapshot]), not the clock. That stamp is per process and
	// resets on restart, so price_type is the durable signal.
	ObservedAt WireTime `json:"observed_at"`

	// WindowSeconds is non-zero for VWAP/TWAP — the window size.
	// Zero for last_trade.
	WindowSeconds int `json:"window_seconds,omitempty"`

	// Truncated is set only on a value served from the aggregator's
	// rolling-window cache whose coverage is known: true when the
	// window's trade read hit the row cap, so only trades after
	// CoveredFrom are all in the value. Same meaning as /v1/vwap's.
	Truncated   *bool     `json:"truncated,omitempty"`
	CoveredFrom *WireTime `json:"covered_from,omitempty"`

	// ProxyDeviation carries the proxy_deviation envelope flag from a
	// reader that does not return Flags (the tip fallbacks); never on the wire.
	ProxyDeviation bool `json:"-"`
	// PegUnchecked: the peg check behind ProxyDeviation did not answer, so its false is not a verdict.
	PegUnchecked bool `json:"-"`
	// PegReadFailed: a peg read errored (not merely missed), so the answer is degraded and not cached.
	PegReadFailed bool `json:"-"`
	// FillsWithheld: a source exclusion removed buckets from the series this snapshot was served in; never on the wire.
	FillsWithheld bool `json:"-"`
	// FillsUnread: this series stands in for a newer one withheld because the exclusions were unreadable; never on the wire.
	FillsUnread bool `json:"-"`
	// BucketSources: the sources that fed a series bucket, so a peg bucket is judged on them; never on the wire.
	BucketSources []string `json:"-"`

	// FXRate is the USD→quote fixing a closed USD-anchored cross converted
	// at: the vendor bar's exact close, quote units per 1 USD.
	FXRate string `json:"fx_rate,omitempty"`
	// FXAsOf is the bound fixing's bar close, a vendor time.
	FXAsOf *WireTime `json:"fx_as_of,omitempty"`
	// FXSource is the feed that published the bound fixing.
	FXSource string `json:"fx_source,omitempty"`
	// FXResolution is "hourly" or "daily": the grain of the bound fixing.
	FXResolution string `json:"fx_resolution,omitempty"`
	// FXValueDate, FXRateKind and FXConfidence label a daily reference rate (forex.primary = frankfurter): the day the rate is
	// for and its fx_source_policy kind and confidence. Absent under the hourly vendor.
	FXValueDate  string `json:"fx_value_date,omitempty"`
	FXRateKind   string `json:"fx_rate_kind,omitempty"`
	FXConfidence string `json:"fx_confidence,omitempty"`
	// USDLeg is the USD price a closed cross converted.
	USDLeg *USDLeg `json:"usd_leg,omitempty"`

	// Change24hPct is the signed trailing-24h percentage change vs the asset's USD price ~24h ago,
	// two fractional digits ("+1.27"). Set on batch rows only when the quote is fiat:USD and a
	// closed comparison bucket exists.
	Change24hPct *string `json:"change_24h_pct,omitempty"`

	// Confidence is the multi-factor confidence score in [0, 1] (ADR-0019), populated only on
	// `/v1/price`. Nil means "not available". On a frozen response it is the held
	// last-known-good bucket's own score, kept alive for the hold.
	Confidence *float64 `json:"confidence,omitempty"`

	// ConfidenceFactors is the per-factor decomposition that
	// accompanies Confidence. Optional with the same semantics —
	// nil means "not available".
	ConfidenceFactors *ConfidenceFactors `json:"confidence_factors,omitempty"`

	// Substance is the measurement of the thin market a price was served
	// from under `include_thin=true`; absent on every other serve.
	Substance *SubstanceEvidence `json:"substance,omitempty"`

	// Substituted: the serving-sanity guard rejected the latest closed bucket and served an older
	// last-known-good one. Internal: the handler must NOT attach confidence/composite enrichment
	// read under the CURRENT tick's Redis keys (no as-of; it would misattribute a live read to a
	// stale value). See [Server.attachConfidence] / [Server.attachCompositeFlags].
	Substituted bool `json:"-"`

	// usdLeg is set only on an ADR-0051 cross ([Server.tryUSDAnchoredFiatCross]).
	usdLeg *usdLegFacts

	// cryptoCross is set only on a crypto-quoted cross ([Server.closedUSDAnchoredCryptoCross]).
	cryptoCross *cryptoCrossLegs

	// displacedBook marks an ADR-0053 basis serve: the pair's own book was read and replaced, so its
	// pair-keyed confidence and flags describe a value that is not on the wire.
	displacedBook bool
}

// USDLeg is the USD price a derived fiat price was converted from.
type USDLeg struct {
	Price      string   `json:"price"`
	ObservedAt WireTime `json:"observed_at"`
	Sources    []string `json:"sources"`
}

// usdLegFacts is what an ADR-0051 cross inherits from its USD leg. The FX rate converts one market
// observation; it is not a second market, and the pair the aggregator freezes is the USD leg.
type usdLegFacts struct {
	sources []string        // the leg's own venues, without the FX credit
	served  canonical.Asset // alias the leg's bucket was read under; zero when a fallback answered
}

// marketSingleSource is the single_source rule shared by every price surface: exactly one market
// venue stands behind the value. An FX conversion credited in sources[] is not a venue.
func marketSingleSource(snap PriceSnapshot, sources []string) bool {
	if leg := snap.usdLeg; leg != nil {
		return len(leg.sources) == 1
	}
	if c := snap.cryptoCross; c != nil {
		return len(c.asset.sources) == 1 || len(c.quote.sources) == 1
	}
	return len(sources) == 1
}

// ConfidenceFactors mirrors `confidence.Factors` on the wire so SDK consumers need no aggregate import.
type ConfidenceFactors struct {
	ZScore          float64 `json:"z_score"`
	SourceCount     float64 `json:"source_count"`
	Diversity       float64 `json:"diversity"`
	Liquidity       float64 `json:"liquidity"`
	CrossOracle     float64 `json:"cross_oracle"`
	BaselineQuality float64 `json:"baseline_quality"`

	// CrossOracleChecked is true only when real cross-oracle reference data fed the cross_oracle
	// factor. False means "could not verify" (neutral value used), NOT "references agree".
	// CrossOracleAgreement counts independent references within the divergence threshold; 0 when
	// unchecked.
	CrossOracleChecked   bool `json:"cross_oracle_checked"`
	CrossOracleAgreement int  `json:"cross_oracle_agreement"`

	// LiquidityMeasured is true when a real USD volume fed the Liquidity factor; false means the
	// neutral 0.5 was substituted because the pair couldn't be valued in USD. The neutral sits
	// inside the measured curve's range, so it is otherwise indistinguishable from mid-liquidity.
	LiquidityMeasured bool `json:"liquidity_measured"`

	// TriangulationAgreement is the seventh confidence factor: agreement between the DIRECT price
	// and the COMPOSITE its triangulation chain implies (1.0 = agrees, halving per 4pp beyond a 2%
	// tolerance, 0.7 no-data neutral). TriangulationChecked=false means no chain or no fresh
	// composite, NOT "agrees"; the factor then has weight 0.
	TriangulationAgreement float64 `json:"triangulation_agreement"`
	TriangulationChecked   bool    `json:"triangulation_checked"`

	// BaselineAgeDays is the 30d baseline DENSITY the bootstrap cap gates on, in days-equivalent
	// of 1-minute buckets (at most 30; negative = no usable baseline), not calendar age.
	// BootstrapCapped is true when the ADR-0019 ceiling (0.5) bounded confidence because density
	// is under 28.5, so 0.5 may be the cap rather than the evidence.
	BaselineAgeDays float64 `json:"baseline_age_days"`
	BootstrapCapped bool    `json:"bootstrap_capped"`
}

// ConfidenceLooker fetches the cached confidence score for /v1/price; absent entries return `(_, false, nil)` and read errors propagate without failing the request.
type ConfidenceLooker interface {
	LookupConfidence(ctx context.Context, asset, quote canonical.Asset, window time.Duration) (PriceSnapshotConfidence, bool, error)
}

// PriceSnapshotConfidence is the read-side shape between [ConfidenceLooker] and the handler, so the storage adapter decodes once.
type PriceSnapshotConfidence struct {
	Confidence float64
	Factors    ConfidenceFactors
}

// TriangulatedPriceLooker is the fallback /v1/price consults after a Timescale miss, reading the aggregator's implied VWAPs and provenance from Redis; nil leaves triangulated-only pairs 404.
type TriangulatedPriceLooker interface {
	// LookupTriangulatedVWAP returns the cached VWAP for the pair + window. found needs a value AND
	// its observed-at stamp: without one nothing says how old it is, so it is a miss. A miss is
	// not an error; err carries Redis errors for logging.
	LookupTriangulatedVWAP(ctx context.Context, base, quote canonical.Asset, window time.Duration) (vwap CachedVWAP, found bool, err error)
}

// lookupCachedVWAP is the one read of the aggregator's VWAP cache every serve path goes through. It
// refuses a value with no observation time: stamping one would be inventing it.
func (s *Server) lookupCachedVWAP(ctx context.Context, base, quote canonical.Asset, window time.Duration) (CachedVWAP, bool, error) {
	v, found, err := s.Triangulated.LookupTriangulatedVWAP(ctx, base, quote, window)
	if err != nil || !found || v.ObservedAt.IsZero() {
		return CachedVWAP{}, false, err
	}
	return v, true, nil
}

// lookupCachedVWAPAliased walks [Server.lookupCachedVWAP] over every spelling in priority order, returning the first hit and the
// literal pair it was read under: the aggregator publishes under ONE spelling (GBP composite only as crypto:XLM/fiat:GBP).
// Callers key every per-pair marker on the returned pair. err is the first failed lookup, set only when no spelling answered:
// a miss beside it is unknown, not absent.
func (s *Server) lookupCachedVWAPAliased(ctx context.Context, bases, quotes []canonical.Asset, window time.Duration) (v CachedVWAP, base, quote canonical.Asset, found bool, err error) {
	for _, a := range bases {
		for _, q := range quotes {
			if a.Equal(q) {
				continue
			}
			got, ok, lerr := s.lookupCachedVWAP(ctx, a, q, window)
			if lerr != nil {
				if ctx.Err() == nil {
					s.logger.Warn("vwap cache lookup failed",
						"err", lerr, "asset", a.String(), "quote", q.String())
				}
				if err == nil {
					err = lerr
				}
				continue
			}
			if ok {
				return got, a, q, true, nil
			}
		}
	}
	return CachedVWAP{}, canonical.Asset{}, canonical.Asset{}, false, err
}

// CompositeMetaLooker is an OPTIONAL [TriangulatedPriceLooker] capability exposing `diverged`/`rerouted` flags; a miss or error leaves them unset and NEVER fails the request.
type CompositeMetaLooker interface {
	// LookupCompositeMeta returns the raw JSON blob under [cachekeys.VWAPCompositeMeta]; a miss is
	// found=false, and err is a real read failure for logging only.
	LookupCompositeMeta(ctx context.Context, base, quote canonical.Asset, window time.Duration) (raw []byte, found bool, err error)
}

// ─── Handler ──────────────────────────────────────────────────────

// resolveAssetOrBaseParam reads `asset` or its alias `base` (so /v1/twap URLs work); both given is a 400. Dual of `parseBaseQuote` in
// history.go; ok=false means a 400 was written.
func resolveAssetOrBaseParam(w http.ResponseWriter, r *http.Request) (string, bool) {
	rawAsset := r.URL.Query().Get("asset")
	rawBase := r.URL.Query().Get("base")
	if rawAsset != "" && rawBase != "" {
		writeProblem(w, r,
			"https://api.stellarindex.io/errors/invalid-parameter",
			"`asset` and `base` are mutually exclusive", http.StatusBadRequest,
			"both query parameters refer to the same value — pick one (this endpoint's canonical form is `asset=`; `base=` is accepted as an alias for /v1/twap compatibility)")
		return "", false
	}
	if rawAsset == "" {
		rawAsset = rawBase
	}
	if rawAsset == "" {
		writeProblem(w, r,
			"https://api.stellarindex.io/errors/missing-asset",
			"Missing asset parameter", http.StatusBadRequest,
			"asset query parameter is required (or `base=` as an alias for /v1/twap compatibility)")
		return "", false
	}
	return rawAsset, true
}

// parsePriceAssetParam delegates to the shared `asset=`-canonical resolver.
func parsePriceAssetParam(w http.ResponseWriter, r *http.Request) (string, bool) {
	return resolveAssetOrBaseParam(w, r)
}

// parsePricePairParams is handlePrice's parameter prologue (asset=/base= alias, quote default, identity-pair rejection); ok=false means a
// problem+json was written.
func (s *Server) parsePricePairParams(w http.ResponseWriter, r *http.Request) (asset, quote canonical.Asset, ok bool) {
	rawAsset, ok := parsePriceAssetParam(w, r)
	if !ok {
		return canonical.Asset{}, canonical.Asset{}, false
	}
	asset, err := parsePriceLeg(rawAsset)
	if err != nil {
		writeProblem(w, r,
			"https://api.stellarindex.io/errors/invalid-asset-id",
			"Invalid asset identifier", http.StatusBadRequest,
			err.Error())
		return canonical.Asset{}, canonical.Asset{}, false
	}

	quote, ok = parsePriceQuoteParam(w, r)
	if !ok {
		return canonical.Asset{}, canonical.Asset{}, false
	}

	if asset.Equal(quote) {
		writeProblem(w, r,
			"https://api.stellarindex.io/errors/identity-price",
			"Asset and quote are the same", http.StatusBadRequest,
			"price of an asset in itself is always 1; parameters must differ")
		return canonical.Asset{}, canonical.Asset{}, false
	}
	return asset, quote, true
}

// handlePrice serves GET /v1/price?asset=&quote= (quote defaults to fiat:USD): the last CLOSED 1m VWAP bucket (ADR-0015), byte-identical
// across regions; ?window= is rejected (ADR-0018).
// flags.stale means a last-trade fallback, a frozen pair's held value ([Server.resolveFrozenServe]), or an older bucket held in place of
// an outlier.
func (s *Server) handlePrice(w http.ResponseWriter, r *http.Request) {
	// Rejected before the reader-nil check so a misconfigured deployment 400s like a healthy one.
	if rawWindow := r.URL.Query().Get("window"); rawWindow != "" && rawWindow != "60" {
		writeProblem(w, r,
			"https://api.stellarindex.io/errors/window-not-supported",
			"window is not a supported parameter", http.StatusBadRequest,
			"/v1/price always serves the closed 1-minute bucket (ADR-0015); rolling windows are /v1/price/tip's job")
		return
	}

	reader := s.Prices
	if reader == nil {
		writeProblem(w, r,
			"https://api.stellarindex.io/errors/price-unavailable",
			"Price serving not configured", http.StatusServiceUnavailable,
			"this deployment has no PriceReader wired — check binary configuration")
		return
	}

	asset, quote, ok := s.parsePricePairParams(w, r)
	if !ok {
		return
	}

	ps, adm, market := s.resolvePriceServeQuoteAliases(r, reader, asset, quote)
	requested, issuance := asset, canonical.Asset{}
	if iss, ips, iadm, imarket, ok := s.issuanceStandIn(r, reader, asset, quote, ps); ok {
		asset, issuance, ps, adm, market = iss, iss, ips, iadm, imarket
	}
	// Withheld beats every fallback, which would re-serve the same substanceless market (see
	// ErrPriceWithheld).
	if errors.Is(ps.err, ErrPriceWithheld) {
		reason := priceWithheldReason(ps.err)
		writePriceWithheldProblemEvidence(w, r, asset, quote, reason, thinEvidenceFor(adm, reason))
		return
	}
	if ps.miss != nil {
		s.writePriceMiss(w, r, requested, asset, quote, *ps.miss, thinEvidenceFor(adm, ps.miss.withheld))
		return
	}
	if err := ps.err; err != nil {
		if clientAborted(r, err) {
			return // middleware labels request as 499
		}
		s.logger.Error("LatestPrice failed",
			"err", err,
			"asset", asset.String(),
			"quote", quote.String())
		writeProblem(w, r,
			"https://api.stellarindex.io/errors/internal",
			"Internal error", http.StatusInternalServerError, "")
		return
	}
	snapshot, sources, stale, served, triangulated, viaFallback := ps.snap, ps.sources, ps.stale, ps.served, ps.triangulated, ps.viaFallback
	if !viaFallback {
		if basis, ok := s.preferUSDAnchoredBasis(r.Context(), asset, market, snapshot, sources); ok {
			snapshot, sources, served, triangulated, stale = basis.snap, basis.sources, basis.served, true, basis.stale
			viaFallback = true
		}
	}

	// A frozen pair serves the value the freeze is HOLDING (see [Server.resolveFrozenServe]). It
	// comes from the VWAP cache, so it is viaFallback: already normalized, and stale.
	held := s.resolveFrozenServeFor(r, snapshot, asset, served, market)
	if held.outcome == frozenServeNothingHeld {
		writeFrozenNothingHeldProblem(w, r, asset, quote, held)
		return
	}
	frozen := held.outcome == frozenServeHeld
	frozenChecked := held.checked
	if frozen {
		held.snapshot.displacedBook = snapshot.displacedBook
		snapshot, sources, triangulated = held.snapshot, held.sources, held.triangulated
		stale, viaFallback = true, true
		served = held.pairBase
	}
	snapshot.Quote = quote.String()
	if !issuance.IsZero() {
		labelIssuance(&snapshot, requested, issuance)
	}

	s.handlePriceTail(w, r, asset, market, served, snapshot, sources, stale, triangulated, viaFallback, frozen, frozenChecked, adm)
}

// resolvePriceServeQuoteAliases runs [Server.resolvePriceServeThin] over each spelling of quote in alias priority order, so every
// spelling of an XLM or SAC-wrapped quote reads the same book. market is the spelling that answered (the first on a miss); every
// per-pair marker is keyed on it. A withheld verdict or read failure ends the walk, as in [Server.readPriceWithAliasesServedOnce].
func (s *Server) resolvePriceServeQuoteAliases(r *http.Request, reader PriceReader, asset, quote canonical.Asset) (priceServe, *ThinAdmission, canonical.Asset) {
	return walkQuoteAliases(asset, quote, func(q canonical.Asset) (priceServe, *ThinAdmission) {
		return s.resolvePriceServeThin(r, reader, asset, q)
	}, priceServe.answersWalk)
}

// walkQuoteAliases runs resolve over each spelling of quote; the first that answers (prices, withholds or fails) ends the walk,
// else the first spelling's miss. Shared by /v1/price, /v1/price/batch and SEP-40 x_last_price so they walk identically.
func walkQuoteAliases[T any](asset, quote canonical.Asset, resolve func(canonical.Asset) (T, *ThinAdmission), answers func(T) bool) (T, *ThinAdmission, canonical.Asset) {
	var first T
	var firstAdm *ThinAdmission
	firstMarket, tried := quote, false
	for _, q := range assetAliases(quote) {
		if q.Equal(asset) {
			continue
		}
		ps, adm := resolve(q)
		if answers(ps) {
			return ps, adm, q
		}
		if !tried {
			first, firstAdm, firstMarket, tried = ps, adm, q, true
		}
	}
	if !tried {
		ps, adm := resolve(quote)
		return ps, adm, quote
	}
	return first, firstAdm, firstMarket
}

// priceServe is one pass of /v1/price's read: closed-bucket read, then the fallback chain on a
// not-found. Exactly one of a price, miss or err (ErrPriceWithheld if withheld) is set.
type priceServe struct {
	snap         PriceSnapshot
	sources      []string
	stale        bool
	served       canonical.Asset
	triangulated bool
	// viaFallback: the value came from priceFallback, already normalized
	// upstream, so normalizeRawPriceSnapshot must not run on it a second time.
	viaFallback bool
	miss        *fallbackResult // the fallback chain served nothing
	err         error
}

// retryReason is the withheld reason a thin second pass keys on.
func (p priceServe) retryReason() PriceWithheldReason {
	switch {
	case p.miss != nil:
		return p.miss.withheld
	case errors.Is(p.err, ErrPriceWithheld):
		return priceWithheldReason(p.err)
	default:
		return ""
	}
}

func (p priceServe) priced() bool {
	return p.miss == nil && p.err == nil
}

func (p priceServe) answersWalk() bool {
	return p.miss == nil || p.miss.err != nil || p.miss.withheld != ""
}

// resolvePriceServe runs one pass under whatever [ThinAdmission] ctx carries.
func (s *Server) resolvePriceServe(ctx context.Context, reader PriceReader, asset, quote canonical.Asset) priceServe {
	// Aliases are tried because the aggregator writes VWAP under whichever XLM form its pair set
	// names (ADR-0010).
	snapshot, sources, stale, served, err := s.readPriceWithAliasesServed(ctx, reader, asset, quote)
	if errors.Is(err, ErrPriceNotFound) {
		fb := s.priceFallback(ctx, asset, quote, err)
		if !fb.ok {
			return priceServe{miss: &fb}
		}
		// Fallbacks sit below the closed-bucket contract, so stale is the chain's own verdict
		// (a closed fiat cross reports its own legs').
		return priceServe{
			snap: fb.snap, sources: fb.sources, stale: fb.stale, served: fb.served,
			triangulated: fb.triangulated, viaFallback: true,
		}
	}
	if err != nil {
		return priceServe{err: err}
	}
	return priceServe{snap: snapshot, sources: sources, stale: stale, served: served}
}

// resolvePriceServeThin is the two-pass driver: the default read, then (only if it ended withheld on a measured thin leg and the
// request opted in) again with that leg admitted, so a cleared route always beats a thin one. The returned record is the served
// pass's.
func (s *Server) resolvePriceServeThin(r *http.Request, reader PriceReader, asset, quote canonical.Asset) (priceServe, *ThinAdmission) {
	offCtx, off := WithThinAdmission(r.Context(), asset, quote, false)
	ps := s.resolvePriceServe(offCtx, reader, asset, quote)
	if ps.priced() || !includeThinRequested(r) || !off.ThinWithheld(ps.retryReason()) {
		return ps, off
	}
	onCtx, on := WithThinAdmission(r.Context(), asset, quote, true)
	thin := s.resolvePriceServe(onCtx, reader, asset, quote)
	switch {
	case thin.err != nil && !errors.Is(thin.err, ErrPriceWithheld):
		s.logger.Warn("include_thin second pass failed; serving the withheld verdict",
			"err", thin.err, "asset", asset.String(), "quote", quote.String())
	case thin.miss != nil && thin.miss.err != nil:
		s.logger.Warn("include_thin second pass failed; serving the withheld verdict",
			"err", thin.miss.err, "asset", asset.String(), "quote", quote.String())
	case thin.priced() && thin.snap.Price != "":
		return thin, on
	}
	return ps, off
}

// handlePriceTail continues handlePrice (normalization, confidence/flags, response write), split
// out for the funlen ceiling.
func (s *Server) handlePriceTail(w http.ResponseWriter, r *http.Request, asset, quote, served canonical.Asset, snapshot PriceSnapshot, sources []string, stale, triangulated, viaFallback, frozen, frozenChecked bool, adm *ThinAdmission) {
	// Nonstandard-decimals normalization applies only to the RAW prices_1m read: priceFallback's
	// Redis-VWAP branch is already normalized upstream and its peg/cross branches never touch a
	// flagged Soroban leg.
	if !viaFallback {
		s.normalizeRawPriceSnapshot(&snapshot, asset, quote)
	}

	// No obs.PriceStalenessSeconds here: one series per queried asset is a cardinality blowup.
	// Confidence is best-effort and skipped on a substituted snapshot or displaced book, whose pair
	// keys describe the replaced value.
	pairKeyed := !snapshot.Substituted && !snapshot.displacedBook
	if pairKeyed {
		s.attachConfidence(r, &snapshot, asset, quote, heldWindow(frozen, snapshot, confidenceLookupWindow))
	}

	// Per-pair markers are keyed on the literal pair the aggregator priced, so ask under the served
	// spelling, not the client's.
	governing := served
	if governing.IsZero() {
		governing = asset
	}
	flags := s.withProxyDeviation(r.Context(), Flags{Stale: stale, Triangulated: triangulated}, quote, time.Now().UTC())
	// Composite-quality signals (diverged / rerouted) run whichever arm served, since the router
	// tracks the chain even when a closed bucket wins.
	if pairKeyed {
		s.attachCompositeFlags(r, &flags, governing, quote, heldWindow(frozen, snapshot, triangulationLookupWindow), false)
	}
	flags.Frozen = frozen
	flags.FrozenChecked = frozenChecked
	flags.Degraded = flags.Degraded || frozen
	// SingleSource is forced true on the LKG fallback (a multi-source bucket couldn't have been
	// frozen). If a WIRED freeze looker's read failed, freeze status is UNKNOWN, so deriving it
	// would assert a fact the read never established.
	freezeReadFailed := s.Freeze != nil && !frozenChecked
	switch {
	case frozen:
		flags.SingleSource = true
	case freezeReadFailed:
		flags.SingleSource = false
	default:
		flags.SingleSource = marketSingleSource(snapshot, sources)
	}
	if pairKeyed {
		flags.DivergenceWarning, flags.DivergenceChecked = s.lookupDivergenceFlag(r.Context(), governing, quote, 0)
	}
	if adm.Admitted() && snapshot.Price != "" {
		capThinConfidence(&snapshot)
		flags.ThinMarket = true
		snapshot.Substance = substanceEvidenceWire(adm.Evidence())
	}
	writeJSON(w, snapshot, flags, sources...)
}

// confidenceLookupWindow is the cache window for `/v1/price`'s confidence lookup: the smallest in
// `orchestrator.DefaultWindows` (5m), the freshest cached score, so a stale one TTLs out unread.
const confidenceLookupWindow = 5 * time.Minute

// triangulationLookupWindow is the Redis VWAP window read: 5m is the smallest ([orchestrator.DefaultWindows]), no writer emits
// 1m. Served `observed_at` is the aggregator's stamp ([cachekeys.VWAPObservedAt]), not read time, since a freeze keeps a value
// cached unrewritten for its whole hold.
const triangulationLookupWindow = 5 * time.Minute

// tryRedisVWAPFallback consults the [TriangulatedPriceLooker] after a Timescale miss, covering triangulated and stablecoin-proxy
// values absent from `prices_1m` (literal trade pairs only); marker-absent hits are accepted. Sources is empty (no provenance in
// Redis keys); staleness is the caller's call (ADR-0018). A non-nil err beside ok=false means the cache could not be read.
func (s *Server) tryRedisVWAPFallback(ctx context.Context, asset, quote canonical.Asset) (snap PriceSnapshot, sources []string, served canonical.Asset, triangulated, ok bool, err error) {
	if s.Triangulated == nil {
		return PriceSnapshot{}, nil, canonical.Asset{}, false, false, nil
	}
	v, served, _, found, err := s.lookupCachedVWAPAliased(ctx, assetAliases(asset), []canonical.Asset{quote}, triangulationLookupWindow)
	if !found {
		return PriceSnapshot{}, nil, canonical.Asset{}, false, false, err
	}
	// A withheld cached value ends the fallback chain: no lower layer may answer in its place.
	if w := s.unattributedWithheld(ctx, asset, quote, v.ObservedAt.Add(-triangulationLookupWindow), v.Triangulated); w != pricingguard.NotWithheld {
		return PriceSnapshot{}, nil, canonical.Asset{}, false, false, PriceWithheldError(w)
	}
	snap = withCoverage(PriceSnapshot{
		AssetID:       asset.String(),
		Quote:         quote.String(),
		Price:         v.Value,
		PriceType:     "vwap",
		ObservedAt:    WireTime(v.ObservedAt),
		WindowSeconds: int(triangulationLookupWindow.Seconds()),
	}, v.Coverage)
	return snap, []string{}, served, v.Triangulated, true, nil
}

// assetAliases is the api/v1 spelling of [canonical.AssetAliases] (`native`, `crypto:XLM`, its SAC) in read priority; SAC last so a thin
// Soroban pool cannot outrank SDEX + CEX depth.
func assetAliases(asset canonical.Asset) []canonical.Asset {
	return canonical.AssetAliases(asset)
}

// distinctMarkets drops any pair whose flip already appeared (first spelling wins, classic before SAC):
// [timescale.Store.TradesInRange] and OHLCSeries read a market in BOTH stored directions, so a pair merged with its flip would
// count every trade twice (e.g. `?asset=native&quote=crypto:XLM` in [tipMergePairs]).
func distinctMarkets(pairs []canonical.Pair) []canonical.Pair {
	if len(pairs) < 2 {
		return pairs
	}
	out := make([]canonical.Pair, 0, len(pairs))
	for _, p := range pairs {
		dup := false
		for _, kept := range out {
			if kept.EqualEitherWay(p) {
				dup = true
				break
			}
		}
		if !dup {
			out = append(out, p)
		}
	}
	return out
}

// sameAsset reports whether two forms name the SAME asset (one alias family, on the [canonical.CanonicalAsset] fold key); a proxy walk's
// self-pair has no rows and wastes shared deadline.
func sameAsset(a, b canonical.Asset) bool {
	return canonical.CanonicalAsset(a).Equal(canonical.CanonicalAsset(b))
}

// usdPegProxyQuotes is the `[trades].usd_pegged_classic_assets` walk order with every canonical form of each peg folded in, deduplicated
// (a peg is an ASSET: Soroban AMMs trade the SAC).
// Every classic peg stays ahead of every SAC form, or peg A's thin Soroban pool would be read before peg B's deep classic book.
func (s *Server) usdPegProxyQuotes() []canonical.Asset {
	out := make([]canonical.Asset, 0, 2*len(s.USDPeggedClassics))
	seen := make(map[string]struct{}, 2*len(s.USDPeggedClassics))
	add := func(form canonical.Asset) {
		k := form.String()
		if _, dup := seen[k]; dup {
			return
		}
		seen[k] = struct{}{}
		out = append(out, form)
	}
	// Pass 1: each peg's priority-first (classic) form; pass 2: the rest, SAC last.
	for _, peg := range s.USDPeggedClassics {
		add(canonical.CanonicalAsset(peg))
	}
	for _, peg := range s.USDPeggedClassics {
		for _, form := range assetAliases(peg) {
			add(form)
		}
	}
	return out
}

// echoRequestedAsset restamps AssetID with the asset the CLIENT asked for, not the alias the store was keyed under, or asking for
// both `native` and `crypto:XLM` would return two identical ids to batch clients ([VWAP1mToSnapshot]'s contract).
func echoRequestedAsset(snap PriceSnapshot, requested canonical.Asset) PriceSnapshot {
	snap.AssetID = requested.String()
	return snap
}

// readPriceWithAliases is [Server.readPriceWithAliasesServed] without the served alias: first fresh alias hit, else first stale, else
// first withheld error, else first error.
// A bare LatestPrice(native, ...) would miss the `crypto:XLM` VWAP that CEX trades fill.
func (s *Server) readPriceWithAliases(ctx context.Context, reader PriceReader, asset, quote canonical.Asset) (PriceSnapshot, []string, bool, error) {
	snap, srcs, stale, _, err := s.readPriceWithAliasesServed(ctx, reader, asset, quote)
	return snap, srcs, stale, err
}

// priceReadResult carries readPriceWithAliasesServedOnce's results through singleflight, which
// returns one value.
type priceReadResult struct {
	snap   PriceSnapshot
	srcs   []string
	stale  bool
	served canonical.Asset
	// thinAdmitted and evidence are the flight's own [ThinAdmission] answer, set on the error path
	// too so a 404 body can carry evidence.
	thinAdmitted bool
	evidence     *pricingguard.SubstanceEvidence
}

// priceReadFlightTimeout bounds a coalesced price read. It runs on a context detached from any
// caller so one caller's cancellation can't cut the read short for the others sharing the key.
const priceReadFlightTimeout = 8 * time.Second

// readPriceWithAliasesServed coalesces [Server.readPriceWithAliasesServedOnce] via singleflight per (asset, quote). ctx is read only for
// the caller's [ThinAdmission];
// that opt-in bit is part of the flight key, so a default caller never shares a flight that released a thin market.
func (s *Server) readPriceWithAliasesServed(ctx context.Context, reader PriceReader, asset, quote canonical.Asset) (PriceSnapshot, []string, bool, canonical.Asset, error) {
	adm := ThinAdmissionFrom(ctx)
	admit := adm.Requested() && adm.Covers(asset, quote)
	// read carries nothing of the caller's but, for a prefetched batch row, its memo.
	read := func(base context.Context) (priceReadResult, error) {
		fetchCtx, cancel := context.WithTimeout(base, priceReadFlightTimeout)
		defer cancel()
		fetchCtx, own := WithThinAdmission(fetchCtx, asset, quote, admit)
		snap, srcs, stale, served, err := s.readPriceWithAliasesServedOnce(fetchCtx, reader, asset, quote)
		res := priceReadResult{thinAdmitted: own.Admitted(), evidence: own.Evidence()}
		if err != nil {
			return res, err
		}
		res.snap, res.srcs, res.stale, res.served = snap, srcs, stale, served
		return res, nil
	}
	var r priceReadResult
	var err error
	if m := readset.From(ctx); m != nil && memoAnswersWalk(ctx, asset, quote) {
		// A prefetched read is answered alone, so no other caller is ever answered from its memo; any other read,
		// and a walk that starts on a miss, joins the shared flight below, which carries no memo.
		r, err = read(readset.With(context.Background(), m)) //nolint:contextcheck // detached as the flight below
	} else {
		key := asset.String() + "/" + quote.String() + "/admit:" + strconv.FormatBool(admit)
		v, ferr, _ := s.priceReadFlight.Do(key, func() (any, error) { //nolint:contextcheck // singleflight deliberately survives per-caller cancellation, see internal/metadata/cache.go
			return read(context.Background())
		})
		r, _ = v.(priceReadResult)
		err = ferr
	}
	if adm.Covers(asset, quote) {
		adm.Merge(r.thinAdmitted, r.evidence)
	}
	if err != nil {
		return PriceSnapshot{}, nil, false, canonical.Asset{}, err
	}
	return r.snap, r.srcs, r.stale, r.served, nil
}

// readPriceWithAliasesServedOnce is [Server.readPriceWithAliases] plus WHICH alias was read: the freeze marker is keyed on the
// literal pair the aggregator prices ([Server.resolveFrozenServe]). The served alias is zero when err != nil.
func (s *Server) readPriceWithAliasesServedOnce(ctx context.Context, reader PriceReader, asset, quote canonical.Asset) (PriceSnapshot, []string, bool, canonical.Asset, error) {
	aliases := assetAliases(asset)
	var firstSnap PriceSnapshot
	var firstSrcs []string
	var firstServed canonical.Asset
	var errs aliasReadErrors
	freshFound := false
	unreadEstablished := false
	for _, a := range aliases {
		if unreadEstablished && a.Type == canonical.AssetSoroban {
			// The SAC spelling is the thinner market: it does not stand in for an established one that could not be read.
			continue
		}
		snap, srcs, stale, err := reader.LatestPrice(ctx, a, quote)
		if err != nil {
			errs.note(err)
			unreadEstablished = unreadEstablished || (isPriceReadFailure(err) && a.Type != canonical.AssetSoroban)
			continue
		}
		if !stale {
			// Fresh hit — return immediately.
			return echoRequestedAsset(snap, asset), srcs, false, a, nil
		}
		// Remember the first stale result in case every alias is stale.
		if !freshFound {
			firstSnap, firstSrcs, firstServed = echoRequestedAsset(snap, asset), srcs, a
			freshFound = true
		}
	}
	if freshFound {
		// All stale: still surface flags.stale=true rather than fall through to priceFallback.
		return firstSnap, firstSrcs, true, firstServed, nil
	}
	return PriceSnapshot{}, nil, false, canonical.Asset{}, errs.err()
}

// aliasReadErrors collects an alias walk's errors when no spelling priced.
type aliasReadErrors struct{ first, withheld, read error }

func (e *aliasReadErrors) note(err error) {
	if e.first == nil {
		e.first = err
	}
	// Keep the reader's own error so its withheld reason survives to the response.
	if e.withheld == nil && errors.Is(err, ErrPriceWithheld) {
		e.withheld = err
	}
	if e.read == nil && isPriceReadFailure(err) {
		e.read = err
	}
}

func (e *aliasReadErrors) err() error {
	switch {
	case e.withheld != nil:
		// A withheld verdict on ANY alias wins over not-found, which would send the caller into
		// priceFallback and re-serve the withheld market through the Redis/proxy side doors.
		return e.withheld
	case e.read != nil && errors.Is(e.first, ErrPriceNotFound):
		// A spelling that failed behind one that was absent: still not-found, so a lower layer may
		// serve, but carrying the failure so an exhausted chain reports unread, not "no market".
		return &aliasUnreadError{cause: e.read}
	}
	// Otherwise the first error keeps the ErrPriceNotFound -> priceFallback branch working.
	return e.first
}

// isPriceReadFailure: err says the read did not happen, not that the pair is absent, withheld or
// not a pair at all.
func isPriceReadFailure(err error) bool {
	return !errors.Is(err, ErrPriceNotFound) && !errors.Is(err, ErrPriceWithheld) &&
		!errors.Is(err, canonical.ErrPairMismatch) && !errors.Is(err, canonical.ErrInvalidAsset)
}

// aliasUnreadError is ErrPriceNotFound from an alias walk in which another spelling could not be read.
type aliasUnreadError struct{ cause error }

func (e *aliasUnreadError) Error() string {
	return "price not found; a spelling could not be read: " + e.cause.Error()
}
func (e *aliasUnreadError) Unwrap() []error { return []error{ErrPriceNotFound, e.cause} }

// aliasUnread returns the read failure a not-found alias walk carried, or nil.
func aliasUnread(err error) error {
	var u *aliasUnreadError
	if errors.As(err, &u) {
		return u.cause
	}
	return nil
}

// normalizeRawPriceSnapshot applies nonstandard-decimals normalization (aggregate.AdjustPrice) to a snapshot from a RAW prices_1m ratio
// (exact scalar multiply);
// never on a priceFallback snapshot, already normalized. A byte-identical no-op when baseDecimals == quoteDecimals: reformatting would
// change wire bytes for 7dp pairs.
func (s *Server) normalizeRawPriceSnapshot(snap *PriceSnapshot, base, quote canonical.Asset) {
	snap.Price = s.normalizeRawRatioString(snap.Price, base, quote)
}

// NormalizeRawPriceSnapshot is [Server.normalizeRawPriceSnapshot] for callers with no *Server; nil decimals fails open at aggregate.StandardDecimals.
func NormalizeRawPriceSnapshot(snap *PriceSnapshot, base, quote canonical.Asset, decimals *NonstandardDecimalsCache) {
	snap.Price = normalizeRawRatioStringWithLookup(snap.Price, base, quote, decimals)
}

// normalizeRawRatioString is the string-level primitive for raw-ratio paths (/v1/price/at, /v1/price/changes); base/quote MUST be
// the ACTUAL legs priced (asset/<peg> for a stablecoin-proxy read, NOT fiat:USD). Returns value byte-identical when decimals
// match or it doesn't parse.
func (s *Server) normalizeRawRatioString(value string, base, quote canonical.Asset) string {
	return normalizeRawRatioStringWithLookup(value, base, quote, s.NonstandardDecimals)
}

// normalizeRawRatioStringWithLookup is the one implementation under [Server.normalizeRawRatioString]
// and [NormalizeRawPriceSnapshot].
func normalizeRawRatioStringWithLookup(value string, base, quote canonical.Asset, decimals *NonstandardDecimalsCache) string {
	baseDec := aggregate.ResolveDecimals(decimals, base)
	quoteDec := aggregate.ResolveDecimals(decimals, quote)
	if baseDec == quoteDec {
		return value
	}
	raw := ratFromDecimal(value)
	if raw == nil {
		return value
	}
	return ratToDecimal(aggregate.AdjustPrice(raw, baseDec, quoteDec), ohlcPriceDigits)
}

// priceFallback runs the post-Timescale-miss chain for /v1/price: (1) Redis VWAP cache, (2) read-time stablecoin -> fiat:USD
// rewrite against the declared classic USD-pegs, (3) fiat-vs-fiat cross-rate from the forex snapshot (always triangulated).
// ok=false when all miss; served is layer 1's base alias, else zero. The chain is entered on ErrPriceNotFound, whose exits are
// UNGATED, so the scam decision is asked HERE.
func (s *Server) priceFallback(ctx context.Context, asset, quote canonical.Asset, primaryErr error) fallbackResult {
	// Scam gate before layer 1: the cached VWAP is written without directory consultation. The
	// literal pair's substance floor is not asked (a triangulated pair has zero literal rows BY
	// CONSTRUCTION); a cache-derived answer is held to the asset's own verdict instead.
	if scamWithheld(ctx, s.Scam, asset, quote, "price_read") {
		return fallbackResult{withheld: PriceWithheldScamIssuer}
	}
	cacheSnap, cacheSrcs, served, triangulated, ok, cacheErr := s.tryRedisVWAPFallback(ctx, asset, quote)
	var pegHeld PriceWithheldReason
	if ok {
		fb := s.gateFallbackServe(ctx, asset,
			fallbackResult{snap: cacheSnap, sources: cacheSrcs, served: served, triangulated: triangulated, ok: true, stale: true})
		// A refused declared USD peg may still take the proxy layer, whose reads the reader gates, as the listing fills a peg.
		if fb.withheld == "" || !s.isDeclaredUSDPeg(asset) {
			return fb
		}
		pegHeld = fb.withheld
	}
	if errors.Is(cacheErr, ErrPriceWithheld) {
		return fallbackResult{withheld: priceWithheldReason(cacheErr)}
	}
	snap, srcs, ok, withheld, err := s.tryStablecoinFiatProxy(ctx, asset, quote)
	if err != nil {
		return fallbackResult{err: err}
	}
	if ok {
		return fallbackResult{snap: snap, sources: srcs, triangulated: true, ok: true, stale: true}
	}
	// Last, crosses: fiat/fiat, USD-anchored for a non-fiat asset quoted in a fiat with no market
	// (ADR-0051), or through USD for one quoted in a crypto ticker. A direct book is weighed by
	// [Server.preferUSDAnchoredBasis].
	var cross fallbackResult
	switch {
	case asset.Type == canonical.AssetFiat:
		cross = s.closedFiatCross(ctx, asset, quote)
	case quote.Type == canonical.AssetCrypto:
		cross = s.closedUSDAnchoredCryptoCross(ctx, asset, quote)
	default:
		cross = s.closedUSDAnchoredFiatCross(ctx, asset, quote)
	}
	if cross.ok {
		return s.gateFallbackServe(ctx, asset, cross)
	}
	if cross.err != nil {
		return cross
	}
	// With the closed bucket or the cache unread, neither "no price" nor a lower layer's refusal is known to be the answer.
	if unread := aliasUnread(primaryErr); unread != nil {
		return fallbackResult{err: unread}
	}
	if cacheErr != nil {
		return fallbackResult{err: cacheErr}
	}
	if cross.withheld != "" {
		return cross
	}
	if pegHeld != "" {
		return fallbackResult{withheld: pegHeld}
	}
	// `withheld` separates "no price" from "one we decline to publish" (price-withheld vs not-found).
	if withheld != "" {
		return fallbackResult{withheld: withheld}
	}
	return fallbackResult{}
}

// fallbackResult is one run of [Server.priceFallback].
type fallbackResult struct {
	snap         PriceSnapshot
	sources      []string
	served       canonical.Asset
	triangulated bool
	ok           bool
	// stale is flags.stale: fallbacks sit below the closed-bucket contract, except a closed fiat
	// cross, which carries its legs' own staleness.
	stale    bool
	withheld PriceWithheldReason // non-empty: a leg declined to publish
	err      error               // a layer could not be read (cache, price store, FX store): not a miss
}

// writeFallbackMiss answers an exhausted fallback chain: 503 when a layer
// could not be read, else the withheld or not-found 404 carrying ev.
func (s *Server) writeFallbackMiss(w http.ResponseWriter, r *http.Request, asset, quote canonical.Asset, fb fallbackResult, ev *SubstanceEvidence) {
	if fb.err != nil {
		if clientAborted(r, fb.err) {
			return
		}
		s.logger.Error("price fallback read failed", "err", fb.err, "asset", asset.String(), "quote", quote.String())
		writeProblem(w, r,
			"https://api.stellarindex.io/errors/price-unavailable",
			"Price unavailable", http.StatusServiceUnavailable,
			"a price source could not be read; retry")
		return
	}
	writeNoPriceProblem(w, r, asset, quote, fb.withheld, ev)
}

// fxBindFailure maps a failed [Server.bindFXFixings] to its fallback
// outcome: a lookback miss or an excluded fixing withholds; anything else, an unread exclusion set included, is a read failure.
func fxBindFailure(err error) (fallbackResult, bool) {
	switch {
	case err == nil:
		return fallbackResult{}, false
	case errors.Is(err, errFXLegMissing):
		return fallbackResult{withheld: PriceWithheldFXLeg}, true
	case errors.Is(err, ErrPriceWithheld) && !priceWithheldUnread(err):
		return fallbackResult{withheld: priceWithheldReason(err)}, true
	case errors.Is(err, ErrPriceWithheld):
		return fallbackResult{err: fmt.Errorf("fx fixing: source exclusions unread: %w", err)}, true
	}
	return fallbackResult{err: err}, true
}

// basisMinUSDVenues is how many venues the USD leg needs to displace a single-venue fiat book.
const basisMinUSDVenues = 2

// preferUSDAnchoredBasis is the ADR-0053 basis rule for a direct non-fiat/fiat snapshot: a single-venue book yields to the
// USD-anchored derivation when that is fresh and rests on a multi-venue USD leg. ok=false keeps the direct market whenever the
// derivation misses, withholds or fails, so the rule never costs a price.
func (s *Server) preferUSDAnchoredBasis(ctx context.Context, asset, quote canonical.Asset, direct PriceSnapshot, directSources []string) (fallbackResult, bool) {
	if s.DisableFiatBasis || !marketSingleSource(direct, directSources) {
		return fallbackResult{}, false
	}
	cross := s.closedUSDAnchoredFiatCross(ctx, asset, quote)
	if !cross.ok || cross.stale || cross.snap.usdLeg == nil || len(cross.snap.usdLeg.sources) < basisMinUSDVenues {
		return fallbackResult{}, false
	}
	cross.snap.displacedBook = true
	return cross, true
}

// convertAtFixing composes a USD price with a bound fixing in exact rationals (invariant 1).
// observed_at stays the USD leg's; the fixing's own time is fx_as_of.
func convertAtFixing(usd PriceSnapshot, usdSources []string, quote canonical.Asset, b fxLeg) (PriceSnapshot, bool) {
	usdRat, okU := new(big.Rat).SetString(usd.Price)
	rate, okR := fixingRate(b.FXFixingBinding)
	if !okU || !okR {
		return PriceSnapshot{}, false
	}
	if usdSources == nil {
		usdSources = []string{}
	}
	out := usd
	out.Quote = quote.String()
	out.Price = formatCrossRate(new(big.Rat).Mul(usdRat, rate))
	asOf := WireTime(b.BarEnd)
	out.FXRate, out.FXAsOf, out.FXSource, out.FXResolution = b.RateUSD, &asOf, b.Source, b.Resolution
	b.basis.stamp(&out)
	out.USDLeg = &USDLeg{Price: usd.Price, ObservedAt: usd.ObservedAt, Sources: usdSources}
	return out, true
}

// closedFiatCross is [Server.tryFiatCrossRate] for the closed surfaces: both legs bind to fixings
// at the current minute, so every region agrees until a bound bar changes.
func (s *Server) closedFiatCross(ctx context.Context, asset, quote canonical.Asset) fallbackResult {
	if asset.Type != canonical.AssetFiat || quote.Type != canonical.AssetFiat || s.fxFixings == nil {
		return fallbackResult{}
	}
	e := time.Now().UTC().Truncate(time.Minute)
	tickers := make([]string, 0, 2)
	for _, code := range []string{asset.Code, quote.Code} {
		if code != "USD" {
			tickers = append(tickers, code)
		}
	}
	bound, err := s.bindFXFixings(ctx, tickers, e)
	if miss, done := fxBindFailure(err); done {
		return miss
	}
	rateOf := func(code string) (*big.Rat, bool) {
		if code == "USD" {
			return big.NewRat(1, 1), true
		}
		return fixingRate(bound[code].FXFixingBinding)
	}
	rateAsset, okA := rateOf(asset.Code)
	rateQuote, okQ := rateOf(quote.Code)
	if !okA || !okQ {
		return fallbackResult{withheld: PriceWithheldFXLeg}
	}
	var sources []string
	var asOf time.Time
	var basis *fxBasis
	resolution, stale := timescale.FXResolutionHourly, false
	for _, t := range tickers {
		b := bound[t]
		sources = appendFXSource(sources, b.Source)
		if asOf.IsZero() || b.BarEnd.Before(asOf) {
			asOf = b.BarEnd
		}
		if b.Resolution == timescale.FXResolutionDaily {
			resolution = timescale.FXResolutionDaily
		}
		basis = mergeBasis(basis, b.basis)
		stale = stale || fxFixingStale(e, b.FXFixingBinding) || fxDailyStale(e, b)
	}
	wireAsOf := WireTime(asOf)
	snap := PriceSnapshot{
		AssetID:      asset.String(),
		Quote:        quote.String(),
		Price:        formatCrossRate(new(big.Rat).Quo(rateQuote, rateAsset)),
		PriceType:    PriceTypeReferenceRate,
		ObservedAt:   wireAsOf,
		FXAsOf:       &wireAsOf,
		FXResolution: resolution,
	}
	basis.stamp(&snap)
	return fallbackResult{snap: snap, sources: sources, triangulated: true, ok: true, stale: stale}
}

// tryUSDAnchoredFiatCross prices a NON-fiat asset in any fiat with an FX rate: price(asset, USD) x rate_usd[CCY] (ADR-0051); the tip's
// arm (closed surfaces use [Server.closedUSDAnchoredFiatCross]).
// An FX leg older than [Server.fxCrossMaxAge] is refused. `withheld` is load-bearing: withholding is decided on the USD leg, so an FX
// rate onto a withheld leg would publish it via an ungated side door.
func (s *Server) tryUSDAnchoredFiatCross(
	ctx context.Context, asset, quote canonical.Asset,
) (PriceSnapshot, []string, bool, bool, error) {
	if asset.Type == canonical.AssetFiat || quote.Type != canonical.AssetFiat {
		return PriceSnapshot{}, nil, false, false, nil
	}
	if quote.Code == "USD" {
		return PriceSnapshot{}, nil, false, false, nil
	}
	if legs, daily, err := s.tipDailyLegs(ctx, []string{quote.Code}); daily {
		if err != nil {
			return PriceSnapshot{}, nil, false, false, err
		}
		return s.tipDailyUSDAnchored(ctx, asset, quote, legs[quote.Code])
	}
	if s.Currencies == nil {
		return PriceSnapshot{}, nil, false, false, nil
	}
	fx := s.Currencies.Latest()
	if fx == nil {
		return PriceSnapshot{}, nil, false, false, nil
	}
	var rate float64
	var rateUpdatedAt time.Time
	var rateSource string
	var rateEntry CurrencyEntry
	for _, c := range fx.Currencies {
		if c.Ticker == quote.Code {
			rate = c.RateUSD
			rateUpdatedAt = c.UpdatedAt
			rateSource = fxSourceOf(c)
			rateEntry = c
			break
		}
	}
	if rate <= 0 {
		return PriceSnapshot{}, nil, false, false, nil
	}
	// fxObservedAt: the older of snapshot publication and this ticker's UpdatedAt. [Cache.Latest]
	// never expires, so without this bound an fx worker outage would serve the last fetch forever.
	fxObservedAt := olderNonZero(fx.PublishedAt, rateUpdatedAt)
	if fxCrossStale(fxObservedAt, s.fxCrossMaxAge) {
		return PriceSnapshot{}, nil, false, false, nil
	}

	usdSnap, usdSources, usdServed, _, ok, withheld, err := s.resolveUSDLeg(ctx, asset)
	if err != nil {
		return PriceSnapshot{}, nil, false, false, err
	}
	if withheld {
		return PriceSnapshot{}, nil, false, true, nil
	}
	// A declared peg is 1:1 against USD only; times a rate it is neither declaration nor observation.
	if !ok || isDeclaredPeg(usdSnap) {
		return PriceSnapshot{}, nil, false, false, nil
	}
	if err := s.liveRateWithheld(ctx, rateEntry, fx.PublishedAt); err != nil {
		return PriceSnapshot{}, nil, false, false, err
	}

	// Exact rationals (ADR-0003); the float64 rate goes via its shortest round-trip decimal.
	usdRat, okU := new(big.Rat).SetString(usdSnap.Price)
	rateRat, okR := new(big.Rat).SetString(strconv.FormatFloat(rate, 'f', -1, 64))
	if !okU || !okR {
		return PriceSnapshot{}, nil, false, false, nil
	}

	out := usdSnap
	out.AssetID = asset.String()
	out.Quote = quote.String()
	out.Price = formatCrossRate(new(big.Rat).Mul(usdRat, rateRat))
	// observed_at is the OLDER leg: the USD stamp alone would hide a stale FX component.
	out.ObservedAt = WireTime(olderNonZero(time.Time(usdSnap.ObservedAt), fxObservedAt))
	out.usdLeg = &usdLegFacts{sources: usdSources, served: usdServed}
	return out, appendFXSource(usdSources, rateSource), true, false, nil
}

// defaultFXCrossMaxAge is the default [Server.fxCrossMaxAge]. It mirrors
// orchestrator.DefaultCompositeReferenceFXMaxAge (76h): daily buckets that pause over market closes.
const defaultFXCrossMaxAge = 76 * time.Hour

// fxCrossMaxAgeOrDefault resolves pricing_guard.fx_cross_max_age_hours, defaulting when unset.
func fxCrossMaxAgeOrDefault(hours int) time.Duration {
	if hours <= 0 {
		return defaultFXCrossMaxAge
	}
	return time.Duration(hours) * time.Hour
}

// fxCrossStale reports whether an FX leg is too old to serve (gate shared by [Server.tryFiatCrossRate] and
// [Server.tryUSDAnchoredFiatCross]); a zero observedAt is unknown, so stale.
func fxCrossStale(observedAt time.Time, maxAge time.Duration) bool {
	if observedAt.IsZero() {
		return true
	}
	return time.Since(observedAt) > maxAge
}

// resolveUSDLeg resolves asset/fiat:USD through the layers /v1/price uses, so the derived price rests on exactly what the USD
// endpoint serves. It does NOT re-enter [Server.priceFallback] (recursion into [tryUSDAnchoredFiatCross]); a withheld leg is
// neither served nor reported absent, and a leg that could not be read is err, not absent. It reads no freeze marker
// ([Server.resolveFrozenServeFor]).
func (s *Server) resolveUSDLeg(
	ctx context.Context, asset canonical.Asset,
) (snap PriceSnapshot, sources []string, served canonical.Asset, stale, ok, withheld bool, err error) {
	usd := defaultPriceQuote
	snap, sources, stale, served, err = s.readPriceWithAliasesServed(ctx, s.Prices, asset, usd)
	switch {
	case errors.Is(err, ErrPriceWithheld):
		return PriceSnapshot{}, nil, canonical.Asset{}, false, false, true, nil
	case err == nil:
		// A fallback is served without the handler's normalization, so the raw bucket scales here.
		base := served
		if base.IsZero() {
			base = asset
		}
		s.normalizeRawPriceSnapshot(&snap, base, usd)
		return snap, sources, served, stale, true, false, nil
	case !errors.Is(err, ErrPriceNotFound):
		return PriceSnapshot{}, nil, canonical.Asset{}, false, false, false, err
	}
	unread := aliasUnread(err)
	// A fallback USD leg is below the closed-bucket contract: stale.
	cacheSnap, cacheSrcs, _, _, ok, cacheErr := s.tryRedisVWAPFallback(ctx, asset, usd)
	if ok {
		return cacheSnap, cacheSrcs, canonical.Asset{}, true, true, false, nil
	}
	if errors.Is(cacheErr, ErrPriceWithheld) {
		return PriceSnapshot{}, nil, canonical.Asset{}, false, false, false, cacheErr
	}
	if unread != nil {
		cacheErr = unread
	}
	snap, srcs, ok, proxyWithheld, err := s.tryStablecoinFiatProxy(ctx, asset, usd)
	switch {
	case err != nil:
		return PriceSnapshot{}, nil, canonical.Asset{}, false, false, false, err
	case ok:
		return snap, srcs, canonical.Asset{}, true, true, false, nil
	case cacheErr != nil:
		return PriceSnapshot{}, nil, canonical.Asset{}, false, false, false, cacheErr
	}
	return PriceSnapshot{}, nil, canonical.Asset{}, false, false, proxyWithheld != "", nil
}

// primaryFXSource is the forex worker's primary feed, credited for an entry with no Source.
const primaryFXSource = "massive"

// fxSourceOf names the feed that published c's rate, so a price converted through the standby
// credits the standby, not the primary.
func fxSourceOf(c CurrencyEntry) string {
	if c.Source == "" {
		return primaryFXSource
	}
	return c.Source
}

// appendFXSource adds the FX feed to the USD leg's sources without dropping them: an audit of a
// converted price needs both the venues that set the USD price AND the feed that converted it.
func appendFXSource(sources []string, fxSource string) []string {
	for _, s := range sources {
		if s == fxSource {
			return sources
		}
	}
	out := make([]string, 0, len(sources)+1)
	out = append(out, sources...)
	out = append(out, fxSource)
	sort.Strings(out)
	return out
}

// proxyPairGate is OPTIONALLY implemented by the [PriceReader] so [Server.tryStablecoinFiatProxy]
// can skip empty proxy pairs with a bounded recent-existence probe over prices_1m.
type proxyPairGate interface {
	// RecentClosedVWAP1mExists reports whether base/quote has a closed 1-minute VWAP bucket (either
	// stored direction) inside the price surface's freshness horizon. False means no live proxy
	// pair: skip the peg. An error means unknown: let the caller try LatestPrice anyway.
	RecentClosedVWAP1mExists(ctx context.Context, base, quote canonical.Asset) (bool, error)
}

// tryStablecoinFiatProxy rewrites X/fiat:USD to X/<classic USD peg> at read time (no on-chain trade quotes in fiat:USD, so the
// literal pair has no prices_1m rows). A non-peg walks usd_pegged_classic_assets ([Server.walkUSDPegs]); a declared peg is priced
// via its XLM book ([Server.crossDeclaredPegThroughXLM]) and the declaration answers only when the cross has nothing (a depeg is
// when they disagree), never via another declared peg. Snapshots are triangulated; sticky `withheld` (ErrPriceWithheld) must not
// collapse into not-found, and a refused declared-peg cross is withheld (`upstream_leg`), not replaced by a flat 1.0. A leg
// that could not be read is err: neither a miss nor grounds for the declaration.
func (s *Server) tryStablecoinFiatProxy(ctx context.Context, asset, quote canonical.Asset) (PriceSnapshot, []string, bool, PriceWithheldReason, error) {
	// Self-peg: a `crypto:<STABLE>` ticker priced in the fiat it tracks (aggregate.FiatProxy); a
	// depeg surfaces via divergence, not here. Runs only after the literal read missed, so an
	// observed bucket still wins over the declaration.
	if proxy, isStable := aggregate.FiatProxy(asset); isStable && proxy.Equal(quote) {
		return s.declaredPegSnapshot(asset, quote), nil, true, "", nil
	}
	// Returns before the walk carry no withheld reason: no peg leg has been read yet.
	if quote.Type != canonical.AssetFiat || quote.Code != "USD" {
		return PriceSnapshot{}, nil, false, "", nil
	}
	if len(s.USDPeggedClassics) == 0 || s.Prices == nil {
		return PriceSnapshot{}, nil, false, "", nil
	}
	if s.isDeclaredUSDPeg(asset) {
		snap, srcs, verdict, withheld := s.crossDeclaredPegThroughXLM(ctx, asset, quote)
		switch verdict {
		case pegXLMLegPriced:
			return snap, srcs, true, "", nil
		case pegXLMLegReadFailed:
			// Unknown is not "no market": a depeg and a struggling store arrive together, and the
			// declaration would print 1.0 over it.
			return PriceSnapshot{}, nil, false, "", pegLegReadError(ctx)
		case pegXLMLegRefused:
			// The peg's own XLM book names its reason (`substance` below the floor, as the listing
			// says); a withheld XLM/USD pivot lies beyond that market and reads `upstream_leg`.
			if withheld == "" {
				withheld = PriceWithheldUnattributed
			}
			return PriceSnapshot{}, nil, false, withheld, nil
		case pegXLMLegNoMarket, pegXLMLegFlagged:
		}
		// No market priced this peg and none was refused: publish the declaration with nil sources
		// (empty is not "single-sourced").
		return s.declaredPegSnapshot(asset, quote), nil, true, "", nil
	}
	return s.walkUSDPegs(ctx, asset, quote)
}

// errPegLegRead: a declared peg's XLM book or the XLM/USD pivot could not be read.
var errPegLegRead = errors.New("declared peg leg read failed")

// pegLegReadError is errPegLegRead carrying the context's own error, so a spent deadline still reads as one.
func pegLegReadError(ctx context.Context) error {
	if cerr := ctx.Err(); cerr != nil {
		return fmt.Errorf("%w: %w", errPegLegRead, cerr)
	}
	return errPegLegRead
}

// isDeclaredUSDPeg reports whether asset is a usd_pegged_classic_assets entry under ANY spelling ([sameAsset] folds the SAC into the
// classic id), else the SAC would take the sibling walk.
func (s *Server) isDeclaredUSDPeg(asset canonical.Asset) bool {
	for _, peg := range s.USDPeggedClassics {
		if sameAsset(peg, asset) {
			return true
		}
	}
	return false
}

// walkUSDPegs is [Server.tryStablecoinFiatProxy]'s allow-list walk: the first observed asset/<peg> price in priority order, re-quoted to
// fiat:USD; a declared peg never reaches it. A read that failed ends the walk with err: a later peg is a different market, and
// taking it because of a blip is not priority order.
func (s *Server) walkUSDPegs(
	ctx context.Context, asset, quote canonical.Asset,
) (snapshot PriceSnapshot, sources []string, ok bool, withheld PriceWithheldReason, err error) {
	// Empty-proxy-pair gate. On a VWAP miss LatestPrice falls through to an UNBOUNDED last-trade
	// scan, which a Soroban token that only trades vs XLM would pay once PER PEG. A probe ERROR falls
	// through to LatestPrice so a blip never suppresses a real price.
	gate, _ := s.Prices.(proxyPairGate)
	for _, peg := range s.USDPeggedClassics {
		if gate != nil {
			exists, gerr := gate.RecentClosedVWAP1mExists(ctx, asset, peg)
			if gerr == nil && !exists {
				continue
			}
		}
		snap, srcs, _, lerr := s.Prices.LatestPrice(ctx, asset, peg)
		switch {
		case errors.Is(lerr, ErrPriceWithheld):
			// A WITHHELD verdict is not a miss. Walk on, a later peg may serve; if none does, the
			// caller reports the loudest reason ([walkWithheldReason]) rather than not-found.
			withheld = walkWithheldReason(withheld, lerr)
			continue
		case errors.Is(lerr, ErrPriceNotFound):
			continue
		case lerr != nil:
			return PriceSnapshot{}, nil, false, "", lerr
		}
		// The reader judged the peg book; an exclusion stored under the requested fiat pair names no book.
		if w := s.pegBucketWithheld(ctx, asset, quote, snap, srcs); w != pricingguard.NotWithheld {
			withheld = walkWithheldReason(withheld, PriceWithheldError(w))
			continue
		}
		// LatestPrice returns the RAW asset/<peg> ratio; this is the SINGLE place the proxy tier
		// is decimals-corrected, against the ACTUAL legs (asset, peg), NOT the requested fiat:USD.
		s.normalizeRawPriceSnapshot(&snap, asset, peg)
		// The wire response reflects what the user asked for, not the proxy peg.
		snap.Quote = quote.String()
		return snap, srcs, true, withheld, nil
	}
	return PriceSnapshot{}, nil, false, withheld, nil
}

// walkWithheldRank orders the reasons [Server.walkUSDPegs] reports when no peg serves: the asset's
// own market below the floor outranks a withheld peg leg, which outranks a refusal that stated
// no reason; an operator exclusion outranks them all, since lifting it is what restores the price.
var walkWithheldRank = map[PriceWithheldReason]int{
	PriceWithheldUnattributed:   1,
	PriceWithheldUpstreamLeg:    2,
	PriceWithheldSubstance:      3,
	PriceWithheldSourceExcluded: 4,
}

// walkWithheldReason folds one refused peg read into the walk's running reason. The peg pair is
// the asset's own market, so `substance` (as the listing says), `source_excluded` and an unstated
// reason pass through; any other cause (a flagged peg issuer, a refused cross) lies beyond it and
// is `upstream_leg`.
func walkWithheldReason(have PriceWithheldReason, err error) PriceWithheldReason {
	got := priceWithheldReason(err)
	if _, ownMarket := walkWithheldRank[got]; !ownMarket {
		got = PriceWithheldUpstreamLeg
	}
	if walkWithheldRank[got] > walkWithheldRank[have] {
		return got
	}
	return have
}

// crossDeclaredPegThroughXLM prices a declared USD peg via its XLM book, price(peg/XLM) x price(XLM/fiat:USD) in exact big.Rat
// (ADR-0003, [crossThroughPivot]); a non-positive or missing leg is a miss. The pivot is read direct, never via the Redis
// composite or stablecoin proxy (it would cancel to 1). Each native/SAC-quoted miss is an unbounded last-trade scan, so it sits
// behind a [proxyPairGate] probe. A withheld leg stops the spelling walk: the scam gate can't fire on a SAC base, so the SAC book
// would publish the declined market. observed_at is the older leg's. Beside pegXLMLegRefused travels the reason: the peg book's
// own, or `upstream_leg` when the pivot was refused.
func (s *Server) crossDeclaredPegThroughXLM(
	ctx context.Context, asset, quote canonical.Asset,
) (PriceSnapshot, []string, pegXLMLegVerdict, PriceWithheldReason) {
	xlm := canonical.NativeAsset()
	if sameAsset(asset, xlm) {
		return PriceSnapshot{}, nil, pegXLMLegNoMarket, ""
	}
	pegLeg, pegSources, verdict, withheld := s.readDeclaredPegXLMLeg(ctx, asset)
	if verdict != pegXLMLegPriced {
		return PriceSnapshot{}, nil, verdict, withheld
	}
	xlmLeg, xlmSources, _, err := s.readPriceWithAliases(ctx, s.Prices, xlm, quote)
	switch {
	case errors.Is(err, ErrPriceWithheld):
		// XLM/USD is the pivot's market, not the peg's own: whatever its reason, it is upstream.
		return PriceSnapshot{}, nil, pegXLMLegRefused, PriceWithheldUpstreamLeg
	case aliasUnread(err) != nil:
		s.logPegLegReadFailure(ctx, aliasUnread(err), xlm, quote)
		return PriceSnapshot{}, nil, pegXLMLegReadFailed, ""
	case errors.Is(err, ErrPriceNotFound):
		return PriceSnapshot{}, nil, pegXLMLegNoMarket, ""
	case err != nil:
		s.logPegLegReadFailure(ctx, err, xlm, quote)
		return PriceSnapshot{}, nil, pegXLMLegReadFailed, ""
	}
	// Both legs are RAW ratios; decimals-correct each before taking the product.
	s.normalizeRawPriceSnapshot(&xlmLeg, xlm, quote)
	price, ok := crossThroughPivot(pegLeg.Price, xlmLeg.Price)
	if !ok {
		return PriceSnapshot{}, nil, pegXLMLegNoMarket, ""
	}
	observedAt := pegLeg.ObservedAt
	if xlmLeg.ObservedAt.Time().Before(observedAt.Time()) {
		observedAt = xlmLeg.ObservedAt
	}
	// The wider window governs; a last-trade-tail leg carries none.
	windowSeconds := pegLeg.WindowSeconds
	if xlmLeg.WindowSeconds > windowSeconds {
		windowSeconds = xlmLeg.WindowSeconds
	}
	sources := unionSources(pegSources, xlmSources)
	// Each leg was judged on its own book; an exclusion stored under the requested pair names neither, so judge the composite.
	if w := s.pegBucketWithheld(ctx, asset, quote, compositeSpan(pegLeg, xlmLeg), sources); w != pricingguard.NotWithheld {
		return PriceSnapshot{}, nil, pegXLMLegRefused, withheldReasonFor(w)
	}
	return PriceSnapshot{
		AssetID:       asset.String(),
		Quote:         quote.String(),
		Price:         price,
		PriceType:     "vwap",
		ObservedAt:    observedAt,
		WindowSeconds: windowSeconds,
	}, sources, pegXLMLegPriced, ""
}

// compositeSpan is the span a two-leg cross pooled, for [Server.pegBucketWithheld]: the earlier leg's window start through
// the later leg's observation, rounded out to whole seconds.
func compositeSpan(a, b PriceSnapshot) PriceSnapshot {
	start := func(p PriceSnapshot) time.Time {
		return p.ObservedAt.Time().Add(-time.Duration(p.WindowSeconds) * time.Second)
	}
	from, to := start(a), a.ObservedAt.Time()
	if s := start(b); s.Before(from) {
		from = s
	}
	if t := b.ObservedAt.Time(); t.After(to) {
		to = t
	}
	span := to.Sub(from)
	secs := int(span / time.Second)
	if span%time.Second != 0 {
		secs++
	}
	return PriceSnapshot{ObservedAt: WireTime(to), WindowSeconds: secs}
}

// readDeclaredPegXLMLeg reads asset/XLM for [Server.crossDeclaredPegThroughXLM]: each peg spelling against each XLM alias; the walk
// advances only on pegXLMLegNoMarket.
// pegXLMLegPriced ends it (fresh beats stale only within a spelling; a zero/unparsable price counts as answered so one degenerate print
// can't hand the deep book to a thin pool).
// pegXLMLegRefused/Flagged end it (the scam gate never fires on a non-classic base); pegXLMLegReadFailed ends it and the route
// errors. Canonical-first order (SAC last).
func (s *Server) readDeclaredPegXLMLeg(
	ctx context.Context, asset canonical.Asset,
) (PriceSnapshot, []string, pegXLMLegVerdict, PriceWithheldReason) {
	xlmForms := assetAliases(canonical.NativeAsset())
	for _, base := range assetAliases(canonical.CanonicalAsset(asset)) {
		snap, srcs, verdict, withheld := s.readPegXLMLegForSpelling(ctx, base, xlmForms)
		if verdict != pegXLMLegNoMarket {
			// Only "found nothing" reaches the next spelling.
			return snap, srcs, verdict, withheld
		}
	}
	return PriceSnapshot{}, nil, pegXLMLegNoMarket, ""
}

// pegXLMLegVerdict is what one read on the declared peg's XLM leg SAID: collapsing to ok=false would turn a refusal or broken
// read into "no market, try the next spelling" and ultimately into the declaration. Values ascend by how much a read says, so a
// spelling's verdict is the maximum of its combinations'.
type pegXLMLegVerdict int

const (
	// pegXLMLegNoMarket: the probe saw no recent closed bucket, or the read was ErrPriceNotFound.
	// The ONLY verdict that lets the walk move to the next spelling.
	pegXLMLegNoMarket pegXLMLegVerdict = iota
	// pegXLMLegReadFailed: an error that is neither not-found nor withheld (transport, timeout).
	// Says nothing about whether a market exists, so the walk stops.
	pegXLMLegReadFailed
	// pegXLMLegFlagged: ErrPriceWithheld for a directory-flagged issuer. The walk stops and the declaration still answers; the
	// scam gate keys on the classic issuer, so its verdict stops a SAC spelling republishing that issuer's refused market.
	pegXLMLegFlagged
	// pegXLMLegRefused: any other ErrPriceWithheld (substance gate on the alias union, or no stated reason); the read's own
	// [PriceWithheldReason] travels beside it. The walk stops and the route withholds rather than print
	// the declaration over it; ranked above pegXLMLegFlagged so a mix fails closed.
	pegXLMLegRefused
	// pegXLMLegPriced: a snapshot was read; a stale snapshot is still priced.
	pegXLMLegPriced
)

// readPegXLMLegForSpelling reads ONE peg spelling against every XLM form; pegXLMLegNoMarket (all forms gate-missed or not-found) is the
// only condition to try the next spelling.
// Among answering forms fresh beats stale (alias order alone would take an old `native` over a fresh SAC book: disjoint venue
// populations), confined to one spelling.
// A refusal or read failure on one XLM form does NOT stop this spelling; only when none priced does it decide. Among refusals a
// stated reason outranks an unattributed one.
func (s *Server) readPegXLMLegForSpelling(
	ctx context.Context, base canonical.Asset, xlmForms []canonical.Asset,
) (PriceSnapshot, []string, pegXLMLegVerdict, PriceWithheldReason) {
	var staleSnap PriceSnapshot
	var staleSources []string
	staleFound := false
	spelling := pegXLMLegNoMarket
	var refused PriceWithheldReason
	for _, xlm := range xlmForms {
		snap, srcs, stale, verdict, reason := s.readPegXLMLegPair(ctx, base, xlm)
		if verdict != pegXLMLegPriced {
			// Keep the loudest verdict: a refusal or failure outranks not-found.
			spelling = max(spelling, verdict)
			if verdict == pegXLMLegRefused && (refused == "" || refused == PriceWithheldUnattributed) {
				refused = reason
			}
			continue
		}
		if !stale {
			return snap, srcs, pegXLMLegPriced, ""
		}
		if !staleFound {
			staleSnap, staleSources, staleFound = snap, srcs, true
		}
	}
	if staleFound {
		return staleSnap, staleSources, pegXLMLegPriced, ""
	}
	return PriceSnapshot{}, nil, spelling, refused
}

// readPegXLMLegPair is one (peg spelling, XLM form) combination of the [Server.readDeclaredPegXLMLeg] walk; it must keep the
// [pegXLMLegVerdict] distinct (a flagged issuer, [PriceWithheldScamIssuer], is pegXLMLegFlagged; other ErrPriceWithheld is
// pegXLMLegRefused, carrying the read's own reason). A probe ERROR falls through to the read so a blip never hides a price.
func (s *Server) readPegXLMLegPair(
	ctx context.Context, base, xlm canonical.Asset,
) (PriceSnapshot, []string, bool, pegXLMLegVerdict, PriceWithheldReason) {
	if gate, wired := s.Prices.(proxyPairGate); wired {
		if exists, gerr := gate.RecentClosedVWAP1mExists(ctx, base, xlm); gerr == nil && !exists {
			return PriceSnapshot{}, nil, false, pegXLMLegNoMarket, ""
		}
	}
	snap, srcs, stale, err := s.Prices.LatestPrice(ctx, base, xlm)
	switch {
	case errors.Is(err, ErrPriceWithheld) && priceWithheldReason(err) == PriceWithheldScamIssuer:
		return PriceSnapshot{}, nil, false, pegXLMLegFlagged, ""
	case errors.Is(err, ErrPriceWithheld):
		return PriceSnapshot{}, nil, false, pegXLMLegRefused, priceWithheldReason(err)
	case errors.Is(err, ErrPriceNotFound):
		return PriceSnapshot{}, nil, false, pegXLMLegNoMarket, ""
	case err != nil:
		s.logPegLegReadFailure(ctx, err, base, xlm)
		return PriceSnapshot{}, nil, false, pegXLMLegReadFailed, ""
	}
	s.normalizeRawPriceSnapshot(&snap, base, xlm)
	return snap, srcs, stale, pegXLMLegPriced, ""
}

func (s *Server) logPegLegReadFailure(ctx context.Context, err error, base, quote canonical.Asset) {
	if ctx.Err() == nil {
		s.logger.Warn("declared peg leg read failed", "err", err, "base", base.String(), "quote", quote.String())
	}
}

// unionSources merges two legs' source sets (deduplicated, sorted): an audit of a crossed price
// needs every venue behind it.
func unionSources(a, b []string) []string {
	seen := make(map[string]struct{}, len(a)+len(b))
	out := make([]string, 0, len(a)+len(b))
	for _, list := range [][]string{a, b} {
		for _, src := range list {
			if _, dup := seen[src]; dup {
				continue
			}
			seen[src] = struct{}{}
			out = append(out, src)
		}
	}
	sort.Strings(out)
	return out
}

// declaredPegPrice is the operator's standing 1:1 declaration at 12 fractional digits; the bytes
// are part of the wire contract.
const declaredPegPrice = "1.000000000000"

// declaredPegSnapshot renders the peg declaration as a snapshot: served for a declared peg with NO market observation, and for a
// `crypto:<STABLE>` ticker in its own fiat.
// ObservedAt is the adoption time ([Server.pegDeclaredAt]), never time.Now(): a clock stamp would pass for an observation. price_type
// "peg" is the durable signal.
func (s *Server) declaredPegSnapshot(asset, quote canonical.Asset) PriceSnapshot {
	return PriceSnapshot{
		AssetID:    asset.String(),
		Quote:      quote.String(),
		Price:      declaredPegPrice,
		PriceType:  "peg",
		ObservedAt: WireTime(s.pegDeclaredAt),
	}
}

// tryFiatCrossRate synthesises a fiat-vs-fiat price from the CurrenciesReader's USD-base snapshot, the last resort (rate_usd[X] is "1 USD
// = N X", so 1 X in Y = rate_usd[Y] / rate_usd[X]).
// PriceType is [PriceTypeReferenceRate]; ok=false when a side isn't fiat, the reader is cold, or a rate is missing or zero. A rate an
// exclusion covers, or one older than [Server.fxCrossMaxAge], withholds the cross (err): the tip has no stale flag to carry it.
func (s *Server) tryFiatCrossRate(ctx context.Context, asset, quote canonical.Asset) (PriceSnapshot, []string, bool, error) {
	if asset.Type != canonical.AssetFiat || quote.Type != canonical.AssetFiat {
		return PriceSnapshot{}, nil, false, nil
	}
	tickers := make([]string, 0, 2)
	for _, code := range []string{asset.Code, quote.Code} {
		if code != "USD" {
			tickers = append(tickers, code)
		}
	}
	if legs, daily, err := s.tipDailyLegs(ctx, tickers); daily {
		if err != nil {
			return PriceSnapshot{}, nil, false, err
		}
		out, sources, ok := tipDailyFiatCross(asset, quote, legs)
		return out, sources, ok, nil
	}
	if s.Currencies == nil {
		return PriceSnapshot{}, nil, false, nil
	}
	snap := s.Currencies.Latest()
	if snap == nil {
		return PriceSnapshot{}, nil, false, nil
	}

	sc := scanFXCrossLegs(snap, asset.Code, quote.Code)
	sources, legs, observedAt := sc.sources, sc.legs, sc.observedAt
	if !sc.foundAsset {
		return PriceSnapshot{}, nil, false, nil
	}
	// rate_usd[USD] is implicitly 1; the snapshot needn't carry a USD entry.
	if !sc.foundQuote {
		if quote.Code != "USD" {
			return PriceSnapshot{}, nil, false, nil
		}
		sc.rateQuote, sc.okQuote = big.NewRat(1, 1), true
	}
	// [Cache.Latest] never expires, so without this bound a forex outage would serve the last fetch
	// forever. observedAt is the older leg's, so one check covers a dead worker and a held ticker.
	if fxCrossStale(observedAt, s.fxCrossMaxAge) {
		return PriceSnapshot{}, nil, false, newPriceWithheld(PriceWithheldFXLeg)
	}
	// A non-positive asset rate is refused here, not at the scan: no step between the two can serve.
	if !sc.okQuote || !sc.okAsset || sc.rateAsset.Sign() <= 0 {
		return PriceSnapshot{}, nil, false, nil
	}
	rateQuoteRat, rateAssetRat := sc.rateQuote, sc.rateAsset
	if err := s.liveRatesWithheld(ctx, legs, snap.PublishedAt); err != nil {
		return PriceSnapshot{}, nil, false, err
	}
	priceStr := formatCrossRate(new(big.Rat).Quo(rateQuoteRat, rateAssetRat))
	return PriceSnapshot{
		AssetID:    asset.String(),
		Quote:      quote.String(),
		Price:      priceStr,
		PriceType:  PriceTypeReferenceRate,
		ObservedAt: WireTime(observedAt),
	}, sources, true, nil
}

// fxCrossScan is both sides of a live fiat cross as found in one snapshot.
// Each rate is exact (ADR-0003): the snapshot's float64 via its shortest round-trip decimal; ok is false when that fails.
type fxCrossScan struct {
	rateAsset, rateQuote   *big.Rat
	okAsset, okQuote       bool
	foundAsset, foundQuote bool
	sources                []string
	legs                   []CurrencyEntry
	observedAt             time.Time
}

// scanFXCrossLegs finds both sides in snap by linear scan: the slice is small (~110) and this is a last-resort fallback.
// observedAt is pulled BACK to the older leg's UpdatedAt: the forex worker may be HOLDING a leg's last guarded rate, and the
// publication time would claim freshness it lacks.
func scanFXCrossLegs(snap *CurrenciesSnapshot, assetCode, quoteCode string) fxCrossScan {
	out := fxCrossScan{observedAt: snap.PublishedAt}
	for _, c := range snap.Currencies {
		if c.Ticker == assetCode {
			out.rateAsset, out.okAsset = new(big.Rat).SetString(strconv.FormatFloat(c.RateUSD, 'f', -1, 64))
			out.foundAsset = true
			out.observedAt = olderNonZero(out.observedAt, c.UpdatedAt)
			out.sources = appendFXSource(out.sources, fxSourceOf(c))
			out.legs = append(out.legs, c)
		}
		if c.Ticker == quoteCode {
			out.rateQuote, out.okQuote = new(big.Rat).SetString(strconv.FormatFloat(c.RateUSD, 'f', -1, 64))
			out.foundQuote = true
			out.observedAt = olderNonZero(out.observedAt, c.UpdatedAt)
			out.sources = appendFXSource(out.sources, fxSourceOf(c))
			out.legs = append(out.legs, c)
		}
		if out.foundAsset && out.foundQuote {
			break
		}
	}
	return out
}

// olderNonZero returns the earlier of a and b, ignoring a zero b.
func olderNonZero(a, b time.Time) time.Time {
	if !b.IsZero() && b.Before(a) {
		return b
	}
	return a
}

// formatCrossRate serialises a fiat cross-rate to a decimal string with up to 15 places, trailing zeros trimmed (bounded for non-
// terminating ratios like 1/3);
// a rate too small for 15 places gets more ([priceRenderScale]) so a positive cross-rate never serves as "0".
func formatCrossRate(r *big.Rat) string {
	s := r.FloatString(priceRenderScale(r, 15))
	if strings.Contains(s, ".") {
		s = strings.TrimRight(s, "0")
		s = strings.TrimRight(s, ".")
	}
	return s
}

// heldWindow is the window a per-pair enrichment lookup must ask for: a held
// (frozen) value was priced by its own window, not the default one.
func heldWindow(frozen bool, snap PriceSnapshot, def time.Duration) time.Duration {
	if frozen && snap.WindowSeconds > 0 {
		return time.Duration(snap.WindowSeconds) * time.Second
	}
	return def
}

// attachConfidence populates snap.Confidence and its factors from the wired ConfidenceLooker.
// Best-effort: misses and read errors leave them nil.
func (s *Server) attachConfidence(r *http.Request, snap *PriceSnapshot, asset, quote canonical.Asset, window time.Duration) {
	if s.Confidence == nil {
		return
	}
	// Loop the alias set as the price read does: a key built from the raw request asset (`native`)
	// finds nothing, and clients read absent confidence as "unknown".
	for _, a := range assetAliases(asset) {
		got, ok, err := s.Confidence.LookupConfidence(r.Context(), a, quote, window)
		if err != nil {
			if !clientAborted(r, err) {
				s.logger.Warn("confidence lookup failed",
					"err", err, "asset", a.String(), "quote", quote.String())
			}
			return
		}
		if !ok {
			continue // cache miss on this spelling — try the next alias
		}
		c := got.Confidence
		snap.Confidence = &c
		f := got.Factors
		snap.ConfidenceFactors = &f
		return
	}
}

// lookupDivergenceFlag is the best-effort divergence lookup for every surface serving a value the verdict speaks to; (false,
// false) when unwired, no verdict, a different window or on error (a price without a verdict beats a 5xx on a Redis blip). Only
// the SERVED spelling is asked: walking aliases would attach crypto:XLM's CEX-checked verdict to native's SDEX price. window is
// the served window, or 0 for the current price. A context-caused error is not logged; the test is on the ERROR, not ctx.Err(),
// so a real store failure still is.
func (s *Server) lookupDivergenceFlag(ctx context.Context, asset, quote canonical.Asset, window time.Duration) (firing, checked bool) {
	if s.Divergence == nil {
		return false, false
	}
	firing, checked, verdictWindow, err := s.Divergence.DivergenceFiringFor(ctx, asset, quote)
	if err != nil {
		if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			s.logger.Warn("divergence lookup failed",
				"err", err, "asset", asset.String(), "quote", quote.String())
		}
		return false, false
	}
	if window > 0 && verdictWindow != window {
		return false, false
	}
	return firing, checked
}

// attachCompositeFlags surfaces the router-quality flags (diverged, rerouted) from [cachekeys.VWAPCompositeMeta] via the OPTIONAL
// [CompositeMetaLooker]; any miss leaves them unset.
// requireTriangulated: true on the ?window= surface (a direct writer may own its per-(pair,window) key); false on the headline surface,
// which reads prices_1m first.
func (s *Server) attachCompositeFlags(r *http.Request, flags *Flags, asset, quote canonical.Asset, window time.Duration, requireTriangulated bool) {
	if requireTriangulated && !flags.Triangulated {
		return
	}
	looker, ok := s.Triangulated.(CompositeMetaLooker)
	if !ok {
		return
	}
	raw, found, err := looker.LookupCompositeMeta(r.Context(), asset, quote, window)
	if err != nil {
		if !clientAborted(r, err) {
			s.logger.Warn("composite meta lookup failed",
				"err", err, "asset", asset.String(), "quote", quote.String())
		}
		return
	}
	if !found {
		return // no router meta for this composite — leave flags unset
	}
	meta, err := cachekeys.DecodeCompositeMeta(raw)
	if err != nil {
		// Enrichment noise, not a serving failure: the price is already computed.
		s.logger.Warn("composite meta decode failed",
			"err", err, "asset", asset.String(), "quote", quote.String())
		return
	}
	flags.Diverged = meta.Diverged
	flags.Rerouted = meta.Rerouted
	flags.PivotUnverified = meta.PivotUnverified
}

// lookupFrozen asks the FrozenLooker (when wired) whether the latest bucket was frozen; checked=false means no verdict (unwired or marker
// read failed), so "unknown" differs from "confirmed not frozen".
func (s *Server) lookupFrozen(r *http.Request, asset, quote canonical.Asset) (frozen, checked bool) {
	if s.Freeze == nil {
		return false, false
	}
	frozen, err := s.Freeze.FrozenForPair(r.Context(), asset, quote)
	if err != nil {
		if !clientAborted(r, err) {
			obs.APIFreezeLookupFailuresTotal.Inc()
			s.logger.Warn("freeze lookup failed",
				"err", err,
				"asset", asset.String(),
				"quote", quote.String())
		}
		return false, false
	}
	return frozen, true
}

// frozenServe is the outcome of [Server.resolveFrozenServe]. "Frozen but nothing to serve" is its own state: read as "not frozen"
// it publishes the bucket the freeze withholds; read as "held" it publishes an empty price.
type frozenServe int

const (
	// frozenServeNotFrozen: no live freeze; serve what was read.
	frozenServeNotFrozen frozenServe = iota
	// frozenServeHeld: frozen, and resolution.snapshot is the held value.
	frozenServeHeld
	// frozenServeNothingHeld: frozen, no held value readable; the caller serves NOTHING.
	frozenServeNothingHeld
)

// frozenResolution carries [Server.resolveFrozenServe]'s verdict; snapshot, sources and triangulated are meaningful only for
// frozenServeHeld.
// checked=false means the marker was unreadable: outcome is frozenServeNotFrozen but means "unknown", so derive no other facts (e.g.
// single_source) from it.
type frozenResolution struct {
	outcome      frozenServe
	checked      bool
	snapshot     PriceSnapshot
	sources      []string
	triangulated bool
	// pairBase is the spelling whose marker fired; composite-meta must ask for the same pair.
	pairBase canonical.Asset
	// withheld, beside frozenServeNothingHeld, is why the held value was refused; a caller that ignores it still serves nothing.
	withheld error
}

// frozenHeldWindows are the aggregator windows a freeze can hold a value for, smallest first, so the answer stays closest to the
// 1m bucket. [Server.heldWindowsFor] narrows them to the windows the pair's marker says are frozen.
var frozenHeldWindows = []time.Duration{5 * time.Minute, time.Hour, 24 * time.Hour}

// resolveFrozenServe makes `flags.frozen` true honestly by making the VALUE the one the freeze holds (ADR-0019), from the aggregator's
// VWAP cache (keepFrozenVWAPAlive):
// prices_1m is never gated by the anomaly checker, so its newest bucket on a frozen pair is the very bucket the freeze refused.
// `served` is the alias the closed read came from (zero on a miss); a `native` request answered from crypto:XLM's bucket is governed by
// crypto:XLM's freeze only ([Server.frozenPairBase]).
func (s *Server) resolveFrozenServe(r *http.Request, requested, served, quote canonical.Asset) frozenResolution {
	pairBase, frozen, checked := s.frozenPairBase(r, requested, served, quote)
	if !frozen {
		return frozenResolution{outcome: frozenServeNotFrozen, checked: checked}
	}
	if s.Triangulated == nil {
		return frozenResolution{outcome: frozenServeNothingHeld, checked: checked}
	}
	// The cache is written with no gate consulted. Scam only, as in [Server.priceFallback]: a triangulated pair has no literal
	// rows, so the substance floor would refuse every held value; a caller whose direct read was refused says so via refusedBy.
	if scamWithheld(r.Context(), s.Scam, pairBase, quote, "frozen_hold") {
		return frozenResolution{outcome: frozenServeNothingHeld, checked: checked, withheld: newPriceWithheld(PriceWithheldScamIssuer)}
	}
	for _, window := range s.heldWindowsFor(r, pairBase, quote) {
		v, found, err := s.lookupCachedVWAP(r.Context(), pairBase, quote, window)
		if err != nil {
			if !clientAborted(r, err) {
				s.logger.Warn("frozen pair: held-value lookup failed",
					"err", err, "asset", pairBase.String(), "quote", quote.String(), "window", window)
			}
			continue
		}
		if !found {
			continue
		}
		// A held value carries no source list; withheld ends the chain (no longer window may answer).
		if w := s.unattributedWithheld(r.Context(), pairBase, quote, v.ObservedAt.Add(-window), v.Triangulated); w != pricingguard.NotWithheld {
			return frozenResolution{outcome: frozenServeNothingHeld, checked: checked, withheld: PriceWithheldError(w)}
		}
		return frozenResolution{
			outcome:      frozenServeHeld,
			checked:      true,
			sources:      []string{},
			triangulated: v.Triangulated,
			pairBase:     pairBase,
			snapshot: withCoverage(PriceSnapshot{
				AssetID:   requested.String(),
				Quote:     quote.String(),
				Price:     v.Value,
				PriceType: "vwap",
				// When the held value was observed, not read: a hold makes them differ.
				ObservedAt:    WireTime(v.ObservedAt),
				WindowSeconds: int(window / time.Second),
			}, v.Coverage),
		}
	}
	return frozenResolution{outcome: frozenServeNothingHeld, checked: checked}
}

// heldWindowsFor is [frozenHeldWindows] narrowed to the windows the pair's marker holds: a recovered window's cache entry
// is its current value, not a held one, and must not be served as the freeze's. Every window when the marker cannot say,
// names none of them, or cannot be read.
func (s *Server) heldWindowsFor(r *http.Request, pairBase, quote canonical.Asset) []time.Duration {
	looker, ok := s.Freeze.(FrozenWindowLooker)
	if !ok {
		return frozenHeldWindows
	}
	_, frozen, err := looker.FrozenWindows(r.Context(), pairBase, quote)
	if err != nil || len(frozen) == 0 {
		return frozenHeldWindows
	}
	held := make([]time.Duration, 0, len(frozenHeldWindows))
	for _, w := range frozenHeldWindows {
		if slices.Contains(frozen, w) {
			held = append(held, w)
		}
	}
	if len(held) == 0 {
		return frozenHeldWindows
	}
	return held
}

// refusedBy withdraws a held value when the caller's own read of the pair was withheld (directWithheld non-nil): the pair has a
// market of its own and it was refused, so the ungated cache must not publish it in its place.
func (f frozenResolution) refusedBy(directWithheld error) frozenResolution {
	if f.outcome != frozenServeHeld || directWithheld == nil {
		return f
	}
	return frozenResolution{outcome: frozenServeNothingHeld, checked: f.checked, withheld: directWithheld}
}

// resolveFrozenServeFor is [Server.resolveFrozenServe] for the snapshot in hand. An ADR-0051 cross is governed by its USD leg's marker
// (as /v1/price?quote=fiat:USD reads it);
// a frozen leg serves its held value converted at a fixing, or nothing, never the refused bucket times the rate.
func (s *Server) resolveFrozenServeFor(r *http.Request, snap PriceSnapshot, requested, served, quote canonical.Asset) frozenResolution {
	if c := snap.cryptoCross; c != nil {
		return s.resolveFrozenCryptoCross(r, c, requested, quote)
	}
	leg := snap.usdLeg
	if leg == nil {
		return s.resolveFrozenServe(r, requested, served, quote)
	}
	held := s.resolveFrozenServe(r, requested, leg.served, defaultPriceQuote)
	if held.outcome != frozenServeHeld {
		return held
	}
	// Converting at the fixing bound to its own bucket end keeps the hold one answer.
	bound, err := s.bindFXFixings(r.Context(), []string{quote.Code}, time.Time(held.snapshot.ObservedAt))
	if errors.Is(err, ErrPriceWithheld) {
		return frozenResolution{outcome: frozenServeNothingHeld, checked: held.checked, withheld: err}
	}
	if err != nil {
		return frozenResolution{outcome: frozenServeNothingHeld, checked: held.checked}
	}
	b := bound[quote.Code]
	converted, ok := convertAtFixing(held.snapshot, held.sources, quote, b)
	if !ok {
		return frozenResolution{outcome: frozenServeNothingHeld, checked: held.checked}
	}
	held.snapshot = converted
	held.sources, held.triangulated = []string{b.Source}, true
	return held
}

// frozenPairBase reports which spelling's freeze marker GOVERNS this response. With a closed bucket read, only its alias's marker
// counts (the requested literal judges a DIFFERENT venue population); with none (`served` zero) every spelling governs, since the
// fallback chain doesn't report its leg ([Server.frozenAnyAlias]).
func (s *Server) frozenPairBase(r *http.Request, requested, served, quote canonical.Asset) (asset canonical.Asset, frozen, checked bool) {
	if served.IsZero() {
		return s.frozenAnyAlias(r, requested, quote)
	}
	frozen, checked = s.lookupFrozen(r, served, quote)
	if !checked {
		return canonical.Asset{}, false, false
	}
	if frozen {
		return served, true, true
	}
	return canonical.Asset{}, false, true
}

// frozenAnyAlias reads the freeze marker of every spelling of requested against quote; a frozen one governs at once, else checked
// is true only when every read succeeded (one failed read is "unknown", never "confirmed not frozen").
func (s *Server) frozenAnyAlias(r *http.Request, requested, quote canonical.Asset) (asset canonical.Asset, frozen, checked bool) {
	allChecked := true
	for _, alias := range assetAliases(requested) {
		aliasFrozen, aliasChecked := s.lookupFrozen(r, alias, quote)
		if !aliasChecked {
			allChecked = false
			continue
		}
		if aliasFrozen {
			return alias, true, true
		}
	}
	return canonical.Asset{}, false, allChecked
}

// writeFrozenNothingHeldProblem is the single-asset refusal for frozenServeNothingHeld: a 503, not a 404 (prices exist and the
// freeze clears on its own, so retry is right), with its own title and detail since the "market too thin" wording would misstate
// why. A held value withheld by a gate is that gate's 404 instead.
func writeFrozenNothingHeldProblem(w http.ResponseWriter, r *http.Request, asset, quote canonical.Asset, held frozenResolution) {
	if held.withheld != nil {
		writePriceWithheldProblem(w, r, asset, quote, priceWithheldReason(held.withheld))
		return
	}
	writeProblem(w, r,
		"https://api.stellarindex.io/errors/price-unavailable",
		"Price frozen — no last-known-good value available", http.StatusServiceUnavailable,
		asset.String()+" / "+quote.String()+
			" is frozen by anomaly detection (ADR-0019) and no last-known-good value is currently held,"+
			" so the refused bucket is not published in its place — retry shortly,"+
			" or read the raw market via /v1/price/tip or /v1/observations and apply your own judgement")
}

// holdFrozenBatchRow is [Server.resolveFrozenServe] for one /v1/price/batch row: a frozen row carries the held value; one with
// nothing held is omitted and named on `withheld`: prices exist and the freeze gate declined them, so it must not read as "no data".
func (s *Server) holdFrozenBatchRow(r *http.Request, row batchRowResult, served, quote canonical.Asset) batchRowResult {
	held := s.resolveFrozenServeFor(r, row.snap, row.asset, served, quote)
	switch held.outcome {
	case frozenServeNotFrozen:
		row.freezeUnknown = s.Freeze != nil && !held.checked
		return row
	case frozenServeNothingHeld:
		return batchRowResult{skip: true, withheld: true}
	case frozenServeHeld:
	}
	row.snap, row.sources, row.triangulated = held.snapshot, held.sources, held.triangulated
	row.stale, row.frozen = true, true
	return row
}

// handlePriceBatch serves GET /v1/price/batch?asset_ids=A,B,C&quote=<id>: missing observations are omitted, not 404'd, so callers see
// which assets are missing.
// asset_ids count 1..100 (priceBatchMaxAssets; POST up to 1000), de-duplicated server-side; the envelope Stale flag is the OR of per-row
// flags, as on /v1/price.
func (s *Server) handlePriceBatch(w http.ResponseWriter, r *http.Request) {
	// `pairs=` is an alias for `asset_ids=` (CG-style clients call it that). Passing both is a
	// 400 rather than a silent precedence.
	rawIDs := r.URL.Query().Get("asset_ids")
	rawPairs := r.URL.Query().Get("pairs")
	if rawIDs != "" && rawPairs != "" {
		writeProblem(w, r,
			"https://api.stellarindex.io/errors/invalid-parameter",
			"`asset_ids` and `pairs` are mutually exclusive", http.StatusBadRequest,
			"both query parameters refer to the same value — pick one (this endpoint's canonical form is `asset_ids=`; `pairs=` is accepted as an alias for cross-endpoint compatibility)")
		return
	}
	if rawIDs == "" {
		rawIDs = rawPairs
	}
	if rawIDs == "" {
		writeProblem(w, r,
			"https://api.stellarindex.io/errors/missing-asset-ids",
			"Missing asset_ids parameter", http.StatusBadRequest,
			"asset_ids query parameter is required (comma-separated; `pairs=` is accepted as an alias)")
		return
	}
	s.runPriceBatch(w, r, strings.Split(rawIDs, ","), r.URL.Query().Get("quote"), priceBatchMaxAssets)
}

// handlePriceBatchPost serves POST /v1/price/batch with JSON body {"asset_ids": [...], "quote": "..."}: GET semantics with the
// ceiling raised to 1000 (a 1000-entry query string exceeds most reverse-proxies' default 8 KiB header limit).
func (s *Server) handlePriceBatchPost(w http.ResponseWriter, r *http.Request) {
	// 1 MiB is plenty for 1000 asset ids (well under 100 KiB) and bounds parse memory.
	const maxBody = 1 << 20
	r.Body = http.MaxBytesReader(w, r.Body, maxBody)

	var body struct {
		AssetIDs []string `json:"asset_ids"`
		Quote    string   `json:"quote"`
	}
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil {
		writeProblem(w, r,
			"https://api.stellarindex.io/errors/invalid-body",
			"Invalid JSON body", http.StatusBadRequest, err.Error())
		return
	}
	if len(body.AssetIDs) == 0 {
		writeProblem(w, r,
			"https://api.stellarindex.io/errors/missing-asset-ids",
			"Missing asset_ids", http.StatusBadRequest,
			"request body must include a non-empty asset_ids array")
		return
	}
	s.runPriceBatch(w, r, body.AssetIDs, body.Quote, priceBatchMaxAssetsPOST)
}

// runPriceBatch is the shared core of GET + POST /v1/price/batch: trims, de-duplicates (first-occurrence order), enforces `limit`, parses
// the quote (default fiat:USD).
// Each helper writes its own problem+json on failure and signals via a sentinel return.
func (s *Server) runPriceBatch(w http.ResponseWriter, r *http.Request, rawIDs []string, rawQuote string, limit int) {
	if s.Prices == nil {
		writeProblem(w, r,
			"https://api.stellarindex.io/errors/price-unavailable",
			"Price serving not configured", http.StatusServiceUnavailable,
			"this deployment has no PriceReader wired — check binary configuration")
		return
	}
	ids, ok := s.parsePriceBatchIDs(w, r, rawIDs, limit)
	if !ok {
		return
	}
	quote, ok := s.parsePriceBatchQuote(w, r, rawQuote)
	if !ok {
		return
	}
	// Charge one rate-limit token PER ID before resolving any: the pre-dispatch charge is one token
	// per request, so a 1000-id POST would otherwise buy a thousand resolutions for one. Charged on
	// the de-duplicated count (the work done) and only once well-formed, so a 400 costs the base token.
	if !middleware.ChargeRateLimit(w, r, len(ids)) {
		return
	}
	// The monthly meter counts the same ids, one unit per price; after the rate-limit charge so a
	// 429 meters one unit.
	middleware.ChargeUsage(r, len(ids))
	s.lookupPriceBatch(w, r, ids, quote)
}

// parsePriceBatchIDs trims, de-duplicates and length-checks asset_ids; ok=false means a problem
// was written.
func (s *Server) parsePriceBatchIDs(w http.ResponseWriter, r *http.Request, rawIDs []string, limit int) ([]string, bool) {
	ids := make([]string, 0, len(rawIDs))
	seen := make(map[string]struct{}, len(rawIDs))
	for _, p := range rawIDs {
		t := strings.TrimSpace(p)
		if t == "" {
			continue
		}
		if _, dup := seen[t]; dup {
			continue
		}
		seen[t] = struct{}{}
		ids = append(ids, t)
	}
	if len(ids) == 0 {
		writeProblem(w, r,
			"https://api.stellarindex.io/errors/missing-asset-ids",
			"Missing asset_ids", http.StatusBadRequest,
			"asset_ids must contain at least one non-empty id")
		return nil, false
	}
	if len(ids) > limit {
		writeProblem(w, r,
			"https://api.stellarindex.io/errors/too-many-assets",
			"Too many assets", http.StatusBadRequest,
			fmt.Sprintf("asset_ids may contain at most %d entries", limit))
		return nil, false
	}
	return ids, true
}

// parsePriceBatchQuote parses the optional quote (default fiat:USD); ok=false means a 400 was written.
func (s *Server) parsePriceBatchQuote(w http.ResponseWriter, r *http.Request, raw string) (canonical.Asset, bool) {
	if raw == "" {
		return defaultPriceQuote, true
	}
	q, err := parsePriceLeg(raw)
	if err != nil {
		writeProblem(w, r,
			"https://api.stellarindex.io/errors/invalid-quote",
			"Invalid quote identifier", http.StatusBadRequest,
			err.Error())
		return canonical.Asset{}, false
	}
	return q, true
}

// ─── Helpers for PriceReader implementations ──────────────────────

// LastTradeToSnapshot converts a canonical.Trade to a last_trade PriceSnapshot (QuoteAmount / BaseAmount as a decimal string); ok is false for a zero leg.
func LastTradeToSnapshot(t canonical.Trade, decimals int) (PriceSnapshot, bool) {
	price, ok := priceRatioDecimal(t, decimals)
	if !ok {
		return PriceSnapshot{}, false
	}
	return PriceSnapshot{
		AssetID:    t.Pair.Base.String(),
		Quote:      t.Pair.Quote.String(),
		Price:      price,
		PriceType:  "last_trade",
		ObservedAt: WireTime(t.Timestamp),
	}, true
}

// VWAP1mToSnapshot maps a prices_1m row to a [PriceSnapshot]; `vwap` is unparsed NUMERIC text and observed_at is the END of the closed window.
func VWAP1mToSnapshot(assetID, quote, vwap string, bucketStart time.Time) PriceSnapshot {
	return PriceSnapshot{
		AssetID:       assetID,
		Quote:         quote,
		Price:         vwap,
		PriceType:     "vwap",
		ObservedAt:    WireTime(bucketStart.Add(60 * time.Second)),
		WindowSeconds: 60,
	}
}

// priceRatioDecimal returns QuoteAmount / BaseAmount (raw stroop units) as a decimal string via big.Rat, no float (ADR-0003); ok=false
// when either leg is not positive.
// It truncates, never rounds, and extends a ratio too small for `decimals` rather than serving zero ([ratToDecimal], so /v1/history and
// bucketed surfaces agree digit for digit).
func priceRatioDecimal(t canonical.Trade, decimals int) (string, bool) {
	base, quote := t.BaseAmount.BigInt(), t.QuoteAmount.BigInt()
	if base.Sign() <= 0 || quote.Sign() <= 0 {
		return "", false
	}
	return ratToDecimal(new(big.Rat).SetFrac(quote, base), decimals), true
}

func leftPad(s string, n int, c byte) string {
	buf := make([]byte, n+len(s))
	for i := 0; i < n; i++ {
		buf[i] = c
	}
	copy(buf[n:], s)
	return string(buf)
}

// parsePriceQuoteParam parses the optional ?quote= (default fiat:USD); ok=false means a 400 was written.
func parsePriceQuoteParam(w http.ResponseWriter, r *http.Request) (canonical.Asset, bool) {
	rawQuote := r.URL.Query().Get("quote")
	if rawQuote == "" {
		return defaultPriceQuote, true
	}
	quote, err := parsePriceLeg(rawQuote)
	if err != nil {
		writeProblem(w, r,
			"https://api.stellarindex.io/errors/invalid-quote",
			"Invalid quote identifier", http.StatusBadRequest,
			err.Error())
		return canonical.Asset{}, false
	}
	return quote, true
}
