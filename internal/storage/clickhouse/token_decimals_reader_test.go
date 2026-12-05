package clickhouse

import (
	"testing"

	"github.com/stellar/go-stellar-sdk/xdr"
)

// mkInstanceEntry builds a base64 contract-instance LedgerEntry whose
// storage carries a token-sdk METADATA map with the given decimal value
// (omitted entirely when withMetadata is false).
func mkInstanceEntry(t *testing.T, withMetadata bool, decimal uint32) string {
	t.Helper()
	var storage xdr.ScMap
	if withMetadata {
		metaSym := xdr.ScSymbol("METADATA")
		decSym := xdr.ScSymbol("decimal")
		nameSym := xdr.ScSymbol("name")
		name := xdr.ScString("Test Token")
		dec := xdr.Uint32(decimal)
		inner := xdr.ScMap{
			{
				Key: xdr.ScVal{Type: xdr.ScValTypeScvSymbol, Sym: &decSym},
				Val: xdr.ScVal{Type: xdr.ScValTypeScvU32, U32: &dec},
			},
			{
				Key: xdr.ScVal{Type: xdr.ScValTypeScvSymbol, Sym: &nameSym},
				Val: xdr.ScVal{Type: xdr.ScValTypeScvString, Str: &name},
			},
		}
		innerPtr := &inner
		storage = xdr.ScMap{{
			Key: xdr.ScVal{Type: xdr.ScValTypeScvSymbol, Sym: &metaSym},
			Val: xdr.ScVal{Type: xdr.ScValTypeScvMap, Map: &innerPtr},
		}}
	}
	inst := xdr.ScContractInstance{
		Executable: xdr.ContractExecutable{Type: xdr.ContractExecutableTypeContractExecutableWasm, WasmHash: &xdr.Hash{1}},
		Storage:    &storage,
	}
	var cid xdr.ContractId
	cid[0] = 0xAB
	entry := xdr.LedgerEntry{
		Data: xdr.LedgerEntryData{
			Type: xdr.LedgerEntryTypeContractData,
			ContractData: &xdr.ContractDataEntry{
				Contract:   xdr.ScAddress{Type: xdr.ScAddressTypeScAddressTypeContract, ContractId: &cid},
				Key:        xdr.ScVal{Type: xdr.ScValTypeScvLedgerKeyContractInstance},
				Durability: xdr.ContractDataDurabilityPersistent,
				Val:        xdr.ScVal{Type: xdr.ScValTypeScvContractInstance, Instance: &inst},
			},
		},
	}
	b64, err := xdr.MarshalBase64(entry)
	if err != nil {
		t.Fatalf("marshal instance entry: %v", err)
	}
	return b64
}

func TestDecimalsFromInstanceEntry(t *testing.T) {
	cases := []struct {
		name   string
		b64    string
		want   uint32
		wantOK bool
	}{
		{"token-sdk metadata decimal=18", mkInstanceEntry(t, true, 18), 18, true},
		{"sac-style decimal=7", mkInstanceEntry(t, true, 7), 7, true},
		{"zero decimals is a valid declaration", mkInstanceEntry(t, true, 0), 0, true},
		{"no METADATA map → not derivable", mkInstanceEntry(t, false, 0), 0, false},
		{"insane declaration rejected", mkInstanceEntry(t, true, maxSaneTokenDecimals+1), 0, false},
		{"garbage b64", "not-xdr", 0, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := decimalsFromInstanceEntry(tc.b64)
			if got != tc.want || ok != tc.wantOK {
				t.Fatalf("decimalsFromInstanceEntry = (%d, %v), want (%d, %v)", got, ok, tc.want, tc.wantOK)
			}
		})
	}
}

// mkInstanceEntryKeys builds a base64 contract-instance LedgerEntry whose
// METADATA map declares the scale under each of the given keys. It is the
// general form of [mkInstanceEntry], which fixes the key at `decimal`.
func mkInstanceEntryKeys(t *testing.T, decls map[string]uint32) string {
	t.Helper()
	metaSym := xdr.ScSymbol("METADATA")
	inner := xdr.ScMap{}
	// Sorted so the encoded map is stable between runs; the decoder must
	// not depend on the order either way.
	for _, k := range []string{"decimal", "decimals"} {
		v, ok := decls[k]
		if !ok {
			continue
		}
		sym := xdr.ScSymbol(k)
		u := xdr.Uint32(v)
		inner = append(inner, xdr.ScMapEntry{
			Key: xdr.ScVal{Type: xdr.ScValTypeScvSymbol, Sym: &sym},
			Val: xdr.ScVal{Type: xdr.ScValTypeScvU32, U32: &u},
		})
	}
	innerPtr := &inner
	storage := xdr.ScMap{{
		Key: xdr.ScVal{Type: xdr.ScValTypeScvSymbol, Sym: &metaSym},
		Val: xdr.ScVal{Type: xdr.ScValTypeScvMap, Map: &innerPtr},
	}}
	inst := xdr.ScContractInstance{
		Executable: xdr.ContractExecutable{Type: xdr.ContractExecutableTypeContractExecutableWasm, WasmHash: &xdr.Hash{1}},
		Storage:    &storage,
	}
	var cid xdr.ContractId
	cid[0] = 0xAB
	entry := xdr.LedgerEntry{
		Data: xdr.LedgerEntryData{
			Type: xdr.LedgerEntryTypeContractData,
			ContractData: &xdr.ContractDataEntry{
				Contract:   xdr.ScAddress{Type: xdr.ScAddressTypeScAddressTypeContract, ContractId: &cid},
				Key:        xdr.ScVal{Type: xdr.ScValTypeScvLedgerKeyContractInstance},
				Durability: xdr.ContractDataDurabilityPersistent,
				Val:        xdr.ScVal{Type: xdr.ScValTypeScvContractInstance, Instance: &inst},
			},
		},
	}
	b64, err := xdr.MarshalBase64(entry)
	if err != nil {
		t.Fatalf("marshal instance entry: %v", err)
	}
	return b64
}

// TestDecimalsFromInstanceEntry_ReadsBothSpellings pins a money bug: the token SDK names the field `decimal`
// but many SEP-41 tokens spell it `decimals`; missing one makes callers keep a hardcoded 7, and a 5-decimals
// RWA token then publishes one hundredth of its capitalisation.
func TestDecimalsFromInstanceEntry_ReadsBothSpellings(t *testing.T) {
	for _, tc := range []struct {
		name  string
		decls map[string]uint32
		want  uint32
		ok    bool
	}{
		// The soroban-token-sdk spelling — SACs and SDK builds.
		{"sdk spelling", map[string]uint32{"decimal": 7}, 7, true},
		// The hand-written spelling. Ten of the seventeen measured
		// contracts, including both admitted T-Bill funds at 5.
		{"plural spelling", map[string]uint32{"decimals": 5}, 5, true},
		// An 18-decimal token really is in that population. Read at the
		// caller's default of 7 it would publish eleven orders of
		// magnitude too much.
		{"eighteen decimals", map[string]uint32{"decimals": 18}, 18, true},
		{"zero is a scale", map[string]uint32{"decimals": 0}, 0, true},
		// Both, agreeing: one declaration, said twice.
		{"both agreeing", map[string]uint32{"decimal": 6, "decimals": 6}, 6, true},
		// Both, DISAGREEING: the contract has not told us its scale. Refused rather than resolved by preference,
		// since picking one of two contradictory declarations would invent an exponent for a money figure.
		{"both disagreeing", map[string]uint32{"decimal": 7, "decimals": 5}, 0, false},
		// Present but out of bounds under either spelling: the contract
		// answered and the answer was not a scale, so the other key is
		// not consulted as a fallback.
		{"plural out of bounds", map[string]uint32{"decimals": maxSaneTokenDecimals + 1}, 0, false},
		{"sdk out of bounds", map[string]uint32{"decimal": maxSaneTokenDecimals + 1}, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := decimalsFromInstanceEntry(mkInstanceEntryKeys(t, tc.decls))
			if ok != tc.ok {
				t.Fatalf("ok = %v, want %v (got %d)", ok, tc.ok, got)
			}
			if ok && got != tc.want {
				t.Errorf("decimals = %d, want %d", got, tc.want)
			}
		})
	}
}

// TestDecimalsFromInstanceEntry_NoScaleIsNotZero keeps unknown distinct from 0: a METADATA map with no scale
// is unknown, and a caller told 0 would divide by 10^0 and publish raw smallest-unit counts as token amounts.
func TestDecimalsFromInstanceEntry_NoScaleIsNotZero(t *testing.T) {
	if got, ok := decimalsFromInstanceEntry(mkInstanceEntryKeys(t, map[string]uint32{})); ok {
		t.Errorf("a METADATA map declaring no scale answered %d", got)
	}
}

// mkVariantMetaEntry is an instance whose metadata map sits under a single-element Vec key, as a Rust enum variant derives to.
func mkVariantMetaEntry(t *testing.T, variant string, extra *xdr.ScMapEntry) string {
	t.Helper()
	variantSym, decSym, nameSym, symSym := xdr.ScSymbol(variant), xdr.ScSymbol("decimals"), xdr.ScSymbol("name"), xdr.ScSymbol("symbol")
	dec, name, sym := xdr.Uint32(8), xdr.ScString("Bitcoin"), xdr.ScString("BTC")
	inner := &xdr.ScMap{
		{Key: xdr.ScVal{Type: xdr.ScValTypeScvSymbol, Sym: &decSym}, Val: xdr.ScVal{Type: xdr.ScValTypeScvU32, U32: &dec}},
		{Key: xdr.ScVal{Type: xdr.ScValTypeScvSymbol, Sym: &nameSym}, Val: xdr.ScVal{Type: xdr.ScValTypeScvString, Str: &name}},
		{Key: xdr.ScVal{Type: xdr.ScValTypeScvSymbol, Sym: &symSym}, Val: xdr.ScVal{Type: xdr.ScValTypeScvString, Str: &sym}},
	}
	keyVec := &xdr.ScVec{{Type: xdr.ScValTypeScvSymbol, Sym: &variantSym}}
	storage := xdr.ScMap{{Key: xdr.ScVal{Type: xdr.ScValTypeScvVec, Vec: &keyVec}, Val: xdr.ScVal{Type: xdr.ScValTypeScvMap, Map: &inner}}}
	if extra != nil {
		storage = append(storage, *extra)
	}
	inst := xdr.ScContractInstance{
		Executable: xdr.ContractExecutable{Type: xdr.ContractExecutableTypeContractExecutableWasm, WasmHash: &xdr.Hash{1}},
		Storage:    &storage,
	}
	var cid xdr.ContractId
	entry := xdr.LedgerEntry{Data: xdr.LedgerEntryData{
		Type: xdr.LedgerEntryTypeContractData,
		ContractData: &xdr.ContractDataEntry{
			Contract:   xdr.ScAddress{Type: xdr.ScAddressTypeScAddressTypeContract, ContractId: &cid},
			Key:        xdr.ScVal{Type: xdr.ScValTypeScvLedgerKeyContractInstance},
			Durability: xdr.ContractDataDurabilityPersistent,
			Val:        xdr.ScVal{Type: xdr.ScValTypeScvContractInstance, Instance: &inst},
		},
	}}
	b64, err := xdr.MarshalBase64(entry)
	if err != nil {
		t.Fatalf("marshal instance entry: %v", err)
	}
	return b64
}

// TestDecimalsFromInstanceEntry_ReadsVariantMeta pins the bridged-token layout: the map under the enum-variant key `Meta` declares the
// scale. Read at the default 7, an 8-decimal token's price is off by ten.
func TestDecimalsFromInstanceEntry_ReadsVariantMeta(t *testing.T) {
	if got, ok := decimalsFromInstanceEntry(mkVariantMetaEntry(t, "Meta", nil)); !ok || got != 8 {
		t.Fatalf("Meta variant: decimals = %d, ok = %v; want 8, true", got, ok)
	}
	// The pair display path reads the same map for the name and symbol.
	if m, ok := displayMetaFromInstanceEntry(mkVariantMetaEntry(t, "Meta", nil)); !ok || m.Symbol != "BTC" || m.Name != "Bitcoin" || m.Decimals != 8 {
		t.Fatalf("Meta variant display = %+v, ok = %v; want BTC / Bitcoin / 8", m, ok)
	}
	if got, ok := decimalsFromInstanceEntry(mkVariantMetaEntry(t, "Other", nil)); ok {
		t.Fatalf("an unlisted variant key declared a scale: %d", got)
	}
	// A METADATA map that disagrees with Meta: refused, not resolved by preference.
	metaSym, decSym := xdr.ScSymbol("METADATA"), xdr.ScSymbol("decimal")
	dec := xdr.Uint32(7)
	inner := &xdr.ScMap{{Key: xdr.ScVal{Type: xdr.ScValTypeScvSymbol, Sym: &decSym}, Val: xdr.ScVal{Type: xdr.ScValTypeScvU32, U32: &dec}}}
	clash := xdr.ScMapEntry{Key: xdr.ScVal{Type: xdr.ScValTypeScvSymbol, Sym: &metaSym}, Val: xdr.ScVal{Type: xdr.ScValTypeScvMap, Map: &inner}}
	if got, ok := decimalsFromInstanceEntry(mkVariantMetaEntry(t, "Meta", &clash)); ok {
		t.Fatalf("disagreeing METADATA and Meta declared a scale: %d", got)
	}
}
