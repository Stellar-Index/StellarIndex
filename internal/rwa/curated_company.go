// Copyright (c) 2026 Stellar Index contributors.
// SPDX-License-Identifier: Apache-2.0

package rwa

import "strings"

// CuratedCompanyMatch binds one curator company label, matched exactly, to the issuer accounts and contracts this index
// verifies for that company. The curator publishes a name and no address, so the binding is a reviewed table, never a name
// search; a label absent here is served unmatched with no verified figure beside it.
type CuratedCompanyMatch struct {
	Label     string
	Issuers   []string
	Contracts []string
	Reason    string
}

// The labels are the curator's own, as its dashboard prints them per company
// (docs/methodology/rwa-coverage-reconciliation.md); each identity is one this tree already binds on its own evidence.
var curatedCompanyMatches = []CuratedCompanyMatch{
	{
		Label: "Spiko",
		Contracts: []string{
			spikoEUTBL, spikoUSTBL, spikoUKTBL, spikoEurUSTBL, spikoEurUKTBL,
			spikoEurSAFO, spikoSAFO, spikoGbpSAFO, spikoChfSAFO,
		},
		Reason: "the nine Spiko share-class contracts bound in contractInstruments from the issuer's published contract list",
	},
	{
		Label:   "Ondo",
		Issuers: []string{ondoIssuer},
		Reason:  "the USDY issuer account bound in instrumentBindings, attributed to Ondo by the curated account directory",
	},
	{
		Label:   "Etherfuse",
		Issuers: []string{etherfuseIssuer},
		Reason:  "the Stablebond issuer account bound in instrumentBindings, attributed to Etherfuse by the curated account directory",
	},
	{
		Label:   "Franklin Templeton",
		Issuers: []string{franklinTempletonIssuer, franklinLuxIBIssuer, franklinLuxABIssuer},
		Reason:  "the BENJI issuer in instrumentBindings and the two OnChain Liquidity Fund issuers in constantNAVBindings, each bound by the SEP-1 at franklintempleton.com",
	},
	{
		Label:   "WisdomTree",
		Issuers: fundNAVIssuers(),
		Reason:  "the fund issuer accounts in fundNAVBindings, each declared by the SEP-1 at stellar.wisdomtree.com",
	},
	{
		Label:     "Matrixdock",
		Contracts: []string{matrixdockXAUM},
		Reason:    "the XAUm contract bound in contractInstruments from the matrixdock.com product page",
	},
	{
		Label:     "Centrifuge",
		Contracts: []string{centrifugeDeJTRSY, centrifugeDeJAAA},
		Reason:    "the two deRWA contracts bound in contractInstruments from centrifuge.io's SEP-1 contract fields",
	},
}

// CuratedCompanyMatchFor returns the reviewed binding for a curator label; only surrounding space is folded.
func CuratedCompanyMatchFor(label string) (CuratedCompanyMatch, bool) {
	label = strings.TrimSpace(label)
	for _, m := range curatedCompanyMatches {
		if m.Label == label {
			return m, true
		}
	}
	return CuratedCompanyMatch{}, false
}

// CuratedCompanyMatches returns the reviewed table, for audit.
func CuratedCompanyMatches() []CuratedCompanyMatch {
	return append([]CuratedCompanyMatch(nil), curatedCompanyMatches...)
}

func fundNAVIssuers() []string {
	out := make([]string, 0, len(fundNAVBindings))
	seen := make(map[string]struct{}, len(fundNAVBindings))
	for _, b := range fundNAVBindings {
		if _, ok := seen[b.Issuer]; ok {
			continue
		}
		seen[b.Issuer] = struct{}{}
		out = append(out, b.Issuer)
	}
	return out
}
