package v1

import (
	"context"
	"math/big"
	"strings"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/canonical"
	"github.com/Stellar-Index/StellarIndex/internal/obs"
	"github.com/Stellar-Index/StellarIndex/internal/robuststat"
	"github.com/Stellar-Index/StellarIndex/internal/rwa"
	"github.com/Stellar-Index/StellarIndex/internal/sources/external"
	"github.com/Stellar-Index/StellarIndex/internal/sources/external/tiingo"
	"github.com/Stellar-Index/StellarIndex/internal/storage/timescale"
	"github.com/Stellar-Index/StellarIndex/internal/worker"
)

// Oracle NAV reference and premium/discount for /v1/rwa/assets.
//
// Five rules gate the premium, each blocking a number that would mean other than it says. R-0:
// bound to this exact (code, issuer), since a code-only join would price an unrelated token against
// a real security ([rwa.InstrumentFeed], ADR-0040). R-A: quoted in dollars. R-B: prices one token
// (`rwa:XAU` is not bindable). R-C: published by an [external.ClassOracle]; a premium against an
// aggregator compares the market with itself. R-D: the market price is observed, not a
// `price_basis` peg or derivation. A refused row names its rule and never carries a zero.
//
// `reference_valuation` skips R-D, so it is published under its own name and total, never inside
// `market_cap_usd`.

// rwaReferenceTTL bounds reuse of one oracle-stream snapshot. 30s keeps the surface off a
// per-request hypertable scan; far shorter than [rwaMembershipTTL] because prices move faster.
const rwaReferenceTTL = 30 * time.Second

// rwaReferenceStaleAfter is the age past which a reference is served with `stale: true`. 72h
// covers a weekend plus a holiday. It labels and does not withhold: Friday's NAV is still Monday's.
const rwaReferenceStaleAfter = 72 * time.Hour

// rwaReferenceMaxAge is the age past which an observation is not served at all (the window LatestOracleStreams defines an active stream
// by); needed because a snapshot is carried forward across a failed read.
const rwaReferenceMaxAge = 7 * 24 * time.Hour

// rwaFundNAVMaxAge is the oldest fund NAV served. Five days spans a weekend plus a holiday;
// older means the feed stopped.
const rwaFundNAVMaxAge = 5 * 24 * time.Hour

// rwaFundNAVDecimalsPublished is the precision a fund NAV is published at (to the cent).
const rwaFundNAVDecimalsPublished = 2

// rwaNAVDisagreementTolerance is half a cent, the rounding a 2-dp NAV carries.
var rwaNAVDisagreementTolerance = big.NewRat(1, 200)

// rwaFundNAVTicker is the (code, issuer) to fund ticker join; a variable so a test can override it.
var rwaFundNAVTicker = rwa.FundNAVTicker

// rwaReferenceRefreshTimeout bounds one detached oracle-stream read (mirrors oracleFetchBudget);
// it must outlive the request that happened to notice the cache was cold.
const rwaReferenceRefreshTimeout = 30 * time.Second

// ─── wire shape ─────────────────────────────────────────────────────

// RWAReference is an independent oracle's valuation of the instrument a token anchors to, not this platform's price; both figures are served so readers see them independently.
type RWAReference struct {
	// PriceUSD is the oracle's value verbatim at the feed's own decimal scale (a decimal string).
	// Not re-rounded: the scale states the oracle's precision.
	PriceUSD string `json:"price_usd"`
	// Source is the registered oracle that published it.
	Source string `json:"source"`
	// Credit names the vendor behind Source when it is a licensed off-chain feed; absent for on-chain oracles.
	Credit string `json:"credit,omitempty"`
	// Feed is the canonical asset id the oracle priced (`rwa:<CODE>`), so a reader can check the
	// figure against /v1/oracle/latest.
	Feed string `json:"feed"`
	// Quote is the denominator, always `fiat:USD` on a served row. On the wire because a NAV feed
	// denominated in a reserve asset is a ratio, invisible in the number alone.
	Quote string `json:"quote"`
	// AsOf is when the oracle published it; the market price beside it carries its own as_of.
	AsOf WireTime `json:"as_of"`
	// Stale marks a reference older than 72h, served but labelled. On a [RWAReferenceProspectusCNAV]
	// reference it marks a binding past [rwa.ConstantNAVReviewInterval]: the NAV does not age, the
	// reading of it does.
	Stale bool `json:"stale,omitempty"`
	// Provenance names what kind of figure this is (oracle NAV, fund NAV, listing price, prospectus
	// constant NAV, curator price). They are different claims, so it is mandatory.
	Provenance string `json:"provenance"`
	// DecimalsPublished is the publisher's stated precision when coarser than the wire scale
	// suggests (a fund NAV to the cent cannot resolve less than half a cent).
	DecimalsPublished *int `json:"decimals_published,omitempty"`
	// NAVDisagreement marks an oracle reference whose fund's own NAV differs by more than half a
	// cent, or whose issuer-published NAV differs by more than [rwaIssuerNAVDisagreement]. The
	// oracle figure is still served; the flag says another published source disagrees.
	NAVDisagreement bool `json:"nav_disagreement,omitempty"`
	// IssuerNAV is the issuer's own figure before conversion, on an [RWAReferenceIssuerNAV] reference only.
	IssuerNAV *RWAIssuerNAV `json:"issuer_nav,omitempty"`
}

// RWAIssuerNAV is the issuer-published NAV per share behind an [RWAReferenceIssuerNAV] reference, so the dollar figure can be recomputed.
type RWAIssuerNAV struct {
	// Value is the NAV per share in Currency, as the issuer published it.
	Value string `json:"value"`
	// Currency is the ISO 4217 code the issuer publishes the NAV in.
	Currency string `json:"currency"`
	// SourceURL is the issuer endpoint the NAV was read from.
	SourceURL string `json:"source_url"`
	// FXRateUSD is the dollar value of one unit of Currency the conversion used; absent when Currency is USD.
	FXRateUSD *string `json:"fx_rate_usd,omitempty"`
	// FXAsOf is that rate's own date; absent when Currency is USD.
	FXAsOf *WireTime `json:"fx_as_of,omitempty"`
}

// RWAReference provenances.
const (
	// RWAReferenceOracleNAV is a registered oracle feed's value for the instrument, joined through
	// the curated (code, issuer) binding. The strongest arm.
	RWAReferenceOracleNAV = "oracle_instrument_nav"
	// RWAReferenceListingPrice is the listing directory's USD price for the TOKEN, not the
	// instrument, so it cannot produce a premium. Available to any contract row the directory names.
	RWAReferenceListingPrice = "listing_platform_price"
	// RWAReferenceProspectusCNAV is the issuer's NAV for a share class whose fund rules fix it,
	// bound on the exact (code, issuer) in rwa.ConstantNAV. Taken only when neither an oracle
	// binding nor a usable listing price (positive, parseable, inside the reference bound) exists.
	RWAReferenceProspectusCNAV = "prospectus_constant_nav"
	// RWAReferenceFundNAV is the fund's daily NAV per share, bound on the exact (code, issuer) in
	// rwa.FundNAVTicker. Ranks below the oracle arm and above the listing arm; published to the cent.
	RWAReferenceFundNAV = "fund_nav"
	// RWAReferenceIssuerNAV is the NAV per share the issuer publishes through its own API, bound on
	// the exact contract or (code, issuer) in rwa.IssuerNAVFor and converted to dollars at the
	// served FX rate. A primary source: ranks below the oracle arm, which relays it on-chain, and
	// above the fund-NAV, prospectus and listing arms.
	RWAReferenceIssuerNAV = "issuer_nav_api"
)

// rwaIssuerNAVBarred is the registry's withhold switch for an issuer NAV source; a variable so a test can exercise a barred
// source's arm mechanics. A barred series reaches neither the reference, its valuation, nor nav_disagreement.
var rwaIssuerNAVBarred = external.RedistributionBarred

// An issuer NAV's age is counted in missed business days ([rwaIssuerNAVMissedDays]) from when its figure first appeared
// ([external.NAVFigureSince], the origin the alert gauge carries), so a weekend never counts and a
// holiday closure costs only its own days. Past one missed day it is served labelled stale; past three it is refused, which
// covers a weekend plus a two-day closure with a day to spare and caps a stopped series at seven calendar days.
const (
	rwaIssuerNAVStaleAfterMissed   = 1
	rwaIssuerNAVExpiredAfterMissed = 3
)

// rwaIssuerNAVDisagreement is 0.5%: wider than the FX rate's intraday drift against an oracle's push, narrow enough to catch a
// stale oracle or a mis-bound series.
var rwaIssuerNAVDisagreement = big.NewRat(1, 200)

// rwaIssuerNAVFXSkew is the widest gap between the FX rate's date and the oracle push the disagreement test compares across;
// beyond a day, a weekly MXN or BRL move alone exceeds [rwaIssuerNAVDisagreement].
const rwaIssuerNAVFXSkew = 24 * time.Hour

// RWAReferenceValuation is circulating supply valued at the REFERENCE price, never folded into `valuation.market_cap_usd` and not to be called a market cap.
type RWAReferenceValuation struct {
	// Status is the single authority on why there is no figure. Where a rule refuses the reference
	// itself it carries the SAME string as `premium.status`, assigned together.
	Status string `json:"status"`
	// ValueUSD is circulating supply (scaled by the asset's decimals) times the reference price, as
	// a 2-dp decimal string from exact rational arithmetic, never a float. Present iff published.
	ValueUSD *string `json:"value_usd,omitempty"`
	// unansweredBy names the read that did not answer on a reference_unavailable row, for the summary basis.
	unansweredBy string
}

// The reads whose silence refuses a row as reference_unavailable.
const (
	rwaUnansweredOracle  = "the oracle reference read"
	rwaUnansweredListing = "the listing directory read"
	rwaUnansweredBoth    = "the oracle and listing directory reads"
)

// RWAReferenceValuation statuses NOT shared with the premium; every other value is an RWAPremium
// constant, because the rule that refused the premium refused this too.
const (
	// RWAReferenceValuationPublished — a reference price and a supply reading were both available.
	RWAReferenceValuationPublished = "published"
	// RWAReferenceValuationDecimalsUnknown — the token's declared scale is missing. Defaulting it
	// would publish a total wrong by a power of ten.
	RWAReferenceValuationDecimalsUnknown = "decimals_unavailable"
	// RWAReferenceValuationNoSupply — no usable circulating-supply reading (non-numeric or negative
	// counts as none). The premium is unaffected: it compares two prices and needs no supply.
	RWAReferenceValuationNoSupply = "supply_unavailable"
)

// RWAPremium is the token's market price measured against the oracle's valuation of the instrument, or the reason there is no such figure.
type RWAPremium struct {
	Status string `json:"status"`
	// Pct is (market − reference) / reference × 100 as a decimal string. Present only when Status
	// is published, never zero-filled: no comparison is not the same statement as "trades at par".
	Pct *string `json:"pct,omitempty"`
}

// RWAPremium status values.
const (
	// RWAPremiumPublished — both figures exist and are comparable.
	RWAPremiumPublished = "published"
	// RWAPremiumIssuerFlagged — the issuer carries a scam-class directory tag. No valuation is
	// published for it: an impersonator handed a real instrument's NAV is the claim the flag denies.
	RWAPremiumIssuerFlagged = "withheld_issuer_flagged"
	// RWAPremiumIssuerUnchecked — the issuer's directory read failed. An unanswered read is not
	// "no scam tag", so the reference is withheld exactly as it is for a flagged issuer.
	RWAPremiumIssuerUnchecked = "withheld_issuer_unchecked"
	// RWAPremiumContractNotBound: the member is contract-issued and nothing binds a contract address
	// to an oracle feed. The symbol join is refused: the contract authors its own SEP-41 symbol.
	RWAPremiumContractNotBound = "reference_contract_not_bound"
	// RWAPremiumNotBound — no curated binding ties this exact (code, issuer) to an oracle feed,
	// usually a code collision or an issuer nobody has bound yet.
	RWAPremiumNotBound = "reference_not_bound"
	// RWAPremiumReferenceISINMismatch — the ISIN the issuer's SEP-1 declares contradicts the
	// constant-NAV table, so nothing is served until re-verified (it would attach one security's NAV
	// to a row naming another).
	RWAPremiumReferenceISINMismatch = "reference_isin_mismatch"
	// RWAPremiumNoReference — the pair IS bound, but the oracle stream carries no row for its feed.
	RWAPremiumNoReference = "no_reference_feed"
	// RWAPremiumReferenceUnavailable — a read the row depends on did not answer: the oracle read, or for an unbound row the
	// listing-directory read (failed, unwired, or no fresh rows). A failed read must not report an absence as a finding.
	RWAPremiumReferenceUnavailable = "reference_unavailable"
	// RWAPremiumReferenceExpired — the bound feed's latest observation is older than the 7-day
	// active-stream window. Reached only when a snapshot is carried across a sustained read failure.
	RWAPremiumReferenceExpired = "reference_expired"
	// RWAPremiumReferenceOutsideListingBound — the issuer NAV, in dollars, sits outside the served guard's band
	// ([robuststat.GuardRatioBound]) around the token's listing price: a slipped decimal or unit, not a valuation.
	RWAPremiumReferenceOutsideListingBound = "reference_outside_listing_bound"
	// RWAPremiumReferenceUncorroborated — the contract's feed has no check but the address's own listing price, and no usable
	// listing price exists, so the value is refused rather than served unchecked.
	RWAPremiumReferenceUncorroborated = "reference_uncorroborated"
	// RWAPremiumNotInstrumentScoped — the feed prices an off-chain quantity in its own unit (a troy
	// ounce, one fund share) rather than one token; a ratio to a token price is a unit conversion.
	RWAPremiumNotInstrumentScoped = "reference_not_instrument_scoped"
	// RWAPremiumReferenceNotUSD — the stored quote is not fiat:USD, so the value is a ratio in a
	// reserve asset, not a dollar figure. Not converted here.
	RWAPremiumReferenceNotUSD = "reference_not_usd_denominated"
	// RWAPremiumNoMarketPrice — a reference exists but no served USD market price does. The
	// reference itself is still published.
	RWAPremiumNoMarketPrice = "no_market_price"
	// RWAPremiumMarketNotObserved — the served price is a declared peg or a derivation, not a market
	// observation; a premium against it would report the issuer's claim as a market finding.
	RWAPremiumMarketNotObserved = "market_price_not_observed"
	// RWAPremiumReferenceNotPositive — the oracle published a non-positive value; nothing divides by it.
	RWAPremiumReferenceNotPositive = "reference_not_positive"
	// RWAPremiumMarketOutsideBand — the market price is outside [rwaPremiumWithinReference] of the oracle's value,
	// the judge /v1/rwa/premium refuses a day by, so the two surfaces never disagree on one print.
	RWAPremiumMarketOutsideBand = RWAPremiumExcludedMarketOutsideBand
	// RWAPremiumReferenceNotOracle: the reference is a listing price, so no premium is computed
	// (R-C) though the reference valuation is still published; it aggregates the same markets ours does.
	RWAPremiumReferenceNotOracle = "reference_is_a_listing_price"
	// RWAPremiumReferenceNotOracleCNAV — the reference is a prospectus constant NAV, not an oracle
	// valuation, so no premium is computed. See [RWAReferenceProspectusCNAV].
	RWAPremiumReferenceNotOracleCNAV = "reference_is_a_prospectus_nav"
	// RWAPremiumReferenceNotOracleCurator — the reference is a curator's uploaded price; no premium.
	// See [RWAReferenceCuratorPrice] in rwa_curated.go.
	RWAPremiumReferenceNotOracleCurator = "reference_is_a_curator_price"
	// RWAPremiumReferenceNotOracleFundNAV — a fund NAV rounded to the cent carries half a cent of
	// error, which on a one-dollar share is a half-percent premium the market never paid.
	RWAPremiumReferenceNotOracleFundNAV = "reference_is_a_fund_nav"
	// RWAPremiumReferenceNotOracleIssuerNAV — the reference is an issuer-published NAV converted at
	// an FX rate; a premium against it would carry the FX timing as a market finding.
	RWAPremiumReferenceNotOracleIssuerNAV = "reference_is_an_issuer_nav"
)

// ─── snapshot ───────────────────────────────────────────────────────

// rwaReference is one admissible reference, reduced from an oracle row.
type rwaReference struct {
	priceUSD *big.Rat
	// wire is the published decimal string at the feed's own scale.
	wire   string
	source string
	feed   string
	asset  canonical.Asset
	asOf   time.Time
	// nav and currency are set on an issuer NAV only, whose wire and value are in that currency, not dollars.
	nav      *big.Rat
	currency string
	// since, on an issuer NAV only, is when its figure first appeared ([external.NAVFigureSince]), at or before asOf; the
	// NAV's staleness and expiry count from it, while asOf stays the issuer's own stamp.
	since time.Time
}

// rwaFXRate is the dollar value of one unit of a NAV currency, read once per build through the judged FX path.
type rwaFXRate struct {
	rate *big.Rat
	wire string
	asOf time.Time
}

// rwaReferences is one oracle-stream snapshot reduced to what this surface may publish, keyed by the FEED code exactly as the allow-list
// spells it, never folded; the asset-to-feed join is [rwa.InstrumentFeed].
type rwaReferences struct {
	// byFeed holds the references that passed R-A and R-C.
	byFeed map[string]rwaReference
	// nonUSD records feeds whose only oracle rows are not dollar-denominated (value: the quote's
	// canonical id), so a row can state THAT rather than the weaker "no feed".
	nonUSD map[string]string
	// fundNAV holds the latest dollar NAV per fund ticker, keyed by the ticker verbatim.
	fundNAV map[string]rwaReference
	// globalUSD holds the newest aggregator USD price per global ticker, keyed by canonical asset
	// id. Read by [Server.applyGlobalMarket], not here.
	globalUSD map[string]rwaReference
	// issuerNAV holds the newest issuer-published NAV per series, keyed by [rwaIssuerNAVKey].
	issuerNAV map[string]rwaReference
	// fxUSD holds, on a judged copy only, the FX rate per NAV currency ([Server.rwaIssuerNAVFX]).
	fxUSD map[string]rwaFXRate
	// withheldFeed, withheldNAV and withheldIssuerNAV hold, on a judged copy only, the keys an exclusion withholds.
	withheldFeed, withheldNAV, withheldIssuerNAV map[string]rwaWithheldRef
	// available is false when no oracle reader is wired or the read failed; a failed read may not
	// claim "the oracles publish nothing for these instruments".
	available bool
}

// addSideFeed files u under fundNAV, issuerNAV or globalUSD and reports whether
// one claimed it, so the instrument-feed rules below never see it.
func (r *rwaReferences) addSideFeed(u canonical.OracleUpdate) bool {
	return rwaAddFundNAV(r.fundNAV, u) || rwaAddIssuerNAV(r.issuerNAV, u, time.Now()) || addGlobalMarketRow(r.globalUSD, u)
}

// rwaIssuerNAVKey keys an issuer NAV series: the symbol is the issuer's, so the source qualifies it.
func rwaIssuerNAVKey(source, symbol string) string { return source + "/" + symbol }

// rwaAddIssuerNAV keeps the newest NAV per issuer series, in its own currency, and reports whether u was an issuer-NAV row. A
// row dated after now is dropped: a NAV cannot value a day that has not happened, and it would read as fresh for days.
func rwaAddIssuerNAV(into map[string]rwaReference, u canonical.OracleUpdate, now time.Time) bool {
	if !rwa.IsIssuerNAVSource(u.Source) || u.Asset.Type != canonical.AssetOracleRaw {
		return false
	}
	key := rwaIssuerNAVKey(u.Source, u.Asset.Code)
	if u.Quote.Type != canonical.AssetFiat || u.Timestamp.After(now) {
		return true
	}
	if prev, ok := into[key]; ok && !u.Timestamp.After(prev.asOf) {
		return true
	}
	into[key] = rwaReference{
		nav:      ratFromScaledInt(u.Price.BigInt(), u.Decimals),
		wire:     trimScaledZeros(scaledDecimalString(u.Price.BigInt(), u.Decimals), 1),
		source:   u.Source,
		feed:     u.Asset.String(),
		asset:    u.Asset,
		asOf:     u.Timestamp,
		currency: u.Quote.Code,
		since:    u.Timestamp,
	}
	return true
}

// RWAIssuerNAVSeriesReader reads the trailing window of the issuer NAV series, so a NAV is aged from when its figure first
// appeared rather than from its newest re-stamp. It is type-asserted off [Options.OracleHistory] (*timescale.Store); a
// reader without it ages a NAV from its newest row's own stamp.
type RWAIssuerNAVSeriesReader interface {
	OracleSeriesWindow(ctx context.Context, keys []timescale.OracleStreamKey) ([]canonical.OracleUpdate, error)
}

// ageIssuerNAV sets each issuer NAV's since from the series' stored rows. A since later than the snapshot row's own stamp
// means a new figure landed between the two reads; the row's stamp is kept, as it is then the honest origin.
func (r *rwaReferences) ageIssuerNAV(ctx context.Context, reader RWAIssuerNAVSeriesReader, now time.Time) error {
	if reader == nil || len(r.issuerNAV) == 0 {
		return nil
	}
	var keys []timescale.OracleStreamKey
	for _, b := range rwa.AllIssuerNAVBindings() {
		keys = append(keys, timescale.OracleStreamKey{Source: b.Source, Asset: "raw:" + b.Symbol, Quote: "fiat:" + b.Currency})
	}
	rows, err := reader.OracleSeriesWindow(ctx, keys)
	if err != nil {
		return err
	}
	bySource := map[string][]canonical.OracleUpdate{}
	for _, u := range rows {
		bySource[u.Source] = append(bySource[u.Source], u)
	}
	for source, rs := range bySource {
		for symbol, since := range external.NAVFigureSince(rs, now) {
			key := rwaIssuerNAVKey(source, symbol)
			if ref, ok := r.issuerNAV[key]; ok && !since.After(ref.asOf) {
				ref.since = since
				r.issuerNAV[key] = ref
			}
		}
	}
	return nil
}

// rwaInstrumentOracleRow admits only instrument feeds (whether a Stellar asset may be answered with one is R-0's question, asked per
// row against the curated binding) from a redistributable oracle (R-C), not an aggregator writing into the same table for divergence.
func rwaInstrumentOracleRow(u canonical.OracleUpdate) bool {
	return u.Asset.Type == canonical.AssetRWA &&
		external.Lookup(u.Source).Class == external.ClassOracle &&
		!external.RedistributionBarred(u.Source) &&
		rwaPinnedFeedSource(u.Asset.Code, u.Source)
}

// rwaPinnedFeedSource reports whether source may publish feed: a bound feed is read from its binding's one source only, so a
// second publisher of the same code can never become the served figure.
func rwaPinnedFeedSource(feed, source string) bool {
	pinned, ok := rwa.FeedSource(feed)
	return !ok || pinned == source
}

// rwaReferenceSnapshotFrom reduces one oracle-stream read to publishable references, using the same trailing-7d rows /v1/oracle/streams
// serves; a feed absent from that window is not an active stream.
func rwaReferenceSnapshotFrom(updates []canonical.OracleUpdate) rwaReferences {
	out := rwaReferences{
		byFeed:    map[string]rwaReference{},
		nonUSD:    map[string]string{},
		fundNAV:   map[string]rwaReference{},
		globalUSD: map[string]rwaReference{},
		issuerNAV: map[string]rwaReference{},
		available: true,
	}
	for _, u := range updates {
		if out.addSideFeed(u) || !rwaInstrumentOracleRow(u) {
			continue
		}
		// The stored feed code verbatim: ParseAsset only admits the exact spelling, so no folding.
		key := u.Asset.Code
		// R-A: dollars, read off the stored row.
		if !isUSDQuote(u.Quote) {
			// Keep only the first so the reason is stable across several non-USD legs.
			if _, seen := out.nonUSD[key]; !seen {
				out.nonUSD[key] = u.Quote.String()
			}
			continue
		}
		ref := rwaReference{
			priceUSD: ratFromScaledInt(u.Price.BigInt(), u.Decimals),
			wire:     scaledDecimalString(u.Price.BigInt(), u.Decimals),
			source:   u.Source,
			feed:     u.Asset.String(),
			asset:    u.Asset,
			asOf:     u.Timestamp,
		}
		// Several oracles may price one instrument: take the most recent, tie-broken on source
		// name so the served figure does not depend on scan order.
		if prev, ok := out.byFeed[key]; ok {
			if prev.asOf.After(ref.asOf) ||
				(prev.asOf.Equal(ref.asOf) && prev.source <= ref.source) {
				continue
			}
		}
		out.byFeed[key] = ref
	}
	// A feed whose USD leg was admitted is not missing a reference; the reason must describe the
	// row that would be served.
	for feed := range out.byFeed {
		delete(out.nonUSD, feed)
	}
	return out
}

// rwaAddFundNAV keeps the newest dollar NAV for one fund ticker, and
// reports whether u was a fund-NAV row at all.
func rwaAddFundNAV(into map[string]rwaReference, u canonical.OracleUpdate) bool {
	if u.Source != tiingo.SourceName || u.Asset.Type != canonical.AssetOracleRaw {
		return false
	}
	if !isUSDQuote(u.Quote) {
		return true
	}
	if prev, ok := into[u.Asset.Code]; ok && !u.Timestamp.After(prev.asOf) {
		return true
	}
	into[u.Asset.Code] = rwaReference{
		priceUSD: ratFromScaledInt(u.Price.BigInt(), u.Decimals),
		wire:     trimScaledZeros(scaledDecimalString(u.Price.BigInt(), u.Decimals), rwaFundNAVDecimalsPublished),
		source:   u.Source,
		feed:     u.Asset.String(),
		asset:    u.Asset,
		asOf:     u.Timestamp,
	}
	return true
}

// trimScaledZeros drops trailing fractional zeros down to minFrac places, never a non-zero digit.
func trimScaledZeros(s string, minFrac int) string {
	dot := strings.IndexByte(s, '.')
	if dot < 0 {
		return s
	}
	end := len(s)
	for end > dot+1+minFrac && s[end-1] == '0' {
		end--
	}
	return s[:end]
}

// isUSDQuote reports whether an oracle row's denominator is the dollar. Exact on the fiat asset,
// never a code comparison: `crypto:USDC` and `fiat:USD` are different denominators.
func isUSDQuote(q canonical.Asset) bool {
	return q.Type == canonical.AssetFiat && q.Code == "USD"
}

// ratFromScaledInt turns a fixed-point oracle value into an exact rational (never a float).
func ratFromScaledInt(value *big.Int, decimals uint8) *big.Rat {
	if value == nil {
		return nil
	}
	r := new(big.Rat).SetInt(value)
	if decimals == 0 {
		return r
	}
	scale := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(decimals)), nil)
	return r.Quo(r, new(big.Rat).SetInt(scale))
}

// rwaReferenceRetryAfter spaces refills while a snapshot is being served past its TTL, so a failing read is not restarted per request.
const rwaReferenceRetryAfter = 5 * time.Second

// cachedRWAReferences returns the reference snapshot, refreshed at most once per TTL behind a single-flight gate. Once a snapshot
// exists nobody waits: an expired one is served while one detached refill runs, and each reference is still aged by its own asOf
// where it is applied. Only a cold cache blocks; a failed cold read is an unavailable snapshot, never an empty one, which would
// tell every row "no oracle publishes your instrument".
func (s *Server) cachedRWAReferences(ctx context.Context) rwaReferences {
	if s.Oracle == nil {
		return rwaReferences{}
	}
	s.rwaRefMu.Lock()
	cached := s.rwaRefCache
	if cached != nil && time.Since(s.rwaRefAt) < rwaReferenceTTL {
		s.rwaRefMu.Unlock()
		return *cached
	}
	flight := s.rwaRefFlight
	if flight == nil && (cached == nil || time.Since(s.rwaRefTried) >= rwaReferenceRetryAfter) {
		flight = make(chan struct{})
		s.rwaRefFlight = flight
		s.rwaRefTried = time.Now()
		//nolint:gosec,contextcheck // G118 / contextcheck: intentional detached fill; one caller's ctx must not abort
		// a fill every other caller shares.
		go s.fillRWAReferences(flight)
	}
	s.rwaRefMu.Unlock()
	if cached != nil {
		return *cached
	}

	select {
	case <-flight:
	case <-ctx.Done():
		return rwaReferences{}
	}
	s.rwaRefMu.Lock()
	defer s.rwaRefMu.Unlock()
	if s.rwaRefCache != nil {
		return *s.rwaRefCache
	}
	return rwaReferences{}
}

// fillRWAReferences runs the oracle-stream read and releases the single-flight gate even on panic (a skipped release would wedge
// /v1/rwa/assets on a channel nobody closes), on its own budget so one caller's disconnect cannot abort a shared fill.
func (s *Server) fillRWAReferences(done chan struct{}) {
	defer close(done)
	defer func() {
		if rec := recover(); rec != nil {
			worker.Report(s.logger, "api-rwa-references-refresh", rec)
		}
		s.rwaRefMu.Lock()
		s.rwaRefFlight = nil
		s.rwaRefMu.Unlock()
	}()

	ctx, cancel := context.WithTimeout(context.Background(), rwaReferenceRefreshTimeout)
	defer cancel()

	var built rwaReferences
	updates, err := s.Oracle.LatestOracleStreams(ctx)
	if err != nil {
		// The last good snapshot keeps serving, so only this counter's alert can tell a frozen reference block from a live one.
		obs.APICacheOpsTotal.WithLabelValues("rwa_references", "oracle_streams", "refresh_error").Inc()
		s.logger.Warn("rwa references: oracle stream read failed", "err", err)
	} else {
		built = rwaReferenceSnapshotFrom(updates)
		// Without the series read a re-stamped frozen figure would read as fresh, so its failure fails the whole snapshot.
		series, _ := s.OracleHistory.(RWAIssuerNAVSeriesReader)
		if err := built.ageIssuerNAV(ctx, series, time.Now()); err != nil {
			obs.APICacheOpsTotal.WithLabelValues("rwa_references", "issuer_nav_series", "refresh_error").Inc()
			s.logger.Warn("rwa references: issuer NAV series read failed", "err", err)
			built = rwaReferences{}
		}
	}

	s.rwaRefMu.Lock()
	if built.available {
		s.rwaRefCache = &built
		s.rwaRefAt = time.Now()
	}
	s.rwaRefMu.Unlock()
}

// ─── per-row application ────────────────────────────────────────────

// rwaApplyReference attaches the oracle reference and premium to one served row, or the reason neither is there. The refusal order is the
// rule order and decides the reported reason: a flagged issuer is answered as flagged first.
func rwaApplyReference(
	a *RWAAsset,
	snap rwaReferences,
	listings map[string]timescale.ListingEntry,
	classicListings assetListing,
	now time.Time,
) {
	// The scam-flag suppression comes first and covers the reference too: /v1/assets withholds this
	// issuer's price, and handing it a real instrument's NAV instead would publish a larger claim.
	if rwaRefuseWithheldIssuer(a) {
		return
	}
	// A contract member is bound on its exact address, never its self-authored symbol. One bound to an oracle feed takes the
	// oracle arm's rules, outage included; any other is answered without the oracle snapshot.
	if a.ContractID != "" {
		if b, bound := rwa.ContractInstrumentFeed(a.ContractID); bound {
			rwaApplyContractOracleReference(a, snap, b, listings[a.ContractID], now)
			return
		}
		if rwaApplyIssuerNAVReference(a, snap, listings[a.ContractID], now) {
			return
		}
		rwaApplyContractReference(a, listings[a.ContractID], now)
		return
	}
	if rwaISINConflict(a.Code, a.Issuer, a.AnchorAsset) {
		rwaRefuseReference(a, RWAPremiumReferenceISINMismatch)
		return
	}

	// R-0: the binding on the exact (code, issuer); a token merely sharing a ticker with a real
	// instrument cannot be handed that instrument's valuation.
	feed, bound := rwa.InstrumentFeed(a.Code, a.Issuer)
	if !bound {
		rwaApplyUnboundReference(a, snap, classicListings, now)
		return
	}
	if ref, ok := rwaBoundOracleReference(a, snap, feed, now); ok {
		rwaAttachOracleReference(a, snap, ref, now)
	}
}

// rwaBoundOracleReference is the bound feed's servable observation, or false with the refusal already recorded on a.
func rwaBoundOracleReference(a *RWAAsset, snap rwaReferences, feed string, now time.Time) (rwaReference, bool) {
	// A read that did not answer knows nothing either way; only an oracle-bound row is refused on
	// it, since the unbound arm falls through to the listing arm.
	if !snap.available {
		rwaRefuseReference(a, RWAPremiumReferenceUnavailable)
		a.ReferenceValuation.unansweredBy = rwaUnansweredOracle
		return rwaReference{}, false
	}
	if rwaRefuseWithheldReference(a, snap.withheldFeed[feed].w) {
		return rwaReference{}, false
	}
	ref, ok := snap.byFeed[feed]
	if !ok {
		if snap.nonUSD[feed] != "" {
			rwaRefuseReference(a, RWAPremiumReferenceNotUSD)
			return rwaReference{}, false
		}
		rwaRefuseReference(a, RWAPremiumNoReference)
		return rwaReference{}, false
	}
	// A snapshot carried forward across a sustained read failure can age past the 7-day window, so
	// the bound is enforced on the OBSERVATION, not the snapshot.
	if now.Sub(ref.asOf) > rwaReferenceMaxAge {
		rwaRefuseReference(a, RWAPremiumReferenceExpired)
		return rwaReference{}, false
	}
	return ref, true
}

// rwaApplyContractOracleReference values an oracle-bound contract member on its feed, behind [rwaContractListingRefusal].
func rwaApplyContractOracleReference(a *RWAAsset, snap rwaReferences, b rwa.ContractFeed, listing timescale.ListingEntry, now time.Time) {
	ref, ok := rwaBoundOracleReference(a, snap, b.Feed, now)
	if !ok {
		return
	}
	if refusal := rwaContractListingRefusal(b, ref.priceUSD, listing, now); refusal != "" {
		rwaRefuseReference(a, refusal)
		return
	}
	rwaAttachOracleReference(a, snap, ref, now)
}

// rwaContractListingRefusal is the one listing check on a contract feed value, shared by /v1/rwa/assets and /v1/rwa/history.
// A usable listing price for the address bounds the value at the served guard's band (a value outside it is a unit slip, a
// gram read as an ounce); a binding whose only check that is refuses its value when no usable listing price exists.
func rwaContractListingRefusal(b rwa.ContractFeed, value *big.Rat, listing timescale.ListingEntry, now time.Time) string {
	price, refusal := rwaListingPrice(listing, "", now)
	if refusal != "" || price == nil {
		if b.ListingCorroborated {
			return RWAPremiumReferenceUncorroborated
		}
		return ""
	}
	if !rwaPremiumWithinReference(value, price) {
		return RWAPremiumReferenceOutsideListingBound
	}
	return ""
}

// rwaAttachOracleReference publishes a servable oracle observation on a, with its valuation and premium.
func rwaAttachOracleReference(a *RWAAsset, snap rwaReferences, ref rwaReference, now time.Time) {
	a.Reference = &RWAReference{
		PriceUSD:   ref.wire,
		Source:     ref.source,
		Credit:     external.Credit(ref.source),
		Feed:       ref.feed,
		Quote:      "fiat:USD",
		AsOf:       WireTime(ref.asOf),
		Stale:      now.Sub(ref.asOf) > rwaReferenceStaleAfter,
		Provenance: RWAReferenceOracleNAV,
	}
	a.Reference.NAVDisagreement = rwaFundNAVDisagrees(a, snap, ref.priceUSD, now) || rwaIssuerNAVDisagrees(a, snap, ref.priceUSD, ref.asOf, now)
	// Only with the reference attached: a supply-valued figure whose feed and vintage were not
	// published would be a dollar total with no traceable source.
	a.ReferenceValuation = rwaReferenceValuationOf(a, ref)

	market := ratFromOptionalString(a.Valuation.PriceUSD)
	switch {
	case market == nil:
		a.Premium = RWAPremium{Status: RWAPremiumNoMarketPrice}
	case a.Valuation.PriceBasis != "":
		// R-D: the price is served but is a declared peg or a hop through another market, so a
		// premium against it is circular.
		a.Premium = RWAPremium{Status: RWAPremiumMarketNotObserved}
	case ref.priceUSD == nil || ref.priceUSD.Sign() <= 0:
		a.Premium = RWAPremium{Status: RWAPremiumReferenceNotPositive}
	case !rwaPremiumWithinReference(market, ref.priceUSD):
		a.Premium = RWAPremium{Status: RWAPremiumMarketOutsideBand}
	default:
		s := rwaPremiumPct(market, ref.priceUSD)
		a.Premium = RWAPremium{Status: RWAPremiumPublished, Pct: &s}
	}
}

// rwaPremiumPct is (market − ref) / ref × 100 at 4 dp, the one rounding /v1/rwa/assets and /v1/rwa/premium share. ref must be
// positive. A value that rounds to zero is "0.0000": FloatString keeps the sign of a tiny negative.
func rwaPremiumPct(market, ref *big.Rat) string {
	pct := new(big.Rat).Sub(market, ref)
	pct.Quo(pct, ref)
	pct.Mul(pct, big.NewRat(100, 1))
	if s := pct.FloatString(4); s != "-0.0000" {
		return s
	}
	return "0.0000"
}

// rwaPremiumWithinReference reports whether a market price may carry a premium against the published value `ref`: it must
// sit inside the served guard's tight [robuststat.GuardRatioBound] around `ref` alone. The one judge for /v1/rwa/assets and
// /v1/rwa/premium; a trailing-market centre would let sustained wash prints refuse a price at the published value.
func rwaPremiumWithinReference(market, ref *big.Rat) bool {
	if market == nil || ref == nil || market.Sign() <= 0 || ref.Sign() <= 0 {
		return false
	}
	lo := new(big.Rat).Quo(ref, robuststat.GuardRatioBound)
	hi := new(big.Rat).Mul(ref, robuststat.GuardRatioBound)
	return market.Cmp(lo) >= 0 && market.Cmp(hi) <= 0
}

// rwaApplyUnboundReference values a row no oracle feed binds: a fund share's own NAV, else the prospectus NAV of a CNAV class
// whose listing row is unusable, else the address-exact listing directory; each refusal names why the oracle arm did not answer.
func rwaApplyUnboundReference(a *RWAAsset, snap rwaReferences, classicListings assetListing, now time.Time) {
	// A token coded XAU is not unbound by oversight: the oracle of that name prices a troy
	// ounce, so report the specific refusal. A fund share's own NAV outranks the listing and
	// prospectus arms; the issuer's own published NAV outranks a vendor's relay of it.
	// The listing row for this exact asset, by the rule /v1/assets uses ([listingEntryIn]): the
	// `CODE-GISSUER` id, then the derived SAC address, since the directory lists each asset under
	// one form only. Never the code alone.
	listing, _, _ := listingEntryIn(classicListings.byAddress, a.AssetID)
	if rwaApplyIssuerNAVReference(a, snap, listing, now) || rwaApplyFundNAVReference(a, snap, now) {
		return
	}
	notFound := RWAPremiumNotBound
	if rwa.OffChainReferenceCode(a.Code) {
		notFound = RWAPremiumNotInstrumentScoped
	}
	// "Nothing prices this row" is a finding only when every read that could have priced it answered.
	unansweredBy := ""
	if _, fundBound := rwaFundNAVTicker(a.Code, a.Issuer); !classicListings.available || (fundBound && !snap.available) {
		notFound = RWAPremiumReferenceUnavailable
		unansweredBy = rwaUnansweredListing
		if fundBound && !snap.available {
			unansweredBy = rwaUnansweredOracle
			if !classicListings.available {
				unansweredBy = rwaUnansweredBoth
			}
		}
	}
	// A CNAV class is valued at its prospectus NAV unless the listing price is a valuation the
	// listing arm would serve; a zero, garbage or expired row must not erase the prospectus figure.
	if _, refusal := rwaListingPrice(listing, notFound, now); refusal != "" {
		if cnav, ok := rwa.ConstantNAV(a.Code, a.Issuer); ok {
			rwaApplyConstantNAVReference(a, cnav, now)
			return
		}
	}
	// No oracle binds this pair, a statement about one source only; the address-exact listing
	// directory that prices the contract arm is read for classic rows too.
	rwaApplyListingReference(a, listing, notFound, now)
	if a.ReferenceValuation.Status == RWAPremiumReferenceUnavailable {
		a.ReferenceValuation.unansweredBy = unansweredBy
	}
}

// rwaApplyContractReference attaches the listing-priced reference to a contract member, or the reason there is none. Nothing binds a
// contract address to an oracle feed, but a listing row names the address and a USD price;
// the figure prices the token, so it carries [RWAReferenceListingPrice] and no premium ([RWAPremiumReferenceNotOracle]).
func rwaApplyContractReference(a *RWAAsset, entry timescale.ListingEntry, now time.Time) {
	rwaApplyListingReference(a, entry, RWAPremiumContractNotBound, now)
}

// rwaApplyListingReference is the body both arms share; `notFound` is the refusal kept when the directory names nothing. The classic arm
// reaches it only when nobody bound the pair:
// an expired, non-USD or non-positive feed is a finding a listing price must not overturn.
func rwaApplyListingReference(a *RWAAsset, entry timescale.ListingEntry, notFound string, now time.Time) {
	price, refusal := rwaListingPrice(entry, notFound, now)
	if refusal != "" {
		rwaRefuseReference(a, refusal)
		return
	}
	a.Reference = &RWAReference{
		PriceUSD: entry.PriceUSD,
		Source:   entry.Source,
		Credit:   external.Credit(entry.Source),
		// The listing platform's own coin id, not a feed id: the field's meaning follows `provenance`.
		Feed:       entry.ListingID,
		Quote:      "fiat:USD",
		AsOf:       WireTime(entry.PricedAt),
		Stale:      now.Sub(entry.PricedAt) > rwaReferenceStaleAfter,
		Provenance: RWAReferenceListingPrice,
	}
	a.ReferenceValuation = rwaReferenceValuationOf(a, rwaReference{priceUSD: price})
	// R-C: the reference is published, the premium is not.
	a.Premium = RWAPremium{Status: RWAPremiumReferenceNotOracle}
}

// rwaListingPrice resolves a listing row to the positive price the listing arm serves, or its
// refusal. The CNAV precedence gate shares it so they cannot disagree on what counts.
func rwaListingPrice(entry timescale.ListingEntry, notFound string, now time.Time) (*big.Rat, string) {
	// An address no listing named keeps the original refusal.
	if entry.PriceUSD == "" {
		return nil, notFound
	}
	price := ratFromOptionalString(&entry.PriceUSD)
	if price == nil || price.Sign() <= 0 {
		// Not a valuation; refused rather than multiplied, as on the oracle path.
		return nil, RWAPremiumReferenceNotPositive
	}
	// The storage reader enforces the price bound in SQL; the age is re-checked here so the
	// documented bound holds however the row arrived.
	if entry.PricedAt.IsZero() || now.Sub(entry.PricedAt) > rwaReferenceMaxAge {
		return nil, RWAPremiumReferenceExpired
	}
	return price, ""
}

// rwaListingReferencesOf indexes the admitted members' listing rows by address, built from the MEMBERSHIP rather than a second listing
// read: the row that priced an asset must be the row that recognised it.
func rwaListingReferencesOf(members []rwaContractMember) map[string]timescale.ListingEntry {
	out := make(map[string]timescale.ListingEntry, len(members))
	for _, m := range members {
		if m.listing.ListingID == "" {
			continue
		}
		out[m.contractID] = m.listing
	}
	return out
}

// rwaRefuseReference records ONE refusal in BOTH places it must appear (premium and reference valuation) so they cannot tell different
// stories; the funnel reads only `reference_valuation.status`.
// rwaApplyConstantNAVReference prices a share class at the NAV its prospectus fixes, dated now because the value is a standing rule (the
// verification date travels in Source). Past ReviewBy the row is `stale: true`: labelled, not withheld.
func rwaApplyConstantNAVReference(a *RWAAsset, b rwa.ConstantNAVBinding, now time.Time) {
	price := ratFromOptionalString(&b.NAVUSD)
	if price == nil || price.Sign() <= 0 {
		rwaRefuseReference(a, RWAPremiumReferenceNotPositive)
		return
	}
	due := b.ReviewDue(now)
	source := b.Regime + "; issuer NAV page " + b.Source + " (read " + b.VerifiedOn + "; review by " + b.ReviewBy + ")"
	if due {
		source = b.Regime + "; issuer NAV page " + b.Source + " (read " + b.VerifiedOn + "; re-verification was due " + b.ReviewBy + " and has not been recorded — the binding is due for re-verification)"
	}
	a.Reference = &RWAReference{
		PriceUSD:   b.NAVUSD,
		Source:     source,
		Feed:       b.ISIN,
		Quote:      "fiat:USD",
		AsOf:       WireTime(now),
		Stale:      due,
		Provenance: RWAReferenceProspectusCNAV,
	}
	a.ReferenceValuation = rwaReferenceValuationOf(a, rwaReference{priceUSD: price})
	a.Premium = RWAPremium{Status: RWAPremiumReferenceNotOracleCNAV}
}

// rwaFundNAVDisagrees reports whether the fund NAV bound to this row's (code, issuer), if fresher
// than [rwaFundNAVMaxAge], disagrees with the oracle value.
func rwaFundNAVDisagrees(a *RWAAsset, snap rwaReferences, oracle *big.Rat, now time.Time) bool {
	ticker, ok := rwaFundNAVTicker(a.Code, a.Issuer)
	if !ok {
		return false
	}
	nav, ok := snap.fundNAV[ticker]
	if !ok || now.Sub(nav.asOf) > rwaFundNAVMaxAge {
		return false
	}
	return rwaNAVDisagrees(oracle, nav.priceUSD)
}

// rwaNAVDisagrees reports whether two values differ by more than [rwaNAVDisagreementTolerance].
func rwaNAVDisagrees(value, nav *big.Rat) bool {
	if value == nil || nav == nil {
		return false
	}
	diff := new(big.Rat).Sub(value, nav)
	return diff.Abs(diff).Cmp(rwaNAVDisagreementTolerance) > 0
}

// rwaApplyFundNAVReference prices a fund-share row at its fund's NAV, reporting whether it decided the row. A bound row with no NAV is
// left undecided for the lower arms; a NAV past [rwaFundNAVMaxAge] is refused.
func rwaApplyFundNAVReference(a *RWAAsset, snap rwaReferences, now time.Time) bool {
	ticker, ok := rwaFundNAVTicker(a.Code, a.Issuer)
	if !ok {
		return false
	}
	if wr, held := snap.withheldNAV[ticker]; held && !external.RedistributionBarred(wr.source) {
		return rwaRefuseWithheldReference(a, wr.w)
	}
	nav, ok := snap.fundNAV[ticker]
	// A barred NAV may still raise the disagreement flag, but its figure never reaches the wire.
	if !ok || external.RedistributionBarred(nav.source) {
		return false
	}
	if now.Sub(nav.asOf) > rwaFundNAVMaxAge {
		rwaRefuseReference(a, RWAPremiumReferenceExpired)
		return true
	}
	published := rwaFundNAVDecimalsPublished
	a.Reference = &RWAReference{
		PriceUSD:          nav.wire,
		Source:            nav.source,
		Credit:            external.Credit(nav.source),
		Feed:              nav.feed,
		Quote:             "fiat:USD",
		AsOf:              WireTime(nav.asOf),
		Stale:             now.Sub(nav.asOf) > rwaReferenceStaleAfter,
		Provenance:        RWAReferenceFundNAV,
		DecimalsPublished: &published,
	}
	a.ReferenceValuation = rwaReferenceValuationOf(a, nav)
	a.Premium = RWAPremium{Status: RWAPremiumReferenceNotOracleFundNAV}
	return true
}

// rwaApplyIssuerNAVReference prices a row at its issuer's published NAV in dollars, reporting whether it decided the row. A
// bound series decides the row whatever its state, so one threshold governs it: no row in the stream is refused
// [RWAPremiumNoReference], one past [rwaIssuerNAVExpired] [RWAPremiumReferenceExpired], one with no current FX rate
// [RWAPremiumReferenceNotUSD] (never converted at an old rate), one outside the served guard's band around a usable listing
// price [RWAPremiumReferenceOutsideListingBound]. Only a withheld source, or an oracle read that did not answer, leaves the
// row to the lower arms.
func rwaApplyIssuerNAVReference(a *RWAAsset, snap rwaReferences, listing timescale.ListingEntry, now time.Time) bool {
	b, ok := rwa.IssuerNAVFor(a.ContractID, a.Code, a.Issuer)
	if !ok || rwaIssuerNAVBarred(b.Source) || !snap.available {
		return false
	}
	key := rwaIssuerNAVKey(b.Source, b.Symbol)
	if wr, held := snap.withheldIssuerNAV[key]; held {
		return rwaRefuseWithheldReference(a, wr.w)
	}
	nav, ok := snap.issuerNAV[key]
	if !ok {
		rwaRefuseReference(a, RWAPremiumNoReference)
		return true
	}
	if rwaIssuerNAVExpired(nav.since, now) {
		rwaRefuseReference(a, RWAPremiumReferenceExpired)
		return true
	}
	usd, fx, ok := snap.issuerNAVUSD(nav, b.Currency, now)
	if !ok {
		rwaRefuseReference(a, RWAPremiumReferenceNotUSD)
		return true
	}
	// The poller bounds each NAV against the series' previous one; this catches the first observation, which has none.
	if price, refusal := rwaListingPrice(listing, "", now); refusal == "" && price != nil && !rwaPremiumWithinReference(usd, price) {
		rwaRefuseReference(a, RWAPremiumReferenceOutsideListingBound)
		return true
	}
	src := &RWAIssuerNAV{Value: nav.wire, Currency: nav.currency, SourceURL: b.NAVURL}
	if fx != nil {
		at := WireTime(fx.asOf)
		src.FXRateUSD, src.FXAsOf = &fx.wire, &at
	}
	a.Reference = &RWAReference{
		PriceUSD:   trimScaledZeros(usd.FloatString(8), 2),
		Source:     b.Source,
		Credit:     external.Credit(b.Source),
		Feed:       nav.feed,
		Quote:      "fiat:USD",
		AsOf:       WireTime(nav.asOf),
		Stale:      rwaIssuerNAVStale(nav.since, now) || b.ReviewDue(now),
		Provenance: RWAReferenceIssuerNAV,
		IssuerNAV:  src,
	}
	// Valued at the exact product, so value_usd = supply × issuer_nav.value × fx_rate_usd recomputes to the cent.
	a.ReferenceValuation = rwaReferenceValuationOf(a, rwaReference{priceUSD: usd})
	a.Premium = RWAPremium{Status: RWAPremiumReferenceNotOracleIssuerNAV}
	return true
}

// issuerNAVUSD converts nav to dollars. ok is false when the row is not in the bound currency, or no FX rate exists, or the
// one found is past [fiatRateStaleAfter]; fx is nil for a dollar NAV.
func (r rwaReferences) issuerNAVUSD(nav rwaReference, bound string, now time.Time) (usd *big.Rat, fx *rwaFXRate, ok bool) {
	if nav.nav == nil || nav.currency != bound {
		return nil, nil, false
	}
	if nav.currency == "USD" {
		return nav.nav, nil, true
	}
	rate, found := r.fxUSD[nav.currency]
	if !found || rate.rate == nil || now.Sub(rate.asOf) > fiatRateStaleAfter {
		return nil, nil, false
	}
	return new(big.Rat).Mul(nav.nav, rate.rate), &rate, true
}

// rwaIssuerNAVMissedDays counts the weekdays strictly between since's UTC day and today's, stopping once past the expiry
// bound: today is excluded because its NAV may not be out yet. stellarindex_issuer_nav_stale computes the same count.
func rwaIssuerNAVMissedDays(since, now time.Time) int {
	day := since.UTC().Truncate(24 * time.Hour)
	today := now.UTC().Truncate(24 * time.Hour)
	missed := 0
	for d := day.AddDate(0, 0, 1); d.Before(today) && missed <= rwaIssuerNAVExpiredAfterMissed; d = d.AddDate(0, 0, 1) {
		if wd := d.Weekday(); wd != time.Saturday && wd != time.Sunday {
			missed++
		}
	}
	return missed
}

// rwaIssuerNAVStale reports a NAV served but labelled stale: a Friday NAV is current through Tuesday (one holiday).
func rwaIssuerNAVStale(since, now time.Time) bool {
	return rwaIssuerNAVMissedDays(since, now) > rwaIssuerNAVStaleAfterMissed
}

// rwaIssuerNAVExpired reports a NAV refused outright: a Friday NAV is served through the next Thursday.
func rwaIssuerNAVExpired(since, now time.Time) bool {
	return rwaIssuerNAVMissedDays(since, now) > rwaIssuerNAVExpiredAfterMissed
}

// rwaIssuerNAVDisagrees reports whether the bound issuer NAV, if servable, differs from the oracle value by more than
// [rwaIssuerNAVDisagreement] of it. A non-dollar NAV is compared only through an FX rate dated within [rwaIssuerNAVFXSkew]
// of the oracle push; otherwise no comparison is made and the flag stays absent.
func rwaIssuerNAVDisagrees(a *RWAAsset, snap rwaReferences, oracle *big.Rat, oracleAsOf, now time.Time) bool {
	b, ok := rwa.IssuerNAVFor(a.ContractID, a.Code, a.Issuer)
	if !ok || oracle == nil || oracle.Sign() <= 0 || rwaIssuerNAVBarred(b.Source) {
		return false
	}
	nav, ok := snap.issuerNAV[rwaIssuerNAVKey(b.Source, b.Symbol)]
	if !ok || rwaIssuerNAVExpired(nav.since, now) {
		return false
	}
	usd, fx, ok := snap.issuerNAVUSD(nav, b.Currency, now)
	if !ok || (fx != nil && (fx.asOf.Sub(oracleAsOf) > rwaIssuerNAVFXSkew || oracleAsOf.Sub(fx.asOf) > rwaIssuerNAVFXSkew)) {
		return false
	}
	diff := new(big.Rat).Sub(usd, oracle)
	diff.Abs(diff).Quo(diff, oracle)
	return diff.Cmp(rwaIssuerNAVDisagreement) > 0
}

// rwaIssuerNAVFX reads the dollar value of each non-USD NAV currency once per build through the judged FX path: a rate an
// exclusion withholds, or none at all, leaves the currency absent, so its rows are refused rather than converted.
func (s *Server) rwaIssuerNAVFX(ctx context.Context, navs map[string]rwaReference) map[string]rwaFXRate {
	out := map[string]rwaFXRate{}
	tried := map[string]bool{}
	for _, n := range navs {
		if n.currency == "USD" || tried[n.currency] || rwaIssuerNAVBarred(n.source) {
			continue
		}
		tried[n.currency] = true
		price, asOf, ok := s.fiatUSDPriceFor(ctx, n.currency)
		if rate := ratFromOptionalString(&price); ok && rate != nil && rate.Sign() > 0 {
			out[n.currency] = rwaFXRate{rate: rate, wire: price, asOf: asOf}
		}
	}
	return out
}

func rwaRefuseReference(a *RWAAsset, status string) {
	a.Premium = RWAPremium{Status: status}
	a.ReferenceValuation = RWAReferenceValuation{Status: status}
}

// rwaISINConflict reports a declared ISIN that contradicts a curated binding; every surface that values a classic member
// on a bound instrument refuses on it.
func rwaISINConflict(code, issuer, anchorAsset string) bool {
	return rwa.ConstantNAVISINConflict(code, issuer, anchorAsset) || rwa.VettedISINConflict(code, issuer, anchorAsset)
}

// rwaReferencesUnanswered reports a row whose reference was refused because a read did not answer: the view is degraded,
// not a finding that the row has no reference.
func rwaReferencesUnanswered(assets []RWAAsset) bool {
	for _, a := range assets {
		if a.ReferenceValuation.Status == RWAPremiumReferenceUnavailable {
			return true
		}
	}
	return false
}

// rwaRefuseWithheldIssuer refuses every reference figure for a row whose issuer is scam-flagged or could not be checked,
// and reports whether it did. Every arm that attaches a reference calls it first.
func rwaRefuseWithheldIssuer(a *RWAAsset) bool {
	switch a.Valuation.Status {
	case RWAValuationIssuerFlagged:
		rwaRefuseReference(a, RWAPremiumIssuerFlagged)
	case RWAValuationIssuerUnchecked:
		rwaRefuseReference(a, RWAPremiumIssuerUnchecked)
	default:
		return false
	}
	return true
}

// rwaReferenceValuationOf values one row's float at the reference price, or states why it cannot. It runs only on a row already carrying
// a published reference, so refusals concern price value and supply, never admissibility ([rwaApplyReference]).
func rwaReferenceValuationOf(a *RWAAsset, ref rwaReference) RWAReferenceValuation {
	// A zero or negative net asset value is bad data, not a valuation of zero; the premium path
	// refuses to divide by it and this path refuses to multiply by it.
	if ref.priceUSD == nil || ref.priceUSD.Sign() <= 0 {
		return RWAReferenceValuation{Status: RWAPremiumReferenceNotPositive}
	}
	if a.CirculatingSupply == nil {
		return RWAReferenceValuation{Status: RWAReferenceValuationNoSupply}
	}
	// A contract row whose scale could not be read carries none: [RWAReferenceValuationDecimalsUnknown].
	if a.Decimals == nil {
		return RWAReferenceValuation{Status: RWAReferenceValuationDecimalsUnknown}
	}
	value := rwaReferenceValueUSD(*a.CirculatingSupply, *a.Decimals, ref.priceUSD)
	if value == "" {
		return RWAReferenceValuation{Status: RWAReferenceValuationNoSupply}
	}
	return RWAReferenceValuation{Status: RWAReferenceValuationPublished, ValueUSD: &value}
}

// rwaReferenceValueUSD = (circulating / 10^decimals) x referencePrice as a 2-dp decimal string, empty on any input that is not a
// valuation. Exact rationals rounded once at the end so the summary total is the exact sum of the per-row strings;
// a negative scale is refused because [big.Int.Exp] answers a negative exponent with 1, publishing raw units as dollars.
func rwaReferenceValueUSD(circRaw string, decimals int, unit *big.Rat) string {
	if unit == nil || decimals < 0 {
		return ""
	}
	circ := ratFromOptionalString(&circRaw)
	// A negative supply is bad data and is refused, not published as a negative valuation.
	if circ == nil || circ.Sign() < 0 {
		return ""
	}
	scale := new(big.Rat).SetInt(new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(decimals)), nil))
	out := new(big.Rat).Quo(circ, scale)
	out.Mul(out, unit)
	return out.FloatString(2)
}

// rwaReferenceCounts totals how much of the set carries an independent valuation and how much is
// comparable, so the headline states the coverage of the comparison.
func rwaReferenceCounts(assets []RWAAsset) (referenced, compared int) {
	for _, a := range assets {
		if a.Reference != nil {
			referenced++
		}
		if a.Premium.Status == RWAPremiumPublished {
			compared++
		}
	}
	return referenced, compared
}
