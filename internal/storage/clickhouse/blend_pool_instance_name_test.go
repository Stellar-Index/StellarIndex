package clickhouse

import (
	_ "embed"
	"strings"
	"testing"

	"github.com/stellar/go-stellar-sdk/xdr"
)

// blend_pool_instance_yieldblox.tsv is the lake's instance entry (key_xdr, ledger_seq, entry_xdr) of the Pool Factory V2 pool
// CCCCIQSD… at ledger 64,432,712; its storage carries Symbol("Name") → String("YieldBlox").
//
//go:embed testdata/blend_pool_instance_yieldblox.tsv
var yieldBloxInstanceTSV string

func TestPoolInstanceFromStorage_DecodesRealV2Name(t *testing.T) {
	cols := strings.Split(strings.TrimSpace(yieldBloxInstanceTSV), "\t")
	if len(cols) != 3 {
		t.Fatalf("fixture has %d columns, want 3", len(cols))
	}
	val, ledger, ok := contractDataEntry(cols[2])
	if !ok || ledger != 64_432_712 {
		t.Fatalf("contractDataEntry: ok=%v ledger=%d", ok, ledger)
	}
	got, ok := poolInstanceFromStorage(val)
	if !ok {
		t.Fatal("real YieldBlox instance did not decode")
	}
	if got.Name != "YieldBlox" {
		t.Errorf("Name = %q, want %q", got.Name, "YieldBlox")
	}
	if got.Config.Status != 3 || got.Backstop == "" || got.Admin == "" {
		t.Errorf("instance = %+v, want status 3 (on_ice) with admin and backstop", got)
	}
}

func TestPoolInstanceFromStorage_NameAbsentOrUntyped(t *testing.T) {
	withName := func(v xdr.ScVal) xdr.ScVal {
		inst := poolInstanceVal(t, v2PoolConfigMap(t))
		*inst.Instance.Storage = append(*inst.Instance.Storage, xdr.ScMapEntry{Key: testSym("Name"), Val: v})
		return inst
	}
	str := xdr.ScString("Main Pool")
	for _, tc := range []struct {
		desc string
		val  xdr.ScVal
		want string
	}{
		{"absent", poolInstanceVal(t, v2PoolConfigMap(t)), ""},
		{"V2 String", withName(xdr.ScVal{Type: xdr.ScValTypeScvString, Str: &str}), "Main Pool"},
		{"V1 Symbol", withName(testSym("Fixed_XLM")), "Fixed_XLM"},
		{"non-string", withName(testU32(7)), ""},
	} {
		got, ok := poolInstanceFromStorage(tc.val)
		if !ok {
			t.Errorf("%s: a Name entry must not fail the instance decode", tc.desc)
		}
		if got.Name != tc.want {
			t.Errorf("%s: Name = %q, want %q", tc.desc, got.Name, tc.want)
		}
	}
}
