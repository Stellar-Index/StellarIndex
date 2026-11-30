// Copyright (c) 2026 Stellar Index contributors.
// SPDX-License-Identifier: Apache-2.0

package rwa

import (
	"testing"

	"github.com/stellar/go-stellar-sdk/strkey"
)

// Every reviewed row names its evidence and only well-formed identities, and no identity is credited to two companies:
// one verified figure must never be set beside two curator rows.
func TestCuratedCompanyMatches_AreReviewedIdentities(t *testing.T) {
	boundTo := map[string]string{}
	labels := map[string]bool{}
	for _, m := range CuratedCompanyMatches() {
		if m.Label == "" || m.Reason == "" {
			t.Errorf("row %+v: a label and a reason are required", m)
		}
		if labels[m.Label] {
			t.Errorf("label %q appears twice", m.Label)
		}
		labels[m.Label] = true
		if len(m.Issuers)+len(m.Contracts) == 0 {
			t.Errorf("%s: binds no identity", m.Label)
		}
		for _, g := range m.Issuers {
			if !strkey.IsValidEd25519PublicKey(g) {
				t.Errorf("%s: issuer %q is not a valid G-strkey", m.Label, g)
			}
		}
		for _, c := range m.Contracts {
			if _, err := strkey.Decode(strkey.VersionByteContract, c); err != nil {
				t.Errorf("%s: contract %q is not a valid C-strkey: %v", m.Label, c, err)
			}
		}
		for _, id := range append(append([]string(nil), m.Issuers...), m.Contracts...) {
			if prev, ok := boundTo[id]; ok {
				t.Errorf("%s is bound to both %s and %s", id, prev, m.Label)
			}
			boundTo[id] = m.Label
		}
	}
}

// A label is matched exactly: a near-spelling is unmatched, not fuzzily joined.
func TestCuratedCompanyMatchFor_IsExact(t *testing.T) {
	if m, ok := CuratedCompanyMatchFor(" Spiko "); !ok || len(m.Contracts) != 9 {
		t.Errorf("Spiko = %+v, %v; want the nine bound share classes", m, ok)
	}
	for _, near := range []string{"spiko", "Spiko SAS", "Franklin", "Realiz", ""} {
		if _, ok := CuratedCompanyMatchFor(near); ok {
			t.Errorf("%q matched; only an exact reviewed label may", near)
		}
	}
}
