package clickhouse

import (
	"testing"

	"github.com/stellar/go-stellar-sdk/xdr"

	"github.com/Stellar-Index/StellarIndex/internal/sources/blend"
)

// The backstops' Backfill entries as the lake holds them (stellar.ledger_entries_current): v2.1 written true at ledger
// 64,793,964, V2 false since its emitter swap at 57,467,326.
const (
	backfillKeyV21   = "AAAABgAAAAGlwGeuiz1VremaaFi29gsO5219sc8Xr1liFk33I2QKdwAAAA8AAAAIQmFja2ZpbGwAAAAB"
	backfillEntryV21 = "A9ytbAAAAAYAAAAAAAAAAaXAZ66LPVWt6ZpoWLb2Cw7nbX2xzxevWWIWTfcjZAp3AAAADwAAAAhCYWNrZmlsbAAAAAEAAAAAAAAAAQAAAAA="
	backfillKeyV2    = "AAAABgAAAAEhCPZWDdSDZU8ORn2pnTQ6ak3qD9ICiQ1eQi7a70qibQAAAA8AAAAIQmFja2ZpbGwAAAAB"
	backfillEntryV2  = "A2zhvgAAAAYAAAAAAAAAASEI9lYN1INlTw5GfamdNDpqTeoP0gKJDV5CLtrvSqJtAAAADwAAAAhCYWNrZmlsbAAAAAEAAAAAAAAAAAAAAAA="
)

// TestEmissions_ReadsTheBackstopBackfillFlag pins that the reader builds the backstop's real Backfill key and decodes the
// real entries: v2.1 is in backfill (its emissions are unfunded credit), V2 is not.
func TestEmissions_ReadsTheBackstopBackfillFlag(t *testing.T) {
	for _, tc := range []struct {
		backstop, key, entry string
		want                 bool
	}{
		{blend.MainnetBackstopV21, backfillKeyV21, backfillEntryV21, true},
		{blend.MainnetBackstop, backfillKeyV2, backfillEntryV2, false},
	} {
		st := LendingEmissionsState{Instance: &PoolInstance{Backstop: tc.backstop}, ReserveList: []string{}}
		refs, err := emissionStreamKeys(mustContractID(t, blend.MainnetPoolV21Fixed), st, false)
		if err != nil {
			t.Fatal(err)
		}
		if refs[tc.key].kind != emisKindBackfill {
			t.Fatalf("%s: lake Backfill key not built; refs = %+v", tc.backstop, refs)
		}
		v, ok := contractDataValue(tc.entry)
		if !ok {
			t.Fatalf("%s: entry does not decode", tc.backstop)
		}
		assembleEmissionStreams(&st, map[string]xdr.ScVal{tc.key: v}, nil, refs)
		if st.BackstopBackfill == nil || *st.BackstopBackfill != tc.want {
			t.Errorf("%s: BackstopBackfill = %v, want %v", tc.backstop, st.BackstopBackfill, tc.want)
		}
	}
	// No entry read: unknown, never a guessed false.
	st := LendingEmissionsState{Instance: &PoolInstance{Backstop: blend.MainnetBackstopV21}}
	assembleEmissionStreams(&st, nil, nil, nil)
	if st.BackstopBackfill != nil {
		t.Errorf("unread Backfill = %v, want nil", *st.BackstopBackfill)
	}
}

// TestLendingPrefixes_CaptureBlendBackfillFlag pins that lending_state_hourly captures each Blend backstop's real Backfill
// key exactly, so a past day's funding is read from the flag in force then; BLNT's backstop has no such flag.
func TestLendingPrefixes_CaptureBlendBackfillFlag(t *testing.T) {
	ps, err := LendingPrefixes([]LendingContract{
		{ID: blend.MainnetBackstop, Protocol: LendingBlendV2, Backstop: true},
		{ID: blend.MainnetBackstopV21, Protocol: LendingBlendV2, Backstop: true},
		{ID: "CAHCUKBPTW5DR5RNXOHCTJD5U76A6EEZXYZAQFRQEEQRXQ3CRUZ6Z3MO", Protocol: LendingBLNT, Backstop: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]string{backfillKeyV2: blend.MainnetBackstop, backfillKeyV21: blend.MainnetBackstopV21} {
		if got := matchingKeys(ps, key); len(got) != 1 || got[0] != want+"/"+emisKindBackfill {
			t.Errorf("%s Backfill key matched %v", want, got)
		}
	}
	n := 0
	for _, p := range ps {
		if p.Key == emisKindBackfill {
			n++
		}
	}
	if n != 2 {
		t.Errorf("%d Backfill prefixes, want one per Blend backstop", n)
	}
	if v := backfillFlag(backfillEntryV21); v == nil || !*v {
		t.Errorf("v2.1 entry = %v, want true", v)
	}
	if v := backfillFlag(backfillEntryV2); v == nil || *v {
		t.Errorf("V2 entry = %v, want false", v)
	}
	if v := backfillFlag(""); v != nil {
		t.Errorf("a removal = %v, want unknown", *v)
	}
}
