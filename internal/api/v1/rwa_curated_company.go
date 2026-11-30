// Copyright (c) 2026 Stellar Index contributors.
// SPDX-License-Identifier: Apache-2.0

package v1

import (
	"math/big"
	"strconv"
	"strings"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/rwa"
	"github.com/Stellar-Index/StellarIndex/internal/storage/timescale"
)

// The curator's per-company split, set beside this index's verified figure for the same company. The verified figure is
// read FROM the finished verified rows and written only into the curated block, so nothing here can move a verified total.

// Match values on a curated split row.
const (
	// RWACuratedMatched — a reviewed table row binds the curator's label to issuer accounts or contracts.
	RWACuratedMatched = "matched"
	// RWACuratedUnmatched — no reviewed binding; no verified figure is set beside the row.
	RWACuratedUnmatched = "unmatched"
)

// Why a split is empty.
const (
	// RWACuratedSplitNotPublished — the cache holds no row of this split for the published month.
	RWACuratedSplitNotPublished = "not_published_for_as_of"
	// RWACuratedSplitTooOld — the split's own query has not run inside [rwaCuratedPublishedMaxAge].
	RWACuratedSplitTooOld = "not_run_within_7d"
	// RWACuratedSplitDuplicateLabels — two rows' labels fold to one company; the grain is wrong, so neither is served.
	RWACuratedSplitDuplicateLabels = "duplicate_labels"
)

// Series names on RWACuratedSource.
const (
	rwaCuratedSeriesTotal    = "monthly_total"
	rwaCuratedSeriesSubclass = "by_subclass"
	rwaCuratedSeriesCompany  = "by_company"
)

const (
	rwaCuratedSubclassUnmatchedReason = "a subclass is the curator's own label; no stable identity binds it to verified assets"
	rwaCuratedCompanyUnmatchedReason  = "no reviewed row binds this curator label to an issuer account or contract"
)

// RWACuratedSource is one public query a published series was read from.
type RWACuratedSource struct {
	Series  string `json:"series"`
	QueryID int64  `json:"query_id"`
	Label   string `json:"label"`
	URL     string `json:"url"`
}

func rwaCuratedSourceOf(series string, id int64) RWACuratedSource {
	q := strconv.FormatInt(id, 10)
	return RWACuratedSource{Series: series, QueryID: id, Label: "dune query " + q, URL: "https://dune.com/queries/" + q}
}

// RWACuratedPublishedCompany is one company of the curator's split, in the curator's words, and the verified figure beside it.
type RWACuratedPublishedCompany struct {
	Company string `json:"company"`
	// ValueUSD is the curator's figure, 2dp.
	ValueUSD    string `json:"value_usd"`
	Match       string `json:"match"`
	MatchReason string `json:"match_reason"`
	// Verified is present iff Match is matched.
	Verified *RWACuratedVerifiedFigure `json:"verified,omitempty"`
}

// RWACuratedVerifiedFigure is this index's reference-basis total over the verified rows carrying a matched identity.
type RWACuratedVerifiedFigure struct {
	Assets         int `json:"assets"`
	AssetsUnvalued int `json:"assets_unvalued"`
	// ValueUSD is absent when no matched row carries a reference value.
	ValueUSD *string `json:"value_usd,omitempty"`
	// LowerBound is true when a matched row is unvalued or valued from a floor supply, or a cap bound the verified set.
	LowerBound bool `json:"lower_bound"`
}

// rwaAttachCuratedCompanies fills block's per-company split from p, held to the same age rules as the subclass split.
func rwaAttachCuratedCompanies(
	block *RWACuratedPublished, p *timescale.CuratedRWAPublished, verified []RWAAsset, truncated bool, now time.Time,
) {
	if block == nil || p == nil {
		return
	}
	block.ByCompany = []RWACuratedPublishedCompany{}
	switch {
	case len(p.ByCompany) == 0 || p.CompanyExecutedAt.IsZero():
		block.ByCompanyUnavailable = RWACuratedSplitNotPublished
		return
	case now.Sub(p.CompanyExecutedAt) > rwaCuratedPublishedMaxAge:
		block.ByCompanyUnavailable = RWACuratedSplitTooOld
		return
	case rwaCuratedLabelsRepeat(p.ByCompany):
		block.ByCompanyUnavailable = RWACuratedSplitDuplicateLabels
		return
	}
	for _, c := range p.ByCompany {
		v := ratFromOptionalString(&c.ValueUSD)
		if v == nil {
			continue
		}
		row := RWACuratedPublishedCompany{Company: c.Label, ValueUSD: v.FloatString(2), Match: RWACuratedUnmatched, MatchReason: rwaCuratedCompanyUnmatchedReason}
		if m, ok := rwa.CuratedCompanyMatchFor(c.Label); ok {
			row.Match, row.MatchReason = RWACuratedMatched, m.Reason
			row.Verified = rwaVerifiedFigureFor(m, verified, truncated)
		}
		block.ByCompany = append(block.ByCompany, row)
	}
	if len(block.ByCompany) == 0 {
		block.ByCompanyUnavailable = RWACuratedSplitNotPublished
		return
	}
	at := WireTime(p.CompanyExecutedAt)
	block.ByCompanyExecutedAt = &at
	block.ByCompanyStale = now.Sub(p.CompanyExecutedAt) > rwaCuratedPublishedStaleAfter
}

// rwaCuratedLabelsRepeat reports two labels equal after trimming and case-folding, the fold the reviewed table matches on.
func rwaCuratedLabelsRepeat(rows []timescale.CuratedRWAPublishedSplit) bool {
	seen := make(map[string]struct{}, len(rows))
	for _, r := range rows {
		k := strings.ToLower(strings.TrimSpace(r.Label))
		if _, dup := seen[k]; dup {
			return true
		}
		seen[k] = struct{}{}
	}
	return false
}

// rwaVerifiedFigureFor sums the reference values of verified rows whose issuer account or contract the binding names:
// identity only, never a code or a name.
func rwaVerifiedFigureFor(m rwa.CuratedCompanyMatch, verified []RWAAsset, truncated bool) *RWACuratedVerifiedFigure {
	ids := make(map[string]struct{}, len(m.Issuers)+len(m.Contracts))
	for _, id := range m.Issuers {
		ids[id] = struct{}{}
	}
	for _, id := range m.Contracts {
		ids[id] = struct{}{}
	}
	out := &RWACuratedVerifiedFigure{LowerBound: truncated}
	sum := new(big.Rat)
	anyValued := false
	for _, a := range verified {
		id := a.ContractID
		if id == "" {
			id = a.Issuer
		}
		if _, ok := ids[id]; !ok {
			continue
		}
		out.Assets++
		v := ratFromOptionalString(a.ReferenceValuation.ValueUSD)
		if v == nil {
			out.AssetsUnvalued++
			out.LowerBound = true
			continue
		}
		sum.Add(sum, v)
		anyValued = true
		out.LowerBound = out.LowerBound || a.CirculatingSupplyLowerBound
	}
	if anyValued {
		s := sum.FloatString(2)
		out.ValueUSD = &s
	}
	return out
}
