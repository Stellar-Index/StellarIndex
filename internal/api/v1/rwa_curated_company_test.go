// Copyright (c) 2026 Stellar Index contributors.
// SPDX-License-Identifier: Apache-2.0

package v1_test

import (
	"testing"
	"time"

	v1 "github.com/Stellar-Index/StellarIndex/internal/api/v1"
	"github.com/Stellar-Index/StellarIndex/internal/storage/timescale"
)

func publishedWithCompanies(executedAt time.Time, rows ...timescale.CuratedRWAPublishedSplit) *timescale.CuratedRWAPublished {
	p := publishedFixture()
	p.ByCompany = rows
	p.CompanySourceQuery = 6961846
	p.CompanyExecutedAt = executedAt
	return p
}

func assetMoney(assets []v1.RWAAsset) []string {
	out := make([]string, 0, len(assets))
	for _, a := range assets {
		out = append(out, a.AssetID+" "+derefStr(a.Valuation.PriceUSD)+" "+derefStr(a.Valuation.MarketCapUSD)+" "+
			derefStr(a.ReferenceValuation.ValueUSD)+" "+a.ReferenceValuation.Status)
	}
	return out
}

// The curator's per-company figures sit beside the verified figure for the same reviewed identities and never inside any
// verified total, price or ordering; a company no reviewed row binds is served unmatched with nothing beside it.
func TestRWACuratedByCompany_BesideVerifiedNeverInIt(t *testing.T) {
	pub := publishedWithCompanies(publishedFixtureExecutedAt,
		timescale.CuratedRWAPublishedSplit{Label: "Spiko", ValueUSD: "1605012345.678"},
		timescale.CuratedRWAPublishedSplit{Label: "Realiz", ValueUSD: "558900000"},
	)
	with := getRWA(t, rwaCuratedServer(t, &stubCuratedReader{published: pub}))
	without := getRWA(t, rwaCuratedServer(t, &stubCuratedReader{published: publishedFixture()}))

	for name, pair := range map[string][2]any{
		"summary":   {with.Summary, without.Summary},
		"by_class":  {with.ByClass, without.ByClass},
		"by_issuer": {with.ByIssuer, without.ByIssuer},
		// Order, membership and both bases' money; the reference's own as_of is the request clock.
		"assets": {assetMoney(with.Assets), assetMoney(without.Assets)},
	} {
		if a, b := mustJSON(t, pair[0]), mustJSON(t, pair[1]); a != b {
			t.Errorf("%s changed when the curator's per-company figures were present:\nwith    %s\nwithout %s", name, a, b)
		}
	}

	p := with.Curated.Published
	if p == nil || len(p.ByCompany) != 2 {
		t.Fatalf("published = %+v, want two per-company rows", p)
	}
	spiko, realiz := p.ByCompany[0], p.ByCompany[1]
	if spiko.Company != "Spiko" || spiko.ValueUSD != "1605012345.68" || spiko.Match != v1.RWACuratedMatched || spiko.MatchReason == "" {
		t.Errorf("Spiko row = %+v, want the curator figure at 2dp, matched with its reviewed reason", spiko)
	}
	eutbl, ok := assetByContract(with, curatedAlsoVerifiedEUTBL)
	if !ok || eutbl.ReferenceValuation.ValueUSD == nil {
		t.Fatalf("the verified EUTBL row is missing or unvalued: %+v", eutbl)
	}
	if spiko.Verified == nil || spiko.Verified.Assets != 1 || derefStr(spiko.Verified.ValueUSD) != *eutbl.ReferenceValuation.ValueUSD {
		t.Errorf("Spiko verified = %+v, want the one verified Spiko contract's reference value %s", spiko.Verified, *eutbl.ReferenceValuation.ValueUSD)
	}
	if realiz.Company != "Realiz" || realiz.Match != v1.RWACuratedUnmatched || realiz.Verified != nil {
		t.Errorf("Realiz row = %+v, want unmatched with no verified figure", realiz)
	}
	// Subclass labels are the curator's vocabulary: no stable identity binds them, so none is matched.
	for _, s := range p.BySubclass {
		if s.Match != v1.RWACuratedUnmatched || s.MatchReason == "" {
			t.Errorf("subclass %+v: want unmatched with its reason", s)
		}
	}
	if p.ByCompanyExecutedAt == nil || !time.Time(*p.ByCompanyExecutedAt).Equal(publishedFixtureExecutedAt) || p.ByCompanyStale {
		t.Errorf("by_company provenance = %v stale=%v, want its own execution time and fresh", p.ByCompanyExecutedAt, p.ByCompanyStale)
	}
	if p.Source != "dune query 6961845 / 6961847 / 6961846" {
		t.Errorf("source = %q, want all three queries named", p.Source)
	}
	urls := map[string]string{}
	for _, s := range p.Sources {
		urls[s.Series] = s.URL
	}
	if urls["by_company"] != "https://dune.com/queries/6961846" || urls["by_subclass"] != "https://dune.com/queries/6961847" ||
		urls["monthly_total"] != "https://dune.com/queries/6961845" {
		t.Errorf("sources = %+v, want each series' query URL", p.Sources)
	}
}

// Two stored labels folding to one company would set one verified figure beside two curator rows: the split is withheld
// under its reason, never served with either row.
func TestRWACuratedByCompany_CaseOnlyLabelsWithholdTheSplit(t *testing.T) {
	p := getRWA(t, rwaCuratedServer(t, &stubCuratedReader{published: publishedWithCompanies(publishedFixtureExecutedAt,
		timescale.CuratedRWAPublishedSplit{Label: "Spiko", ValueUSD: "1600000000"},
		timescale.CuratedRWAPublishedSplit{Label: "spiko ", ValueUSD: "5000000"},
	)})).Curated.Published
	if p == nil || len(p.ByCompany) != 0 || p.ByCompanyUnavailable != v1.RWACuratedSplitDuplicateLabels || p.ByCompanyExecutedAt != nil {
		t.Errorf("case-only duplicate labels: %+v, want the split withheld as %q", p, v1.RWACuratedSplitDuplicateLabels)
	}
}

// Missing per-company data is absent with a named reason, never zeros; an old execution is stale, then withheld.
func TestRWACuratedByCompany_AbsentNotZeroAndAgesOut(t *testing.T) {
	now := time.Now().UTC()
	none := getRWA(t, rwaCuratedServer(t, &stubCuratedReader{published: publishedFixture()})).Curated.Published
	if none == nil || len(none.ByCompany) != 0 || none.ByCompanyUnavailable != v1.RWACuratedSplitNotPublished || none.ByCompanyExecutedAt != nil {
		t.Errorf("no company rows: %+v, want an empty split named %q", none, v1.RWACuratedSplitNotPublished)
	}

	stale := getRWA(t, rwaCuratedServer(t, &stubCuratedReader{published: publishedWithCompanies(now.Add(-60*time.Hour),
		timescale.CuratedRWAPublishedSplit{Label: "Ondo", ValueUSD: "535600000"})})).Curated.Published
	if stale == nil || len(stale.ByCompany) != 1 || !stale.ByCompanyStale {
		t.Fatalf("60h-old company split: %+v, want served and by_company_stale", stale)
	}
	// Matched, but the verified set holds nothing for Ondo here: the figure beside it is absent, not "0.00".
	if v := stale.ByCompany[0].Verified; stale.ByCompany[0].Match != v1.RWACuratedMatched || v == nil || v.Assets != 0 || v.ValueUSD != nil {
		t.Errorf("Ondo verified = %+v, want matched with zero assets and no value", v)
	}

	gone := getRWA(t, rwaCuratedServer(t, &stubCuratedReader{published: publishedWithCompanies(now.Add(-8*24*time.Hour),
		timescale.CuratedRWAPublishedSplit{Label: "Ondo", ValueUSD: "535600000"})})).Curated.Published
	if gone == nil || len(gone.ByCompany) != 0 || gone.ByCompanyUnavailable != v1.RWACuratedSplitTooOld {
		t.Errorf("8-day-old company split: %+v, want withheld as %q", gone, v1.RWACuratedSplitTooOld)
	}
}
