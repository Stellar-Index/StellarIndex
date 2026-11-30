// Copyright (c) 2026 Stellar Index contributors.
// SPDX-License-Identifier: Apache-2.0

package v1

import (
	"context"
	"errors"
	"math/big"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/canonical"
	"github.com/Stellar-Index/StellarIndex/internal/obs"
	"github.com/Stellar-Index/StellarIndex/internal/pricingguard"
	"github.com/Stellar-Index/StellarIndex/internal/rwa"
	"github.com/Stellar-Index/StellarIndex/internal/sources/external"
	"github.com/Stellar-Index/StellarIndex/internal/storage/clickhouse"
	"github.com/Stellar-Index/StellarIndex/internal/storage/timescale"
	"github.com/Stellar-Index/StellarIndex/internal/supply"
)

// GET /v1/rwa/history: the tokenized-real-world-asset set valued over time, on the reference basis.
//
// It is the reference valuation of /v1/rwa/assets over time, not its market cap (most of the set is
// held to maturity and never trades); per-asset market-cap history is
// /v1/chart?price_type=market_cap.
//
// A member's daily value is issued supply (mints less burns, not exclusion-netted) x the day's closing oracle value. Supply is
// cumulated from `stellar.supply_flows` (keyed on the SAC address, or a contract member's own), not `supply_1d`, which holds no
// RWA issuer. Price comes from `oracle_prices_1d` and is never carried: a silent oracle day drops
// that member (see `assets_valued`). A day with no valued member has no point, since a zero cannot
// say worthless from unseen.
//
// Membership is today's SEP-1 attestations and curated directory, applied to the whole window
// (see `membership_as_of` and `basis`).

// rwaHistoryTTL bounds reuse of one assembled history; it matches [rwaMembershipTTL]. The series is DAILY grain and the reads behind it
// (a ClickHouse flow-log scan, a CAGG scan over every oracle day) are far too heavy per request.
const rwaHistoryTTL = 10 * time.Minute

// rwaHistoryMaxStale bounds how long an assembly whose rebuilds keep failing is served. Its membership (issuer tags, scam flags) was
// judged at build time, so past the bound /v1/rwa/assets uses for the same judgement it is no longer true.
const rwaHistoryMaxStale = rwaAssetsViewMaxStale

// rwaHistoryBudget is the assembly's own deadline over both scan legs, tied to [maxHandlerBudget]: on a cache miss handleRWAHistory
// builds synchronously, so a larger budget never fires and the unavailable-response branch would never run.
const rwaHistoryBudget = maxHandlerBudget

// rwaHistoryMaxPoints caps the points per series (daily grain is a few thousand) so a future
// grain change cannot make the response unbounded.
const rwaHistoryMaxPoints = 4096

// rwaHistoryQuote is the fixed denominator: the admitted reference feeds are USD-denominated
// (R-A in rwa_reference.go), so a quote parameter could only answer "fiat:USD" or an error.
var rwaHistoryQuote = canonical.Asset{Type: canonical.AssetFiat, Code: "USD"}

// ─── wire ───────────────────────────────────────────────────────────

// RWAHistoryView is the payload for GET /v1/rwa/history.
type RWAHistoryView struct {
	// Basis states what was measured, on which basis, and what the
	// figures are not — the same posture the point-in-time summary
	// takes, because a total over time is no less in need of it.
	Basis string `json:"basis"`
	// SupplyBasis names the supply leg, in the vocabulary /v1/assets uses for `supply.basis`.
	SupplyBasis string `json:"supply_basis,omitempty"`
	// Granularity is the bucket width. Always "1d": both legs are daily
	// and a finer grain would interpolate one of them.
	Granularity string `json:"granularity"`
	// Timeframe echoes the requested window token.
	Timeframe string `json:"timeframe"`
	// Quote is the denominator every figure is in.
	Quote string `json:"quote"`
	// Assets and Issuers size the WHOLE RWA set, including members this series cannot value;
	// `points[].assets_unvalued` is counted against Assets so each point states its coverage.
	Assets  int `json:"assets"`
	Issuers int `json:"issuers"`
	// Members is how many of those assets contribute to the series at
	// all — the ones carrying both a curated instrument binding and a
	// readable supply history.
	Members int `json:"members"`
	// MembershipAsOf is when the set was decided (the membership's build,
	// not this series'). Every point in the series is valued against THIS
	// membership, including points that predate an asset's admission. See
	// the file comment.
	MembershipAsOf WireTime `json:"membership_as_of"`
	// Excluded tallies, by reason, the set members left out of the series: a total that silently
	// dropped rows is a smaller claim wearing the same label.
	Excluded []RWAHistoryExcluded `json:"excluded,omitempty"`
	// Sources names the distinct oracles behind the values, sorted. A
	// dollar figure that cannot be traced to a publisher is worse than
	// an absent one.
	Sources []string `json:"sources,omitempty"`
	// Points is the total series, ascending by day. A day no member
	// could be valued on is ABSENT — never a zero and never a repeat of
	// the previous day.
	Points []RWAHistoryPoint `json:"points"`
	// Groups is the same series decomposed, present only when `group_by` asked for one. The group
	// series are NOT guaranteed to sum to `points` on every day, because a member that drops out
	// of one day drops out of both; the per-point counts expose exactly that.
	Groups []RWAHistoryGroup `json:"groups,omitempty"`
	// Truncated reports that a cap bound the series, so it is known to
	// be shorter than the data behind it.
	Truncated bool `json:"truncated,omitempty"`
}

// RWAHistoryPoint is one day of the series.
type RWAHistoryPoint struct {
	// T is the UTC day the bucket opens.
	T WireTime `json:"t"`
	// ValueUSD is the exact sum of the contributing members' values on this day, a 2-dp decimal
	// string (ADR-0003: rational arithmetic, never a float). Group series for the day add up to it.
	ValueUSD string `json:"value_usd"`
	// AssetsValued and AssetsUnvalued split the WHOLE set by whether it
	// contributed to this day's figure. Their sum is `assets`.
	AssetsValued   int `json:"assets_valued"`
	AssetsUnvalued int `json:"assets_unvalued"`
	// LowerBound is true whenever any set member is unvalued on this day, i.e. the figure is below
	// the set's reference-priced value; same claim as `reference_valuation.lower_bound`.
	LowerBound bool `json:"lower_bound"`
}

// RWAHistoryGroup is one decomposition of the total series.
type RWAHistoryGroup struct {
	// Key is the asset_id under group_by=asset and the issuer G-address
	// under group_by=issuer.
	Key string `json:"key"`
	// Label is a human name where one is known — the SEP-1 currency
	// name or the curated directory's attribution. Display text, never
	// identity.
	Label string `json:"label,omitempty"`
	// Code and Issuer carry the classic identity of an asset group.
	Code   string `json:"code,omitempty"`
	Issuer string `json:"issuer,omitempty"`
	// Feed is the ADR-0028 instrument feed (canonical `rwa:` form) an asset group was valued
	// against; Source is the oracle read. Both are absent on an issuer group, which may span several.
	Feed   string `json:"feed,omitempty"`
	Source string `json:"source,omitempty"`
	// Members is how many set members this group's series draws on.
	Members int               `json:"members"`
	Points  []RWAHistoryPoint `json:"points"`
}

// RWAHistoryExcluded is one reason a set member is absent from the series, with how many members it accounts for.
type RWAHistoryExcluded struct {
	Reason string `json:"reason"`
	Assets int    `json:"assets"`
	// Detail says in prose what the reason means and, where it matters,
	// who can move it — the same obligation the assets funnel's `actor`
	// carries.
	Detail string `json:"detail"`
}

// RWAHistoryExcluded reasons. Each names a DIFFERENT absence: a member bound to no feed and one
// with an incompletely seeded flow log are opposite findings one count would blur.
const (
	// RWAHistoryExcludedNotBound — no curated (code, issuer) → feed
	// binding, so nothing may value the member's instrument. The same
	// refusal `premium.status` reports as `not_bound`.
	RWAHistoryExcludedNotBound = "not_bound"
	// RWAHistoryExcludedContract — a contract-issued member with no oracle feed bound to its exact address, so no daily
	// reference series exists for it.
	RWAHistoryExcludedContract = "contract_not_bound"
	// RWAHistoryExcludedDecimalsUnknown — a contract member's on-chain scale could not be read; defaulting it would publish a
	// series wrong by a power of ten. The same refusal `reference_valuation.status` reports.
	RWAHistoryExcludedDecimalsUnknown = RWAReferenceValuationDecimalsUnknown
	// RWAHistoryExcludedIssuerFlagged — the issuer is on the curated scam
	// list or acquired a scam-class directory tag. The point-in-time surface withholds its valuation;
	// a history that kept publishing one would route around that.
	RWAHistoryExcludedIssuerFlagged = "issuer_flagged"
	// RWAHistoryExcludedNoSupplyHistory — the lake holds no flows for
	// the member's Stellar Asset Contract, so no supply level can be
	// reconstructed for any day.
	RWAHistoryExcludedNoSupplyHistory = "no_supply_history"
	// RWAHistoryExcludedSupplyIncomplete: the running total of the member's flows goes NEGATIVE,
	// which is impossible for a real token and means the flows are incompletely seeded in the
	// lake. The same refusal [clickhouse.TokenSupply.Incomplete] makes point-in-time.
	RWAHistoryExcludedSupplyIncomplete = "supply_incomplete"
	// RWAHistoryExcludedNoReferenceHistory — the member is bound to a
	// feed the oracles have never published a USD day bucket for.
	RWAHistoryExcludedNoReferenceHistory = "no_reference_history"
	// RWAHistoryExcludedISINMismatch — the member's declared ISIN contradicts a curated binding, the refusal
	// `premium.status` reports as `reference_isin_mismatch`.
	RWAHistoryExcludedISINMismatch = RWAPremiumReferenceISINMismatch
)

var rwaHistoryExcludedDetail = map[string]string{
	RWAHistoryExcludedNotBound:             "No curated binding ties this exact (code, issuer) to an oracle feed, so nothing may value its instrument. A binding is a reviewed code change, not a runtime match on the asset code — see definition.bound_instruments on /v1/rwa/assets.",
	RWAHistoryExcludedContract:             "A contract-issued member with no oracle feed bound to its exact address (see definition.bound_contract_instruments on /v1/rwa/assets). Its point-in-time reference, an issuer NAV or a listing price, has no daily oracle series this history reads.",
	RWAHistoryExcludedDecimalsUnknown:      "The contract's on-chain decimals could not be read, so its supply cannot be scaled; a defaulted scale would be wrong by a power of ten.",
	RWAPremiumReferenceOutsideListingBound: "The contract's feed value sits outside the served guard's band of the address's own listing price, a unit slip rather than a valuation, so /v1/rwa/assets refuses it and so does this series.",
	RWAPremiumReferenceUncorroborated:      "The contract's feed has no check but the address's own listing price, and no usable listing price exists, so its value is not served unchecked here or on /v1/rwa/assets.",
	RWAPremiumExcludedSourceExcluded:       "Every day the bound oracle published falls under an operator source exclusion on that feed, so no day of this asset is valued until the exclusion is lifted or ends.",
	RWAHistoryExcludedIssuerFlagged:        "Withheld — the issuer is on the curated scam list or carries a scam-class directory flag, so no valuation is published for it anywhere on this site, past or present.",
	RWAHistoryExcludedISINMismatch:         "The ISIN this asset declares contradicts a curated binding: either this pair is bound to another instrument, or that ISIN is bound to another pair. No instrument's value is published for it until the binding is re-verified.",
	RWAHistoryExcludedNoSupplyHistory:      "The lake holds no mint/burn record for this asset's Stellar Asset Contract, so no supply level can be reconstructed for any day. An operator can move this by seeding the contract's flows.",
	RWAHistoryExcludedSupplyIncomplete:     "The running total of this asset's recorded flows goes negative, which no real token can do. Its flow log is incompletely seeded in the lake, and a series built on it would understate the supply by an unknown amount. An operator can move this by re-seeding the contract.",
	RWAHistoryExcludedNoReferenceHistory:   "The oracles have published no dollar-denominated day bucket for this asset's bound instrument, so there is no value to multiply the supply by.",
	RWAPremiumExcludedNoOverlap:            "The oracles published day buckets for this asset's bound instrument and the lake holds its supply flows, but on none of those priced days was any supply outstanding: it was first minted after the latest closed priced day, or its supply was zero on every one. It enters the series on the first priced day it has supply.",
}

// rwaHistoryBasis is the prose on every response: what the number is, what it is not, and the two structural caveats a reader cannot
// recover from the figures.
const rwaHistoryBasis = "Total issued supply per the lake's mint/burn record, times the day's closing value published by an independent oracle for the real-world instrument each token declares it anchors to. It is NOT a market capitalisation: nobody was observed paying it, and the price and liquidity gates behind the market-cap column cannot check it. The supply is every unit minted and not burned: it is NOT net of balances the issuer or a locked account holds, so it can sit above the circulating figure /v1/rwa/assets values the same asset on. Membership is today's set applied backwards — an asset that qualifies now is valued back to its first mint. A day on which no member could be valued is absent from the series rather than plotted as zero."

const rwaHistoryBasisUnavailable = "No series is published: membership could not be established, or neither the supply-flow log nor the oracle day buckets answered. An empty chart would be a claim about the sector that the reads did not earn."

// ─── readers ────────────────────────────────────────────────────────

// RWAOracleHistoryReader reads daily oracle buckets for the price leg of GET /v1/rwa/history; nil disables the endpoint (503) because a series missing its price leg is no series.
type RWAOracleHistoryReader interface {
	DailyOraclePrices(ctx context.Context, assets []canonical.Asset, quote canonical.Asset, from, to time.Time) ([]timescale.OracleDayPoint, error)
}

// rwaSupplyFlowHistoryReader is the narrow bulk capability the supply leg needs, type-asserted off [Server.tokenSupply] (the
// [classicLakeSupplyReader] idiom) so existing [TokenSupplyReader] stubs keep compiling and opt out.
type rwaSupplyFlowHistoryReader interface {
	DailySupplyFlowsForContracts(ctx context.Context, contractIDs []string) ([]clickhouse.SupplyFlowDay, error)
}

// ─── assembled history ──────────────────────────────────────────────

// rwaHistoryDay is one member's value on one day.
type rwaHistoryDay struct {
	day time.Time
	// valueUSD is the exact 2-dp decimal string, built by the SAME
	// helper the point-in-time reference valuation uses so the two
	// surfaces cannot drift into two roundings of one quantity.
	valueUSD string
}

// rwaHistoryMember is one constituent's assembled series.
type rwaHistoryMember struct {
	assetID string
	code    string
	issuer  string
	label   string
	// issuerLabel is the group label an issuer decomposition uses.
	issuerLabel string
	feed        string
	source      string
	days        []rwaHistoryDay
}

// issuerKey groups a classic member under its issuer and a contract member under its own address.
func (m rwaHistoryMember) issuerKey() string {
	if m.issuer == "" {
		return m.assetID
	}
	return m.issuer
}

// rwaValueHistory is one assembly: every constituent's series, plus the
// account of who was left out.
type rwaValueHistory struct {
	available bool
	// setAssets and setIssuers size the whole RWA set the series is a
	// subset of.
	setAssets  int
	setIssuers int
	// setByIssuer sizes each issuer's part of the set, excluded members included: the denominator of an issuer group.
	setByIssuer map[string]int
	// setIncomplete: a cap or a failed read left members out of the set, so setAssets undercounts it.
	setIncomplete bool
	members       []rwaHistoryMember
	excluded      map[string]int
	sources       []string
	builtAt       time.Time
	membership    rwaSeriesMembership
	// stale marks a cached assembly served as a last-good copy per [swrServedStale]; builtAt is then its real age.
	stale bool
	// refreshFailed is set on the cached copy when a rebuild since it failed; a successful build replaces the copy.
	refreshFailed bool
}

// rwaSeriesMembership is the membership a series was assembled against, so the series states when that set was decided and
// inherits its stale/failed-rebuild state rather than claiming the freshness of its own build.
type rwaSeriesMembership struct {
	at    time.Time
	flags Flags
	// filledAt is the set's own fill time, zero when there was none; a served series re-judges the set by it.
	filledAt time.Time
}

func rwaSeriesMembershipOf(m rwaMembership, built time.Time) rwaSeriesMembership {
	at := m.builtAt
	if at.IsZero() {
		at = built
	}
	return rwaSeriesMembership{at: at, flags: m.serveFlags(), filledAt: m.builtAt}
}

// judgeSeriesMembership flags a cached series whose membership set has since failed its own verdict; its flags were taken
// once, at the series build.
func (s *Server) judgeSeriesMembership(sm rwaSeriesMembership) rwaSeriesMembership {
	if s.rwaMembershipLapsed(sm.filledAt) {
		sm.flags.Stale, sm.flags.Degraded = true, true
	}
	return sm
}

// envelopeFlags joins the series cache's own staleness with the membership's.
func (sm rwaSeriesMembership) envelopeFlags(stale bool) Flags {
	return Flags{Stale: stale || sm.flags.Stale, Degraded: stale || sm.flags.Degraded}
}

// ─── handler ────────────────────────────────────────────────────────

// rwaHistoryTimeframes is the chart window vocabulary minus the sub-daily tokens: `1h` and `24h` are refused, since a daily series cannot
// answer an intraday question and a two-point chart would look like an answer.
var rwaHistoryTimeframes = map[string]time.Duration{
	"1w":  7 * 24 * time.Hour,
	"1mo": 30 * 24 * time.Hour,
	"1y":  365 * 24 * time.Hour,
	"all": 0,
}

// handleRWAHistory serves GET /v1/rwa/history.
func (s *Server) handleRWAHistory(w http.ResponseWriter, r *http.Request) {
	tf, groupBy, ok := parseRWAHistoryParams(w, r)
	if !ok {
		return
	}
	view := RWAHistoryView{
		Basis:       rwaHistoryBasis,
		SupplyBasis: string(supply.BasisClassicLakeFlows),
		Granularity: "1d",
		Timeframe:   tf,
		Quote:       rwaHistoryQuote.String(),
		Points:      []RWAHistoryPoint{},
	}
	if s.AssetsReader == nil || s.OracleHistory == nil {
		writeRWASeriesUnavailable(w, r, rwaHistoryBasisUnavailable)
		return
	}

	hist := s.cachedRWAValueHistory(r.Context())
	if !hist.available {
		w.Header().Set("Retry-After", rwaSeriesRetryAfter)
		writeRWASeriesUnavailable(w, r, rwaHistoryBasisUnavailable)
		return
	}

	from := rwaHistoryWindowStart(tf, hist.builtAt)
	view.Assets = hist.setAssets
	view.Issuers = hist.setIssuers
	view.Members = len(hist.members)
	view.MembershipAsOf = WireTime(hist.membership.at)
	view.Excluded = rwaHistoryExcludedRows(hist.excluded)
	view.Sources = hist.sources
	view.Points, view.Truncated = hist.totalPoints(from)
	view.Groups = rwaHistoryGroups(hist, groupBy, from)
	writeEnvelope(w, Envelope{Data: view, AsOf: WireTime(hist.builtAt), Flags: hist.membership.envelopeFlags(hist.stale)})
}

// writeRWASeriesUnavailable answers an RWA series with no assembly. A problem, not an envelope: a 200 would need zeros no read produced
// and would keep the route's public CDN band (writeProblem sets no-store).
func writeRWASeriesUnavailable(w http.ResponseWriter, r *http.Request, detail string) {
	writeProblem(w, r,
		"https://api.stellarindex.io/errors/rwa-series-unavailable",
		"Series unavailable", http.StatusServiceUnavailable, detail)
}

// rwaSeriesRetryAfter is sent when an assembly failed; failures are not cached so every request retries the heavy build. 30s is the
// dependency-outage figure writeCacheUnavailableProblem uses.
const rwaSeriesRetryAfter = "30"

// parseRWAHistoryParams validates `timeframe` and `group_by`. ok=false
// after writing a problem response on any parse error.
func parseRWAHistoryParams(w http.ResponseWriter, r *http.Request) (string, string, bool) {
	tf := r.URL.Query().Get("timeframe")
	if tf == "" {
		tf = "1y"
	}
	if _, known := rwaHistoryTimeframes[tf]; !known {
		writeProblem(w, r,
			"https://api.stellarindex.io/errors/invalid-timeframe",
			"Invalid timeframe", http.StatusBadRequest,
			"the real-world-asset value series is daily; timeframe must be one of: 1w, 1mo, 1y, all (got "+tf+")")
		return "", "", false
	}
	groupBy := r.URL.Query().Get("group_by")
	if groupBy == "" {
		groupBy = "none"
	}
	switch groupBy {
	case "none", "asset", "issuer":
	default:
		writeProblem(w, r,
			"https://api.stellarindex.io/errors/invalid-group-by",
			"Invalid group_by", http.StatusBadRequest,
			"group_by must be one of: none, asset, issuer (got "+groupBy+")")
		return "", "", false
	}
	return tf, groupBy, true
}

// rwaHistoryWindowStart is the inclusive first day of the requested
// window, or the zero time for `all`.
func rwaHistoryWindowStart(tf string, now time.Time) time.Time {
	d := rwaHistoryTimeframes[tf]
	if d == 0 {
		return time.Time{}
	}
	return now.UTC().Add(-d).Truncate(24 * time.Hour)
}

// ─── total + groups ─────────────────────────────────────────────────

// rwaHistoryTotal merges the constituents into the set series: every day any member could be valued becomes a point, a day none could is
// ABSENT.
// The unvalued count is taken against `setAssets` (the WHOLE set, not the contributing subset), so a point states its coverage of the
// sector.
func rwaHistoryTotal(members []rwaHistoryMember, setAssets int, from time.Time) ([]RWAHistoryPoint, bool) {
	type acc struct {
		sum    *big.Rat
		valued int
	}
	byDay := map[time.Time]*acc{}
	for i := range members {
		for _, d := range members[i].days {
			if !from.IsZero() && d.day.Before(from) {
				continue
			}
			v, ok := new(big.Rat).SetString(d.valueUSD)
			if !ok {
				continue
			}
			a := byDay[d.day]
			if a == nil {
				a = &acc{sum: new(big.Rat)}
				byDay[d.day] = a
			}
			a.sum.Add(a.sum, v)
			a.valued++
		}
	}
	days := make([]time.Time, 0, len(byDay))
	for d := range byDay {
		days = append(days, d)
	}
	sort.Slice(days, func(i, j int) bool { return days[i].Before(days[j]) })

	truncated := false
	if len(days) > rwaHistoryMaxPoints {
		days = days[len(days)-rwaHistoryMaxPoints:]
		truncated = true
	}
	out := make([]RWAHistoryPoint, 0, len(days))
	for _, d := range days {
		a := byDay[d]
		unvalued := setAssets - a.valued
		if unvalued < 0 {
			unvalued = 0
		}
		out = append(out, RWAHistoryPoint{
			T:              WireTime(d),
			ValueUSD:       a.sum.FloatString(2),
			AssetsValued:   a.valued,
			AssetsUnvalued: unvalued,
			LowerBound:     unvalued > 0,
		})
	}
	return out, truncated
}

// rwaHistoryGroups decomposes the series, or returns nil when none was
// asked for.
func rwaHistoryGroups(hist rwaValueHistory, groupBy string, from time.Time) []RWAHistoryGroup {
	switch groupBy {
	case "asset":
		return rwaHistoryAssetGroups(hist, from)
	case "issuer":
		return rwaHistoryIssuerGroups(hist, from)
	default:
		return nil
	}
}

// totalPoints is the whole-set series. A set that lost members to a cap or a failed read makes every point a lower bound:
// those members are in no count, so assets_unvalued cannot show them.
func (h rwaValueHistory) totalPoints(from time.Time) ([]RWAHistoryPoint, bool) {
	pts, truncated := rwaHistoryTotal(h.members, h.setAssets, from)
	for i := range pts {
		pts[i].LowerBound = pts[i].LowerBound || h.setIncomplete
	}
	return pts, truncated
}

func rwaHistoryAssetGroups(hist rwaValueHistory, from time.Time) []RWAHistoryGroup {
	out := make([]RWAHistoryGroup, 0, len(hist.members))
	for i := range hist.members {
		m := &hist.members[i]
		pts, _ := rwaHistoryTotal(hist.members[i:i+1], 1, from)
		if len(pts) == 0 {
			continue
		}
		out = append(out, RWAHistoryGroup{
			Key:     m.assetID,
			Label:   m.label,
			Code:    m.code,
			Issuer:  m.issuer,
			Feed:    "rwa:" + m.feed,
			Source:  m.source,
			Members: 1,
			Points:  pts,
		})
	}
	rwaHistorySortGroups(out)
	return out
}

func rwaHistoryIssuerGroups(hist rwaValueHistory, from time.Time) []RWAHistoryGroup {
	byIssuer := map[string][]rwaHistoryMember{}
	label := map[string]string{}
	for _, m := range hist.members {
		key := m.issuerKey()
		byIssuer[key] = append(byIssuer[key], m)
		if label[key] == "" {
			label[key] = m.issuerLabel
		}
	}
	out := make([]RWAHistoryGroup, 0, len(byIssuer))
	for key, ms := range byIssuer {
		// Counted against every set member the issuer has, so a group missing an excluded member reads as a lower bound.
		pts, _ := rwaHistoryTotal(ms, max(hist.setByIssuer[key], len(ms)), from)
		if len(pts) == 0 {
			continue
		}
		out = append(out, RWAHistoryGroup{
			Key:     key,
			Label:   label[key],
			Issuer:  ms[0].issuer,
			Members: len(ms),
			Points:  pts,
		})
	}
	rwaHistorySortGroups(out)
	return out
}

// rwaHistorySortGroups orders by the group's LAST value descending (largest constituent leads), then by key, so order does not depend on
// map iteration.
func rwaHistorySortGroups(g []RWAHistoryGroup) {
	last := func(x RWAHistoryGroup) *big.Rat {
		if len(x.Points) == 0 {
			return new(big.Rat)
		}
		v, ok := new(big.Rat).SetString(x.Points[len(x.Points)-1].ValueUSD)
		if !ok {
			return new(big.Rat)
		}
		return v
	}
	sort.Slice(g, func(i, j int) bool {
		li, lj := last(g[i]), last(g[j])
		if c := li.Cmp(lj); c != 0 {
			return c > 0
		}
		return g[i].Key < g[j].Key
	})
}

func rwaHistoryExcludedRows(tally map[string]int) []RWAHistoryExcluded {
	if len(tally) == 0 {
		return nil
	}
	out := make([]RWAHistoryExcluded, 0, len(tally))
	for reason, n := range tally {
		if n == 0 {
			continue
		}
		out = append(out, RWAHistoryExcluded{
			Reason: reason,
			Assets: n,
			Detail: rwaHistoryExcludedDetail[reason],
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Assets != out[j].Assets {
			return out[i].Assets > out[j].Assets
		}
		return out[i].Reason < out[j].Reason
	})
	return out
}

// ─── assembly ───────────────────────────────────────────────────────

// cachedRWAValueHistory returns the assembled history, rebuilt at most once per TTL window behind a single-flight gate (both legs are
// scans). On a failed assembly the last good history is served, else an UNAVAILABLE one:
// an empty series would say the sector has never been worth anything, a finding a read that did not answer may not make.
func (s *Server) cachedRWAValueHistory(ctx context.Context) rwaValueHistory {
	h := s.awaitRWAValueHistory(ctx, false)
	h.membership = s.judgeSeriesMembership(h.membership)
	return h
}

// refreshRWAValueHistory rebuilds whatever the cache's age: a prewarm served a hit would refresh nothing, and a reader would
// wait on the build once per TTL.
func (s *Server) refreshRWAValueHistory(ctx context.Context) {
	s.awaitRWAValueHistory(ctx, true)
}

func (s *Server) awaitRWAValueHistory(ctx context.Context, force bool) rwaValueHistory {
	s.rwaHistMu.Lock()
	if !force && s.rwaHistCache != nil && time.Since(s.rwaHistAt) < rwaHistoryTTL {
		h := *s.rwaHistCache
		s.rwaHistMu.Unlock()
		return h
	}
	ch := s.rwaHistFlight
	if ch == nil {
		ch = make(chan struct{})
		s.rwaHistFlight = ch
		//nolint:gosec,contextcheck // G118 / contextcheck: intentional
		// detached build — see runDetachedFill.
		go runDetachedFill(s.logger, "api-rwa-history-build", rwaHistoryBudget, ch,
			func(ctx context.Context) (rwaValueHistory, error) { return s.buildRWAValueHistory(ctx), nil }, //nolint:unparam // runDetachedFill's signature; failure is .available
			s.settleRWAValueHistory)
	}
	s.rwaHistMu.Unlock()
	select {
	case <-ch:
	case <-ctx.Done():
	}
	return s.lastRWAValueHistory()
}

// settleRWAValueHistory caches a build that answered and releases the flight.
func (s *Server) settleRWAValueHistory(built rwaValueHistory, err error) {
	s.rwaHistMu.Lock()
	defer s.rwaHistMu.Unlock()
	if err == nil && built.available {
		s.rwaHistCache = &built
		s.rwaHistAt = time.Now()
	} else {
		// The last good series keeps serving under flags.stale until rwaHistoryMaxStale, so this counter is the only signal
		// stellarindex_api_cache_refresh_failing sees.
		obs.APICacheOpsTotal.WithLabelValues("rwa_history", "build", "refresh_error").Inc()
		if s.rwaHistCache != nil {
			s.rwaHistCache.refreshFailed = true
		}
	}
	s.rwaHistFlight = nil
}

// lastRWAValueHistory returns the cached assembly, stale per [swrServedStale], or an unavailable one when no build has ever
// succeeded or the last one is past rwaHistoryMaxStale.
func (s *Server) lastRWAValueHistory() rwaValueHistory {
	s.rwaHistMu.Lock()
	defer s.rwaHistMu.Unlock()
	if s.rwaHistCache == nil || time.Since(s.rwaHistAt) > rwaHistoryMaxStale {
		return rwaValueHistory{}
	}
	h := *s.rwaHistCache
	h.stale = swrServedStale(s.rwaHistAt, rwaHistoryTTL, rwaHistoryBudget, h.refreshFailed)
	return h
}

// rwaHistorySetOf sizes the set a history is a subset of, straight from the membership.
func rwaHistorySetOf(m rwaMembership, now time.Time) rwaValueHistory {
	out := rwaValueHistory{
		setAssets: len(m.members) + len(m.contracts),
		// The set is counted from the membership, so only its own caps and failed reads can leave a member out.
		setIncomplete: rwaTruncationOf(m, rwaCatalogueJoin{}).any(),
		setIssuers:    rwaHistoryIssuerCount(m),
		excluded:      map[string]int{},
		builtAt:       now,
		membership:    rwaSeriesMembershipOf(m, now),
	}
	out.setByIssuer = make(map[string]int, out.setIssuers)
	for _, mem := range m.members {
		out.setByIssuer[mem.issuer]++
	}
	// A contract counts as its own issuer, as rwaIssuerCount counts it.
	for _, c := range m.contracts {
		out.setByIssuer[c.contractID]++
	}
	return out
}

// buildRWAValueHistory assembles one history: today's membership, the members' supply levels reconstructed from the flow log, and the day
// buckets the oracles published for their bound instruments.
func (s *Server) buildRWAValueHistory(ctx context.Context) rwaValueHistory {
	ctx, cancel := context.WithTimeout(ctx, rwaHistoryBudget)
	defer cancel()

	m := s.cachedRWAMembership(ctx)
	// Unavailable means NEITHER arm answered, as in handleRWAAssets. One arm reporting a set
	// while the other failed is a partial measurement shown in the excluded tally; refusing the
	// whole series would publish less than we know.
	if !m.available && !m.contractCensus.available &&
		len(m.members) == 0 && len(m.contracts) == 0 {
		return rwaValueHistory{}
	}
	out := rwaHistorySetOf(m, time.Now().UTC())
	m, ok := s.rwaSeriesMembers(ctx, m)
	if !ok {
		return rwaValueHistory{}
	}

	cands := rwaHistoryCandidates(m, out.excluded)
	if len(cands) == 0 {
		// Nothing to value, but the membership read DID answer — so the
		// account of who was excluded is itself the finding, and it is
		// worth caching and serving.
		out.available = true
		return out
	}

	// A contract member one read could not settle is tallied and the set marked incomplete; the rest are still valued.
	cands, scaleCut := s.rwaHistoryContractScales(ctx, cands, out.excluded)
	cands, supplyCut := s.rwaHistoryContractSupply(ctx, cands, out.excluded)
	out.setIncomplete = out.setIncomplete || scaleCut || supplyCut
	supply, ok := s.rwaHistorySupplyLevels(ctx, cands, out.excluded)
	if !ok {
		return rwaValueHistory{}
	}
	prices, ok := s.rwaHistoryPrices(ctx, cands)
	if !ok {
		return rwaValueHistory{}
	}
	excludedDay, ok := s.rwaHistoryExclusionJudge(ctx)
	if !ok {
		return rwaValueHistory{}
	}
	live := s.cachedRWAReferences(ctx)

	for _, c := range cands {
		levels, hasSupply := supply[c.sac]
		if !hasSupply {
			continue // already tallied by rwaHistorySupplyLevels
		}
		series := prices[c.feed]
		priced, refusal := rwaHistoryPricedDays(c, series, live, excludedDay)
		if refusal != "" {
			out.excluded[refusal]++
			continue
		}
		days := rwaHistoryMemberDays(levels, priced, c.decimals)
		if len(days) == 0 {
			// Both legs were read; no priced day held any supply. That is not an oracle gap.
			out.excluded[RWAPremiumExcludedNoOverlap]++
			continue
		}
		out.members = append(out.members, rwaHistoryMember{
			assetID:     c.assetID,
			code:        c.code,
			issuer:      c.issuer,
			label:       c.label,
			issuerLabel: c.issuerLabel,
			feed:        c.feed,
			source:      series.source,
			days:        days,
		})
	}
	out.sources = rwaHistorySources(out.members)
	out.available = true
	return out
}

// rwaHistoryPricedDays is the member's day closes the series may use, or the refusal that keeps it out: no reference history,
// a contract's listing check as /v1/rwa/assets applies it, or every day under an operator exclusion.
func rwaHistoryPricedDays(
	c rwaHistoryCandidate, series *rwaFeedSeries, live rwaReferences, excluded func(feed, source string, day time.Time) bool,
) (map[time.Time]*big.Rat, string) {
	if series == nil {
		return nil, RWAHistoryExcludedNoReferenceHistory
	}
	if c.contract {
		if refusal := rwaContractListingRefusal(c.binding, rwaHistoryCheckValue(live, c.feed, series), c.listing, time.Now()); refusal != "" {
			return nil, refusal
		}
	}
	priced := rwaHistoryUnexcludedDays(series, c.feed, excluded)
	if len(priced) == 0 {
		return nil, RWAPremiumExcludedSourceExcluded
	}
	return priced, ""
}

// rwaHistoryCheckValue is the feed value a contract's listing check compares: the live observation /v1/rwa/assets compares
// when the snapshot holds one, else the series' latest close.
func rwaHistoryCheckValue(live rwaReferences, feed string, series *rwaFeedSeries) *big.Rat {
	if ref, ok := live.byFeed[feed]; ok && ref.priceUSD != nil {
		return ref.priceUSD
	}
	var last time.Time
	var value *big.Rat
	for d, v := range series.days {
		if d.After(last) {
			last, value = d, v
		}
	}
	return value
}

// rwaHistoryExclusionJudge reports whether an operator source exclusion covers a feed's day from its source, the per-day
// judgement /v1/rwa/premium makes. ok=false when the exclusion set could not be read: an unread set clears nothing.
func (s *Server) rwaHistoryExclusionJudge(ctx context.Context) (func(feed, source string, day time.Time) bool, bool) {
	set, judge, unread := s.exclusionSnapshot(ctx)
	if unread != pricingguard.NotWithheld {
		s.logger.Warn("rwa history: source exclusions unreadable", "withholding", unread)
		return nil, false
	}
	return func(feed, source string, day time.Time) bool {
		pair := canonical.Pair{Base: canonical.Asset{Type: canonical.AssetRWA, Code: feed}, Quote: rwaHistoryQuote}
		return judge && judgeBucket(ctx, set, []canonical.Pair{pair}, []string{source}, day, day.Add(24*time.Hour)) != pricingguard.NotWithheld
	}, true
}

// rwaHistoryUnexcludedDays is the series' days no exclusion covers; an excluded day is a gap, as a silent one is.
func rwaHistoryUnexcludedDays(series *rwaFeedSeries, feed string, excluded func(feed, source string, day time.Time) bool) map[time.Time]*big.Rat {
	out := make(map[time.Time]*big.Rat, len(series.days))
	for d, v := range series.days {
		if !excluded(feed, series.source, d) {
			out[d] = v
		}
	}
	return out
}

// rwaSeriesMembers is m with its members as /v1/rwa/assets judges them at this build: each classic code is the on-chain
// spelling the catalogue join matches (the declared one when nothing matched), and the directory tags of every classic
// issuer and contract address are re-read in one batch, since a tag added after the membership was built must withhold the
// series too. ok=false when a read failed, as the listing withholds what it could not check.
func (s *Server) rwaSeriesMembers(ctx context.Context, m rwaMembership) (rwaMembership, bool) {
	if len(m.members) == 0 && len(m.contracts) == 0 {
		return m, true
	}
	m.members = slices.Clone(m.members)
	m.contracts = slices.Clone(m.contracts)
	if len(m.members) > 0 && !s.rwaResolveMemberCodes(ctx, m.members) {
		return m, false
	}
	if s.Directory == nil {
		return m, true
	}
	addrs := rwaMemberIssuers(m)
	for _, c := range m.contracts {
		addrs = append(addrs, c.contractID)
	}
	found, err := s.Directory.DirectoryEntriesByAddresses(ctx, addrs)
	if err != nil {
		s.logger.Warn("rwa series: issuer directory read failed", "err", err)
		return m, false
	}
	for i := range m.members {
		m.members[i].dirTags = found[m.members[i].issuer].Tags
	}
	for i := range m.contracts {
		m.contracts[i].dirTags = found[m.contracts[i].contractID].Tags
	}
	return m, true
}

// rwaResolveMemberCodes rewrites each member's code to the listing row [Server.rwaIssuerMemberRows] resolves it to, one
// issuer page each: the binding, the SAC and the market leg are case-sensitive, so the declared spelling would miss them.
func (s *Server) rwaResolveMemberCodes(ctx context.Context, members []rwaMember) bool {
	if s.AssetsReader == nil {
		return true
	}
	codesByIssuer := make(map[string][]string, len(members))
	for _, mem := range members {
		codesByIssuer[mem.issuer] = append(codesByIssuer[mem.issuer], strings.TrimSpace(mem.code))
	}
	onChain := make(map[string]string, len(members))
	for issuer, codes := range codesByIssuer {
		got, err := s.rwaIssuerMemberRows(ctx, issuer, codes)
		if err != nil {
			s.logger.Warn("rwa series: member listing read failed", "issuer", issuer, "err", err)
			return false
		}
		for i, declared := range got.memberCodes {
			onChain[rwaKey(declared, issuer)] = got.keep[i].Code
		}
	}
	for i := range members {
		if code, ok := onChain[rwaKey(members[i].code, members[i].issuer)]; ok {
			members[i].code = code
		}
	}
	return true
}

func rwaHistoryIssuerCount(m rwaMembership) int {
	seen := map[string]struct{}{}
	for _, mem := range m.members {
		seen[mem.issuer] = struct{}{}
	}
	return rwaIssuerCount(len(seen), len(m.contracts))
}

// rwaHistoryCandidate is one member that cleared every gate a value
// series can check BEFORE either leg is read.
type rwaHistoryCandidate struct {
	assetID     string
	code        string
	issuer      string
	label       string
	issuerLabel string
	feed        string
	sac         string
	decimals    int
	// contract, binding and listing are set on a contract member: its feed binding and the listing row that admitted it.
	contract bool
	binding  rwa.ContractFeed
	listing  timescale.ListingEntry
}

// rwaHistoryCandidates applies the gates that need no read: scam-flag suppression, the curated (code, issuer) to feed binding, and a
// deterministic SAC address to key the flow log. Every refusal is tallied, not dropped.
func rwaHistoryCandidates(m rwaMembership, excluded map[string]int) []rwaHistoryCandidate {
	out := make([]rwaHistoryCandidate, 0, len(m.members))
	for _, mem := range m.members {
		feed, refusal := rwaClassicMemberFeed(mem)
		if refusal != "" {
			excluded[refusal]++
			continue
		}
		asset := canonical.Asset{Type: canonical.AssetClassic, Code: mem.code, Issuer: mem.issuer}
		sac, err := asset.SacContractID()
		if err != nil {
			excluded[RWAHistoryExcludedNoSupplyHistory]++
			continue
		}
		out = append(out, rwaHistoryCandidate{
			assetID:     asset.String(),
			code:        mem.code,
			issuer:      mem.issuer,
			label:       rwaHistoryLabel(mem.name, mem.code),
			issuerLabel: rwaHistoryLabel(mem.dirName, mem.homeDomain),
			feed:        feed,
			sac:         sac,
			// decimals-7: a classic asset is 7 by protocol.
			decimals: 7,
		})
	}
	for _, c := range m.contracts {
		b, refusal := rwaContractMemberFeed(c)
		if refusal != "" {
			excluded[refusal]++
			continue
		}
		out = append(out, rwaHistoryCandidate{
			assetID:     c.contractID,
			code:        c.symbol,
			label:       rwaHistoryLabel(c.symbol, c.contractID),
			issuerLabel: rwaHistoryLabel(c.dirName, c.dirDomain),
			feed:        b.Feed,
			// The flow log keys a SEP-41 token on its own address.
			sac:      c.contractID,
			decimals: rwaHistoryDecimalsUnread,
			contract: true,
			binding:  b,
			listing:  c.listing,
		})
	}
	return out
}

// rwaHistoryDecimalsUnread marks a contract candidate whose scale is read by [Server.rwaHistoryContractScales].
const rwaHistoryDecimalsUnread = -1

// rwaContractMemberFeed is [rwaClassicMemberFeed] for a contract member: a scam-tagged or curated-scam address first, then
// the feed bound to its exact address, never its self-authored symbol.
func rwaContractMemberFeed(c rwaContractMember) (rwa.ContractFeed, string) {
	if pricingguard.IsDirectoryScamFlagged(c.dirTags) || scamReason(c.contractID) != "" {
		return rwa.ContractFeed{}, RWAHistoryExcludedIssuerFlagged
	}
	b, bound := rwa.ContractInstrumentFeed(c.contractID)
	if !bound {
		return rwa.ContractFeed{}, RWAHistoryExcludedContract
	}
	return b, ""
}

// rwaHistoryContractScales reads each contract candidate's on-chain decimals and drops, tallied as decimals_unavailable,
// any whose scale is unknown or whose read failed; cut reports a failed read, which leaves the set incomplete.
func (s *Server) rwaHistoryContractScales(
	ctx context.Context, cands []rwaHistoryCandidate, excluded map[string]int,
) (kept []rwaHistoryCandidate, cut bool) {
	out := cands[:0]
	for _, c := range cands {
		if c.decimals != rwaHistoryDecimalsUnread {
			out = append(out, c)
			continue
		}
		d, known, err := s.contractTokenScale(ctx, c.sac)
		// An unwired reader reads nothing, as fillContractDecimals treats it: unknown, not failed.
		if err != nil && !known && !errors.Is(err, errTokenDecimalsUnwired) {
			s.logger.Warn("rwa history: contract decimals read failed", "contract_id", c.sac, "err", err)
			cut = true
		}
		if !known {
			excluded[RWAHistoryExcludedDecimalsUnknown]++
			continue
		}
		c.decimals = d
		out = append(out, c)
	}
	return out, cut
}

// rwaHistoryContractSupply holds each contract candidate to the supply choice /v1/rwa/assets makes
// ([Server.storageReadingSupersedes]): where held balances exceed the flow-log net, or storage could not prove the net
// complete, the log is short and a series on it would be a silent floor, so the member is tallied supply_incomplete. cut
// reports a read that did not answer; that member is tallied the same way and the set marked incomplete.
func (s *Server) rwaHistoryContractSupply(
	ctx context.Context, cands []rwaHistoryCandidate, excluded map[string]int,
) (kept []rwaHistoryCandidate, cut bool) {
	out := cands[:0]
	for _, c := range cands {
		if !c.contract || s.TokenSupply == nil {
			out = append(out, c)
			continue
		}
		sup, err := s.TokenSupply.TokenSupply(ctx, c.sac)
		verdict := storageNoVerdict
		if err == nil {
			_, verdict, err = s.storageReadingSupersedes(ctx, c.sac, sup)
		}
		if err != nil {
			s.logger.Warn("rwa history: contract supply reading failed", "contract_id", c.sac, "err", err)
			cut = true
		}
		if err != nil || verdict != storageNoVerdict {
			excluded[RWAHistoryExcludedSupplyIncomplete]++
			continue
		}
		out = append(out, c)
	}
	return out, cut
}

// rwaClassicMemberFeed is the oracle feed a classic member may be valued on, or the reason it may not, in
// [rwaApplyReference]'s order: a suppressed issuer first, so a later binding never turns a suppression into a claim.
func rwaClassicMemberFeed(mem rwaMember) (feed, refusal string) {
	if pricingguard.IsDirectoryScamFlagged(mem.dirTags) || scamReason(mem.issuer) != "" {
		return "", RWAHistoryExcludedIssuerFlagged
	}
	if rwaISINConflict(mem.code, mem.issuer, mem.anchorAsset) {
		return "", RWAHistoryExcludedISINMismatch
	}
	feed, bound := rwa.InstrumentFeed(mem.code, mem.issuer)
	if !bound {
		return "", RWAHistoryExcludedNotBound
	}
	return feed, ""
}

func rwaHistoryLabel(preferred, fallback string) string {
	if p := strings.TrimSpace(preferred); p != "" {
		return p
	}
	return strings.TrimSpace(fallback)
}

// ─── supply leg ─────────────────────────────────────────────────────

// rwaSupplyLevel is the circulating supply, in the asset's smallest
// unit, from a given day onward.
type rwaSupplyLevel struct {
	from  time.Time
	level *big.Int
}

// rwaHistorySupplyLevels reconstructs each candidate's supply level history from the lake's flow log. ok=false only when the READ failed:
// an empty result from a working read is a finding about coverage, one from a failed read is not.
func (s *Server) rwaHistorySupplyLevels(
	ctx context.Context, cands []rwaHistoryCandidate, excluded map[string]int,
) (map[string][]rwaSupplyLevel, bool) {
	if s.TokenSupply == nil {
		return nil, false
	}
	rd, ok := s.TokenSupply.(rwaSupplyFlowHistoryReader)
	if !ok {
		return nil, false
	}
	contracts := make([]string, 0, len(cands))
	for _, c := range cands {
		contracts = append(contracts, c.sac)
	}
	flows, err := rd.DailySupplyFlowsForContracts(ctx, contracts)
	if err != nil {
		s.logger.Warn("rwa history: supply flow read failed", "err", err)
		return nil, false
	}
	byContract := map[string][]clickhouse.SupplyFlowDay{}
	for _, f := range flows {
		byContract[f.ContractID] = append(byContract[f.ContractID], f)
	}
	out := make(map[string][]rwaSupplyLevel, len(cands))
	for _, c := range cands {
		days := byContract[c.sac]
		if len(days) == 0 {
			excluded[RWAHistoryExcludedNoSupplyHistory]++
			continue
		}
		levels, complete := rwaCumulateSupply(days)
		if !complete {
			excluded[RWAHistoryExcludedSupplyIncomplete]++
			continue
		}
		out[c.sac] = levels
	}
	return out, true
}

// rwaCumulateSupply turns a contract's daily net flows (ascending by day) into its supply level from each flow day onward.
// complete=false the moment the running total goes NEGATIVE: a token cannot burn more than was minted, so the flows are
// incompletely seeded ([clickhouse.TokenSupply.Incomplete] point-in-time). The whole series is refused, since a missing mint
// understates every later level.
func rwaCumulateSupply(days []clickhouse.SupplyFlowDay) ([]rwaSupplyLevel, bool) {
	out := make([]rwaSupplyLevel, 0, len(days))
	running := new(big.Int)
	for _, d := range days {
		if d.Net != nil {
			running.Add(running, d.Net)
		}
		if running.Sign() < 0 {
			return nil, false
		}
		out = append(out, rwaSupplyLevel{from: d.Day, level: new(big.Int).Set(running)})
	}
	return out, true
}

// ─── price leg ──────────────────────────────────────────────────────

// rwaFeedSeries is one instrument feed's day-bucket history, from the
// single oracle chosen to represent it.
type rwaFeedSeries struct {
	source string
	// days holds the day's closing value as an exact rational, keyed by
	// the UTC day.
	days map[time.Time]*big.Rat
}

// rwaHistoryPrices reads the oracle day buckets for the candidates' bound feeds and reduces each feed to ONE source's series; ok=false
// only on a failed read, as [Server.rwaHistorySupplyLevels].
func (s *Server) rwaHistoryPrices(
	ctx context.Context, cands []rwaHistoryCandidate,
) (map[string]*rwaFeedSeries, bool) {
	assets := make([]canonical.Asset, 0, len(cands))
	seen := map[string]struct{}{}
	for _, c := range cands {
		if _, dup := seen[c.feed]; dup {
			continue
		}
		seen[c.feed] = struct{}{}
		assets = append(assets, canonical.Asset{Type: canonical.AssetRWA, Code: c.feed})
	}
	// Open-ended at the start: oracle_prices_1d has no retention policy, so there is nothing to
	// bound it to. Closed at the end on the last complete day. The supply leg needs no ceiling of
	// its own: a level reaches the series only through a price day, and today's flows must still
	// feed rwaCumulateSupply's negative check.
	to := rwaClosedDayCeiling(time.Now())
	rows, err := s.OracleHistory.DailyOraclePrices(ctx, assets, rwaHistoryQuote, time.Time{}, to)
	if err != nil {
		s.logger.Warn("rwa history: oracle day-bucket read failed", "err", err)
		return nil, false
	}
	return rwaReduceFeedSeries(rows), true
}

// rwaClosedDayCeiling is the last UTC day either RWA series may publish: yesterday, because today's oracle bucket is a CAGG re-
// materialised through the day, so its "closing value" would move.
func rwaClosedDayCeiling(now time.Time) time.Time {
	return now.UTC().Truncate(24 * time.Hour).Add(-24 * time.Hour)
}

// rwaReduceFeedSeries keeps only oracle-class publishers (R-C in rwa_reference.go: an aggregator writing the same table for divergence
// comparison is no independent valuation) and reduces each feed to ONE source's series.
// The source is chosen ONCE per series: a day bucket cannot order two sources' closings (`last(price, ts)` keeps the value, not its
// timestamp), so per-day picking would render a publisher switch as a price move. The pick is named on the wire.
func rwaReduceFeedSeries(rows []timescale.OracleDayPoint) map[string]*rwaFeedSeries {
	feeds := rwaFeedDaysBySource(rows)
	out := make(map[string]*rwaFeedSeries, len(feeds))
	for feed, sources := range feeds {
		if best := rwaPickFeedSource(sources); best != "" {
			out[feed] = &rwaFeedSeries{source: best, days: sources[best]}
		}
	}
	return out
}

// rwaFeedDayIndex is one feed's day buckets, still split by publisher.
type rwaFeedDayIndex map[string]map[time.Time]*big.Rat

// rwaFeedDaysBySource indexes the admissible day buckets by feed then publisher, applying the two row-level refusals: the oracle-class
// gate and the non-positive value.
func rwaFeedDaysBySource(rows []timescale.OracleDayPoint) map[string]rwaFeedDayIndex {
	feeds := map[string]rwaFeedDayIndex{}
	for _, row := range rows {
		if !rwaAdmissibleFeedRow(row) {
			continue
		}
		src := feeds[row.Asset.Code]
		if src == nil {
			src = rwaFeedDayIndex{}
			feeds[row.Asset.Code] = src
		}
		if src[row.Source] == nil {
			src[row.Source] = map[time.Time]*big.Rat{}
		}
		src[row.Source][row.Bucket] = ratFromScaledInt(row.Price, row.Decimals)
	}
	return feeds
}

// rwaAdmissibleFeedRow reports whether one day bucket may enter a reference series: the oracle-class gate (R-C from
// rwa_reference.go), and a non-positive value is bad data, not a valuation of zero (as rwaReferenceValuationOf refuses), so the
// bucket becomes a gap.
func rwaAdmissibleFeedRow(row timescale.OracleDayPoint) bool {
	switch {
	case row.Asset.Type != canonical.AssetRWA:
		return false
	case external.Lookup(row.Source).Class != external.ClassOracle, external.RedistributionBarred(row.Source):
		return false
	case !rwaPinnedFeedSource(row.Asset.Code, row.Source):
		return false
	case row.Price == nil || row.Price.Sign() <= 0:
		return false
	}
	return true
}

// rwaPickFeedSource chooses the publisher with the most day buckets, ties broken on source name
// so the pick never depends on map order. Empty when no publisher is admissible.
func rwaPickFeedSource(sources rwaFeedDayIndex) string {
	best, bestDays := "", -1
	for name, days := range sources {
		if len(days) > bestDays || (len(days) == bestDays && name < best) {
			best, bestDays = name, len(days)
		}
	}
	return best
}

func rwaHistorySources(members []rwaHistoryMember) []string {
	seen := map[string]struct{}{}
	out := []string{}
	for _, m := range members {
		if m.source == "" {
			continue
		}
		if _, dup := seen[m.source]; dup {
			continue
		}
		seen[m.source] = struct{}{}
		out = append(out, m.source)
	}
	sort.Strings(out)
	return out
}

// ─── the join ───────────────────────────────────────────────────────

// rwaHistoryMemberDays multiplies one member's supply levels by its feed's day buckets. The PRICE drives the series: a day exists
// only where the oracle published, and takes the supply level as of that day (the complete flow log may be carried, the sampled
// observation may not). A price day BEFORE the first flow yields nothing: zero supply times a real NAV is computable but
// meaningless.
func rwaHistoryMemberDays(levels []rwaSupplyLevel, prices map[time.Time]*big.Rat, decimals int) []rwaHistoryDay {
	if len(levels) == 0 || len(prices) == 0 {
		return nil
	}
	days := make([]time.Time, 0, len(prices))
	for d := range prices {
		days = append(days, d)
	}
	sort.Slice(days, func(i, j int) bool { return days[i].Before(days[j]) })

	out := make([]rwaHistoryDay, 0, len(days))
	li := 0
	var level *big.Int
	for _, d := range days {
		for li < len(levels) && !levels[li].from.After(d) {
			level = levels[li].level
			li++
		}
		if level == nil || level.Sign() == 0 {
			continue
		}
		v := rwaReferenceValueUSD(level.String(), decimals, prices[d])
		if v == "" {
			continue
		}
		out = append(out, rwaHistoryDay{day: d, valueUSD: v})
	}
	return out
}
