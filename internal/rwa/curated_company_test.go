// Copyright (c) 2026 Stellar Index contributors.
// SPDX-License-Identifier: Apache-2.0

package rwa

import (
	"testing"

	"github.com/stellar/go-stellar-sdk/strkey"
)

// Every reviewed row names its evidence, its accepted labels and only well-formed identities; no label (case-folded) and
// no identity belongs to two rows, so one verified figure is never set beside two curator rows.
func TestCuratedCompanyMatches_AreReviewedIdentities(t *testing.T) {
	boundTo := map[string]string{}
	labelRow := map[string]string{}
	for _, m := range CuratedCompanyMatches() {
		if len(m.Labels) == 0 || m.Reason == "" {
			t.Errorf("row %+v: accepted labels and a reason are required", m)
			continue
		}
		name := m.Labels[0]
		for _, l := range m.Labels {
			key := curatedCompanyLabelKey(l)
			if key == "" {
				t.Errorf("%s: empty accepted label", name)
			}
			if prev, ok := labelRow[key]; ok {
				t.Errorf("label %q is accepted by both %s and %s", l, prev, name)
			}
			labelRow[key] = name
		}
		if len(m.Issuers)+len(m.Contracts) == 0 {
			t.Errorf("%s: binds no identity", name)
		}
		for _, g := range m.Issuers {
			if !strkey.IsValidEd25519PublicKey(g) {
				t.Errorf("%s: issuer %q is not a valid G-strkey", name, g)
			}
		}
		for _, c := range m.Contracts {
			if _, err := strkey.Decode(strkey.VersionByteContract, c); err != nil {
				t.Errorf("%s: contract %q is not a valid C-strkey: %v", name, c, err)
			}
		}
		for _, id := range append(append([]string(nil), m.Issuers...), m.Contracts...) {
			if prev, ok := boundTo[id]; ok {
				t.Errorf("%s is bound to both %s and %s", id, prev, name)
			}
			boundTo[id] = name
		}
	}
}

// Each accepted label resolves, short or full form, after trimming and case-folding only.
func TestCuratedCompanyMatchFor_AcceptedLabels(t *testing.T) {
	for label, wantIdentity := range map[string]string{
		"Spiko":              spikoEUTBL,
		" spiko ":            spikoEUTBL,
		"Franklin":           franklinTempletonIssuer,
		"Franklin Templeton": franklinTempletonIssuer,
		"FRANKLIN TEMPLETON": franklinTempletonIssuer,
		"Ondo":               ondoIssuer,
	} {
		m, ok := CuratedCompanyMatchFor(label)
		if !ok {
			t.Errorf("%q: unmatched, want the reviewed row", label)
			continue
		}
		found := false
		for _, id := range append(append([]string(nil), m.Issuers...), m.Contracts...) {
			found = found || id == wantIdentity
		}
		if !found {
			t.Errorf("%q matched %v, want the row binding %s", label, m.Labels, wantIdentity)
		}
	}
}

// A label the table does not list stays unmatched: no substring, prefix or fuzzy match, and no binding for a company
// whose identities this tree does not bind.
func TestCuratedCompanyMatchFor_UnknownStaysUnmatched(t *testing.T) {
	for _, label := range []string{
		"Tradable", "Realiz", "Spiko SAS", "Franklin Templeton Investments", "Frank", "Templeton", "Ondo Finance", "", "  ",
	} {
		if m, ok := CuratedCompanyMatchFor(label); ok {
			t.Errorf("%q matched %v; only a listed label may", label, m.Labels)
		}
	}
}
