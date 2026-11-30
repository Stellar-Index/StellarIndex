// Copyright (c) 2026 Stellar Index contributors.
// SPDX-License-Identifier: Apache-2.0

package v1

import (
	"context"
	"math/big"
	"strconv"
	"sync"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/canonical"
	"github.com/Stellar-Index/StellarIndex/internal/rwa"
	"github.com/Stellar-Index/StellarIndex/internal/storage/timescale"
)

// The curated arm on the read path. The RULE is in internal/rwa/curated.go; this file turns the
// curator's rows into served rows, keeps them apart from the verified set, and says what the
// response reports when the curator is not answering.

// rwaCuratorDune is the first and only curator today.
const rwaCuratorDune = "dune:stellar"

// rwaCuratorCredit names the curated series' publisher; its consent is recorded in docs/operations/data-licensing-register.md.
const rwaCuratorCredit = "Stellar Development Foundation (curated Stellar RWA series published on Dune)"

// RWAReferenceCuratorPrice is the provenance of a curated row's price (the curator's uploaded price per token), weaker than a listing price because no venues are aggregated behind it.
const RWAReferenceCuratorPrice = "curator_uploaded_price"

// RWACuratedDirectoryReader is the optional seam the curated arm reads through (*timescale.Store satisfies it); without it no curated arm is served and the response says so.
type RWACuratedDirectoryReader interface {
	CuratedRWADirectoryByAddress(ctx context.Context, curator string) (
		map[string]timescale.CuratedRWAEntry, timescale.CuratedRWACensus, error)
	// LatestCuratedPublished returns what the curator last published —
	// its latest monthly total, that month's split and the full series
	// — or (nil, nil) when nothing is inside the recognition bound.
	LatestCuratedPublished(ctx context.Context, curator string) (*timescale.CuratedRWAPublished, error)
}

// rwaCuratedSnapshotTTL bounds how often the cache is re-read on the hot path. The sync behind it
// is daily; ten minutes matches the membership rebuild it rides alongside.
const rwaCuratedSnapshotTTL = 10 * time.Minute

// rwaCuratedReadBudget bounds one refresh read: it is detached from the request and runs under the
// cache mutex every /rwa request queues on, so it needs a deadline of its own.
const rwaCuratedReadBudget = 5 * time.Second

type rwaCurated struct {
	byAddress map[string]timescale.CuratedRWAEntry
	census    timescale.CuratedRWACensus
	// published is what the curator last published, when the read
	// answered and something is inside its bound; nil otherwise.
	published *timescale.CuratedRWAPublished
	// available says the per-asset directory answered with rows.
	available bool
	// readFailed says either read errored: an outage, which the envelope must flag, not a quiet curator.
	readFailed bool
	wired      bool
	observedAt time.Time
}

type rwaCuratedCache struct {
	mu   sync.Mutex
	snap rwaCurated
	at   time.Time
}

// rwaCuratedSnapshot fails CLOSED like every snapshot on this surface: a failed read is cached as unavailable, never replaced by the last
// good one.
// The read runs on a context detached from the request (a disconnecting caller cannot poison the shared cache) under its own deadline (a
// hung read cannot hold the mutex); the TTL is stamped once it returns.
func (s *Server) rwaCuratedSnapshot(ctx context.Context) rwaCurated {
	return s.rwaCuratedSnapshotWithin(ctx, rwaCuratedReadBudget)
}

func (s *Server) rwaCuratedSnapshotWithin(ctx context.Context, budget time.Duration) rwaCurated {
	s.rwaCuratedSnap.mu.Lock()
	defer s.rwaCuratedSnap.mu.Unlock()
	if !s.rwaCuratedSnap.at.IsZero() && time.Since(s.rwaCuratedSnap.at) < rwaCuratedSnapshotTTL {
		return s.rwaCuratedSnap.snap
	}
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), budget)
	defer cancel()
	snap := s.readRWACurated(rctx)
	s.rwaCuratedSnap.snap = snap
	s.rwaCuratedSnap.at = time.Now()
	return snap
}

func (s *Server) readRWACurated(ctx context.Context) rwaCurated {
	if s.RWACurated == nil {
		return rwaCurated{}
	}
	// The two reads fail independently: published totals answering while the per-asset list is
	// unreadable is a normal state, not a failure of either.
	published, err := s.RWACurated.LatestCuratedPublished(ctx, rwaCuratorDune)
	publishedFailed := err != nil
	if publishedFailed {
		s.logger.Warn("rwa curated published read failed", "err", err)
		published = nil
	}
	rows, census, err := s.RWACurated.CuratedRWADirectoryByAddress(ctx, rwaCuratorDune)
	if err != nil {
		s.logger.Warn("rwa curated directory read failed", "err", err)
		return rwaCurated{published: published, readFailed: true, wired: true, observedAt: time.Now()}
	}
	if why := census.Check(); why != "" {
		s.logger.Warn("rwa curated directory: census does not balance", "why", why)
	}
	if len(rows) == 0 {
		if published == nil {
			s.logger.Warn("rwa curated directory: no fresh rows and nothing published", "stale", census.Stale)
		}
		return rwaCurated{published: published, readFailed: publishedFailed, wired: true, census: census, observedAt: time.Now()}
	}
	return rwaCurated{
		byAddress: rows, census: census, published: published, available: true, readFailed: publishedFailed,
		wired: true, observedAt: time.Now(),
	}
}

// ─── wire shapes ────────────────────────────────────────────────────

// RWACurator is what the curator said about a row, served verbatim.
type RWACurator struct {
	Curator string `json:"curator"`
	// Company and Subclass are the curator's labels, not this index's vocabulary; they are never
	// mapped onto `anchor_class`.
	Company  string `json:"company,omitempty"`
	Subclass string `json:"subclass,omitempty"`
	// AlsoVerified is true when the SAME address is in the verified set; the row is served for
	// reconciliation and its value is NOT added to the curated total, or `combined_value_usd`
	// would count it twice.
	AlsoVerified bool `json:"also_verified"`
}

// RWACuratedCensus is the storage layer's account of the curator cache; only Contracts rows can be served, so Classic (Entries = Contracts + Classic) is the part the arm leaves out.
type RWACuratedCensus struct {
	Entries       int       `json:"entries"`
	Contracts     int       `json:"contracts"`
	Classic       int       `json:"classic"`
	Priced        int       `json:"priced"`
	PricedClassic int       `json:"priced_classic"`
	Stale         int       `json:"stale"`
	ObservedAt    *WireTime `json:"observed_at,omitempty"`
}

// RWACuratedPublishedSplit is one line of the curator's own subclass split for the published month, in the curator's vocabulary.
type RWACuratedPublishedSplit struct {
	Subclass string `json:"subclass"`
	ValueUSD string `json:"value_usd"`
	// Match is always unmatched: a subclass is the curator's vocabulary, and no stable identity binds it to verified assets.
	Match       string `json:"match"`
	MatchReason string `json:"match_reason"`
}

// RWACuratedPublishedPoint is one month of the curator's published total series.
type RWACuratedPublishedPoint struct {
	// MonthEnd is the last day of the month, YYYY-MM-DD.
	MonthEnd string `json:"month_end"`
	ValueUSD string `json:"value_usd"`
}

// rwaCuratedPublishedStaleAfter is the executed_at age past which a published total is labelled `stale`: executed_at is the curator's
// clock, observed_at only proves our sync ran.
// 48h mirrors the storage layer's curatedRWARecognitionMaxAge.
const rwaCuratedPublishedStaleAfter = 48 * time.Hour

// rwaCuratedPublishedMaxAge is the executed_at age past which a published total is not served; it matches the sibling directory table's
// curatedRWAPriceMaxAge.
const rwaCuratedPublishedMaxAge = 7 * 24 * time.Hour

// RWACuratedPublished is the curator's PUBLISHED monthly total, subclass split and series, served verbatim as the curator's arithmetic over private inputs.
type RWACuratedPublished struct {
	// TotalUSD is the latest month's total, 2dp.
	TotalUSD string `json:"total_usd"`
	// AsOf is the month the total is for: its last day, YYYY-MM-DD.
	AsOf string `json:"as_of"`
	// ExecutedAt is when the curator's query last ran — the figure's
	// own freshness, distinct from when this index read it.
	ExecutedAt WireTime                   `json:"executed_at"`
	BySubclass []RWACuratedPublishedSplit `json:"by_subclass"`
	// BySubclassExecutedAt is when the curator's SPLIT query last ran, a separate execution from
	// ExecutedAt's total. Present iff BySubclass is non-empty.
	BySubclassExecutedAt *WireTime `json:"by_subclass_executed_at,omitempty"`
	// BySubclassStale and ByCompanyStale apply [rwaCuratedPublishedStaleAfter] to each split's own execution.
	BySubclassStale bool `json:"by_subclass_stale,omitempty"`
	// ByCompany is the curator's per-company split for AsOf, each row beside the verified figure for its reviewed identities.
	// Empty with ByCompanyUnavailable naming why when it cannot be served.
	ByCompany            []RWACuratedPublishedCompany `json:"by_company"`
	ByCompanyExecutedAt  *WireTime                    `json:"by_company_executed_at,omitempty"`
	ByCompanyStale       bool                         `json:"by_company_stale,omitempty"`
	ByCompanyUnavailable string                       `json:"by_company_unavailable,omitempty"`
	// Sources names each series' public query and where to open it.
	Sources []RWACuratedSource         `json:"sources"`
	Series  []RWACuratedPublishedPoint `json:"series"`
	// Stale marks a total whose ExecutedAt is older than [rwaCuratedPublishedStaleAfter]: the
	// curator's query has not moved, even though this index's read of it is fresh.
	Stale bool `json:"stale,omitempty"`
	// Source names the curator's public queries the figures were read
	// from, e.g. "dune query 6961845 / 6961847".
	Source string `json:"source"`
	// GapVsVerifiedUSD is TotalUSD minus this index's verified total on AsOf, signed, 2dp: what the
	// curator counts that this index does not verify (negative: the reverse). Absent when the value
	// history holds no total for AsOf or that day's total is a lower bound.
	GapVsVerifiedUSD *string `json:"gap_vs_verified_usd,omitempty"`
}

// RWACuratedSummary is the curated arm's own total, shown BESIDE the verified summary and never folded into it.
type RWACuratedSummary struct {
	Curator string `json:"curator"`
	// CuratorCredit credits the organisation publishing the curated series.
	CuratorCredit string `json:"curator_credit,omitempty"`
	// Status is "served" (per-asset rows below), "published_totals" (no per-asset row readable; see
	// Published), "unavailable" (neither answered inside its bound) or "unwired" (no reader).
	// A failed contract-catalogue read after a good snapshot read is "unavailable": "served" with
	// zero assets would read like a curator with nothing curated.
	Status string `json:"status"`
	// Assets counts curated rows served; AlsoVerified counts the subset
	// the verified set already carries.
	Assets       int `json:"assets"`
	AlsoVerified int `json:"also_verified"`
	AssetsValued int `json:"assets_valued"`
	// AdditionalValueUSD sums the curator-priced valuations of rows the
	// verified set does NOT carry — what the curator counts that this
	// index cannot verify.
	AdditionalValueUSD *string `json:"additional_value_usd,omitempty"`
	// CombinedValueUSD is the verified reference total plus AdditionalValueUSD, i.e. counting the
	// way the curator counts. It is labelled so it cannot be mistaken for the verified total.
	CombinedValueUSD *string `json:"combined_value_usd,omitempty"`
	// Each figure is a lower bound when a curated row outside the verified set is unvalued or valued from a floor supply;
	// the combined one also when the verified total is.
	AdditionalValueLowerBound bool `json:"additional_value_lower_bound"`
	CombinedValueLowerBound   bool `json:"combined_value_lower_bound"`
	// VerifiedValueUSD repeats summary.reference_valuation.value_usd so
	// the three figures read together.
	VerifiedValueUSD *string          `json:"verified_value_usd,omitempty"`
	Census           RWACuratedCensus `json:"census"`
	// Published is what the curator publishes about its own list (total, subclass split, series),
	// read from its public queries because the list itself is private. Nil when nothing published
	// is inside its bound.
	Published *RWACuratedPublished `json:"published,omitempty"`
	Basis     string               `json:"basis"`
}

const rwaCuratedBasisProse = "What a named third-party curator counts as tokenized real-world assets on Stellar, beside what this index " +
	"verifies. The curator's per-asset list and its per-asset prices are PRIVATE uploads on the curator's platform, refused to " +
	"every outside account, so this index cannot read them and admits no row on them; only the totals the curator PUBLISHES " +
	"from them are read. `published` carries the curator's latest monthly RWA market-cap total, that month's splits by the " +
	"curator's own subclass and company labels and the full monthly series, exactly as the curator's public dashboard queries last " +
	"computed them, and `gap_vs_verified_usd` is that total minus this index's verified total on the same month-end, signed, " +
	"served only when that day's verified total is exact. Nothing here " +
	"is verified by this index: no issuer declaration, no directory attestation, no oracle, no market, and no per-asset " +
	"breakdown reaches it. Should a curator's per-asset list become readable, its rows are served in `curated_assets` at that " +
	"curator's own price times the supply this index reads from the lake, with the curator's labels verbatim and never mapped " +
	"onto this index's vocabulary; `additional_value_usd` then sums only rows the verified set does not carry and " +
	"`combined_value_usd` adds that to the verified reference total. All of it is published so the comparison is one number " +
	"on one page — not because this index vouches for any of it."

// ─── membership ─────────────────────────────────────────────────────

// rwaCuratedMember is one curated row before it is served.
type rwaCuratedMember struct {
	contractID   string
	entry        timescale.CuratedRWAEntry
	alsoVerified bool
}

// rwaCuratedMembership selects the curator's rows and marks which the verified set already carries. A classic member is matched
// by the SAC its (code, issuer) derives, a pure function of pair and network, so an impersonator's SAC never collides with the
// genuine one.
// classicSkipped counts the curator's classic rows the verified set does not carry: no contract path serves them, so the
// additional and combined figures exclude them.
func rwaCuratedMembership(snap rwaCurated, verified []RWAAsset) (members []rwaCuratedMember, classicSkipped int) {
	if !snap.available {
		return nil, 0
	}
	seen := make(map[string]struct{}, len(verified))
	for _, a := range verified {
		if a.ContractID != "" {
			seen[a.ContractID] = struct{}{}
			continue
		}
		if a.Code != "" && a.Issuer != "" {
			if sac, err := (canonical.Asset{Type: canonical.AssetClassic, Code: a.Code, Issuer: a.Issuer}).SacContractID(); err == nil {
				seen[sac] = struct{}{}
			}
		}
	}
	out := make([]rwaCuratedMember, 0, len(snap.byAddress))
	for addr, e := range snap.byAddress {
		// A classic `CODE-GISSUER` row has no contract path to serve it
		// through; it is counted in census.classic instead.
		if !rwaCuratedAddressIsContract(addr) {
			// Carried when the verified set holds its SAC, or the curator also lists that SAC as a contract row served here.
			if !rwaCuratedClassicVerified(addr, seen) && !rwaCuratedClassicVerified(addr, snap.byAddress) {
				classicSkipped++
			}
			continue
		}
		_, also := seen[addr]
		out = append(out, rwaCuratedMember{contractID: addr, entry: e, alsoVerified: also})
	}
	sortCuratedMembers(out)
	return out, classicSkipped
}

// rwaCuratedClassicVerified reports whether seen holds the SAC this classic curator row derives; an address that does not parse
// is not carried.
func rwaCuratedClassicVerified[V any](addr string, seen map[string]V) bool {
	asset, err := canonical.ParseAsset(addr)
	if err != nil || asset.Type != canonical.AssetClassic {
		return false
	}
	sac, err := asset.SacContractID()
	if err != nil {
		return false
	}
	_, ok := seen[sac]
	return ok
}

func rwaCuratedAddressIsContract(addr string) bool {
	return len(addr) == 56 && addr[0] == 'C'
}

func sortCuratedMembers(m []rwaCuratedMember) {
	for i := 1; i < len(m); i++ {
		for j := i; j > 0 && m[j].contractID < m[j-1].contractID; j-- {
			m[j], m[j-1] = m[j-1], m[j]
		}
	}
}

// ─── rows ───────────────────────────────────────────────────────────

// rwaCuratedRows turns members into served rows through the SAME catalogue, supply and decimals path the contract arm uses, so supply is
// the lake's reading, not the curator's.
// degraded reports a failed read (rows nil) or a valuation ctx cut short (rows served, some unvalued); unanswered a row whose own gate or directory read did not answer,
// which withholds that row's figures without making the catalogue unreadable.
func (s *Server) rwaCuratedRows(
	ctx context.Context, members []rwaCuratedMember, now time.Time,
) (rows []RWAAsset, degraded, unanswered bool) {
	if len(members) == 0 {
		return nil, false, false
	}
	cm := make([]rwaContractMember, 0, len(members))
	for _, m := range members {
		// No dirName: the company is served on curator.company only. As dirName it would become
		// issuer_directory_name (the R3 label on an issuer G-address) and a SEP-1 name.
		cm = append(cm, rwaContractMember{
			contractID:  m.contractID,
			symbol:      m.entry.AssetCode,
			basis:       rwa.BasisThirdPartyCurated,
			recognition: rwa.RecognitionThirdPartyCurator,
		})
	}
	details, cut, err := s.rwaContractListingRows(ctx, cm)
	if err != nil {
		s.logger.Error("rwa curated listing read failed", "err", err)
		return nil, true, false
	}
	rows = rwaContractAssetRows(cm, details)
	byID := make(map[string]rwaCuratedMember, len(members))
	for _, m := range members {
		byID[m.contractID] = m
	}
	for i := range rows {
		m := byID[rows[i].ContractID]
		rows[i].Curator = &RWACurator{
			Curator:      rwaCuratorDune,
			Company:      m.entry.Company,
			Subclass:     m.entry.AssetSubclass,
			AlsoVerified: m.alsoVerified,
		}
		rwaApplyCuratorReference(&rows[i], m.entry, now)
	}
	rwaSortAssets(rows)
	return rows, cut, rwaRowsUnanswered(details)
}

// rwaApplyCuratorReference attaches the curator's price as the row's reference. No premium is published against it, for a stronger
// version of the reason none is published against a listing price.
func rwaApplyCuratorReference(a *RWAAsset, e timescale.CuratedRWAEntry, now time.Time) {
	if rwaRefuseWithheldIssuer(a) {
		return
	}
	entry := timescale.ListingEntry{
		Address: e.Address, ListingID: e.Company, Symbol: e.AssetCode,
		PriceUSD: e.PriceUSD, PricedAt: e.PricedAt, Source: e.Source,
	}
	rwaApplyListingReference(a, entry, RWAPremiumContractNotBound, now)
	if a.Reference != nil {
		a.Reference.Provenance = RWAReferenceCuratorPrice
		a.Reference.Feed = rwaCuratorDune
		// The shared helper left the listing-price refusal; keep it in
		// step with the curator provenance set above.
		a.Premium.Status = RWAPremiumReferenceNotOracleCurator
	}
}

// ─── summary ────────────────────────────────────────────────────────

// rwaCuratedSummarise builds the curated block; excludedClassic counts the classic curator rows no served row carries.
// verifiedAt is the verified set's exact total on a past UTC day, nil when there is none (see [rwaVerifiedTotalOn]).
func rwaCuratedSummarise(
	snap rwaCurated, rows []RWAAsset, excludedClassic int, degraded bool, verifiedRef *string, verifiedLowerBound bool,
	verifiedAt func(day time.Time) *big.Rat, now time.Time,
) *RWACuratedSummary {
	out := &RWACuratedSummary{
		Curator:       rwaCuratorDune,
		CuratorCredit: rwaCuratorCredit,
		Basis:         rwaCuratedBasisProse,
		Census: RWACuratedCensus{
			Entries: snap.census.Entries, Contracts: snap.census.Contracts, Classic: snap.census.Classic,
			Priced: snap.census.Priced, PricedClassic: snap.census.PricedClassic, Stale: snap.census.Stale,
		},
		VerifiedValueUSD: verifiedRef,
	}
	if !snap.observedAt.IsZero() {
		t := WireTime(snap.observedAt)
		out.Census.ObservedAt = &t
	}
	if snap.wired {
		out.Published = rwaCuratedPublishedBlock(snap.published, verifiedAt, now)
	}
	switch {
	case !snap.wired:
		out.Status = "unwired"
		return out
	case !snap.available && out.Published != nil:
		out.Status = "published_totals"
		return out
	case !snap.available:
		out.Status = "unavailable"
		return out
	case degraded && rows == nil:
		// The snapshot answered but the contract-catalogue read behind the per-asset rows did not:
		// not "zero curated assets", the same unanswered-read case as above.
		out.Status = "unavailable"
		return out
	}
	out.Status = "served"
	out.Assets = len(rows)
	additional, anyAdditional, unvalued, partial := rwaCuratedTally(rows, out)
	if degraded && unvalued > 0 {
		partial = true
		out.Basis += " The valuation read was cut short, so " + strconv.Itoa(unvalued) +
			" row(s) the verified set does not carry were served without a value because they were not read, not refused," +
			" and any additional or combined figure is a LOWER BOUND."
	}
	if anyAdditional {
		if excludedClassic > 0 {
			partial = true
			out.Basis += " The additional and combined figures exclude " + strconv.Itoa(excludedClassic) +
				" classic curator row(s) the verified set does not carry, so each is a LOWER BOUND."
		}
		s := additional.FloatString(2)
		out.AdditionalValueUSD, out.AdditionalValueLowerBound = &s, partial
		if vr := ratFromOptionalString(verifiedRef); vr != nil {
			c := new(big.Rat).Add(vr, additional).FloatString(2)
			out.CombinedValueUSD, out.CombinedValueLowerBound = &c, partial || verifiedLowerBound
		}
	}
	return out
}

// rwaCuratedTally counts the served rows into the summary and sums the value of rows the verified set does NOT carry, the only part that
// adds to the verified total.
// anyAdditional reports whether any such row carried a value, so an all-verified set serves no "additional" figure rather than zero;
// unvalued counts those rows the sum leaves out; partial that it leaves one out or counts one from a floor supply.
func rwaCuratedTally(rows []RWAAsset, out *RWACuratedSummary) (additional *big.Rat, anyAdditional bool, unvalued int, partial bool) {
	additional = new(big.Rat)
	for _, r := range rows {
		alsoVerified := r.Curator != nil && r.Curator.AlsoVerified
		if alsoVerified {
			out.AlsoVerified++
		}
		v := ratFromOptionalString(r.ReferenceValuation.ValueUSD)
		if r.ReferenceValuation.ValueUSD != nil {
			out.AssetsValued++
		}
		if alsoVerified {
			continue
		}
		if v == nil {
			unvalued++
			partial = true
			continue
		}
		additional.Add(additional, v)
		anyAdditional = true
		partial = partial || r.CirculatingSupplyLowerBound
	}
	return additional, anyAdditional, unvalued, partial
}

// rwaCuratedPublishedBlock renders what the curator last published with the signed gap to the verified total ON THE CURATOR'S
// MONTH-END; figures are stored decimals re-rendered at 2dp through big.Rat, never a float.
// Past [rwaCuratedPublishedMaxAge] the curator's own clock is stale and the total is not served; between that and
// [rwaCuratedPublishedStaleAfter] it is `stale: true`.
// The split is a separate execution held to the same cutoff on its own clock ([rwaCuratedPublishedSplit]).
func rwaCuratedPublishedBlock(p *timescale.CuratedRWAPublished, verifiedAt func(day time.Time) *big.Rat, now time.Time) *RWACuratedPublished {
	if p == nil {
		return nil
	}
	if p.ExecutedAt.IsZero() || now.Sub(p.ExecutedAt) > rwaCuratedPublishedMaxAge {
		return nil
	}
	total := ratFromOptionalString(&p.TotalUSD)
	if total == nil {
		return nil
	}
	out := &RWACuratedPublished{
		TotalUSD:   total.FloatString(2),
		AsOf:       p.MonthEnd.UTC().Format("2006-01-02"),
		ExecutedAt: WireTime(p.ExecutedAt),
		Series:     make([]RWACuratedPublishedPoint, 0, len(p.Series)),
		Stale:      now.Sub(p.ExecutedAt) > rwaCuratedPublishedStaleAfter,
		Source:     "dune query " + strconv.FormatInt(p.SourceQuery, 10),
	}
	out.Sources = []RWACuratedSource{rwaCuratedSourceOf(rwaCuratedSeriesTotal, p.SourceQuery)}
	for _, q := range []struct {
		series string
		id     int64
	}{{rwaCuratedSeriesSubclass, p.SplitSourceQuery}, {rwaCuratedSeriesCompany, p.CompanySourceQuery}} {
		if q.id != 0 && q.id != p.SourceQuery {
			out.Source += " / " + strconv.FormatInt(q.id, 10)
			out.Sources = append(out.Sources, rwaCuratedSourceOf(q.series, q.id))
		}
	}
	out.BySubclass, out.BySubclassExecutedAt = rwaCuratedPublishedSplit(p, now)
	out.BySubclassStale = out.BySubclassExecutedAt != nil && now.Sub(p.SplitExecutedAt) > rwaCuratedPublishedStaleAfter
	out.ByCompany = []RWACuratedPublishedCompany{}
	for _, pt := range p.Series {
		if v := ratFromOptionalString(&pt.ValueUSD); v != nil {
			out.Series = append(out.Series, RWACuratedPublishedPoint{MonthEnd: pt.MonthEnd.UTC().Format("2006-01-02"), ValueUSD: v.FloatString(2)})
		}
	}
	// Today's verified total against a weeks-old month-end would report the set's growth since then as coverage.
	if verifiedAt != nil {
		if vr := verifiedAt(p.MonthEnd.UTC().Truncate(24 * time.Hour)); vr != nil {
			gap := new(big.Rat).Sub(total, vr).FloatString(2)
			out.GapVsVerifiedUSD = &gap
		}
	}
	return out
}

// rwaVerifiedTotalOn is the history's whole-set total for one UTC day, or nil when the history has no such day or that day's
// total is a lower bound: subtracting a floor would count this index's own undercount as curator-only value.
func rwaVerifiedTotalOn(h rwaValueHistory, day time.Time) *big.Rat {
	if !h.available {
		return nil
	}
	pts, _ := h.totalPoints(day)
	for _, pt := range pts {
		if !time.Time(pt.T).Equal(day) {
			continue
		}
		if pt.LowerBound {
			return nil
		}
		v, ok := new(big.Rat).SetString(pt.ValueUSD)
		if !ok {
			return nil
		}
		return v
	}
	return nil
}

// rwaCuratedPublishedSplit renders the split with its own execution time; a split not run inside [rwaCuratedPublishedMaxAge] is withheld
// rather than served beside a fresher total as if one execution.
func rwaCuratedPublishedSplit(p *timescale.CuratedRWAPublished, now time.Time) ([]RWACuratedPublishedSplit, *WireTime) {
	out := make([]RWACuratedPublishedSplit, 0, len(p.BySubclass))
	if p.SplitExecutedAt.IsZero() || now.Sub(p.SplitExecutedAt) > rwaCuratedPublishedMaxAge {
		return out, nil
	}
	for _, sp := range p.BySubclass {
		if v := ratFromOptionalString(&sp.ValueUSD); v != nil {
			out = append(out, RWACuratedPublishedSplit{
				Subclass: sp.Label, ValueUSD: v.FloatString(2), Match: RWACuratedUnmatched, MatchReason: rwaCuratedSubclassUnmatchedReason,
			})
		}
	}
	if len(out) == 0 {
		return out, nil
	}
	at := WireTime(p.SplitExecutedAt)
	return out, &at
}

// ─── handler hook ───────────────────────────────────────────────────

// attachRWACurated runs the curated arm after the verified view is complete and attaches its rows and total apart from it. Rows
// are valued on valuationCtx, the request's contract valuation budget (the snapshot read detaches from it); degraded reports a
// failed or cut-short read.
func (s *Server) attachRWACurated(
	valuationCtx context.Context, view *RWAAssetsView, now time.Time,
) (degraded bool) {
	snap := s.rwaCuratedSnapshot(valuationCtx)
	members, classicSkipped := rwaCuratedMembership(snap, view.Assets)
	rows, degraded, unanswered := s.rwaCuratedRows(valuationCtx, members, now)
	view.CuratedAssets = rows
	ref := view.Summary.ReferenceValuation
	// The cached history only: the gap is withheld rather than holding this route on a history scan.
	hist := s.lastRWAValueHistory()
	verifiedAt := func(day time.Time) *big.Rat { return rwaVerifiedTotalOn(hist, day) }
	view.Curated = rwaCuratedSummarise(snap, rows, classicSkipped, degraded, ref.ValueUSD, ref.LowerBound, verifiedAt, now)
	rwaAttachCuratedCompanies(view.Curated.Published, snap.published, view.Assets, view.Summary.Truncated, now)
	return degraded || unanswered || snap.readFailed
}
