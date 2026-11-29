package pyth_onchain

import (
	"encoding/json"
	"errors"
	"math"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stellar/go-stellar-sdk/xdr"

	"github.com/Stellar-Index/StellarIndex/internal/events"
	"github.com/Stellar-Index/StellarIndex/internal/obs"
	"github.com/Stellar-Index/StellarIndex/internal/sources/sorobanevents"
)

const fixtureWASM = "54eabcc15174841d9174bd995463690f906d53a4a148c6b9090dd99803693a44"

type fixtureRow struct {
	Ledger           uint32   `json:"ledger"`
	LedgerClosedAt   string   `json:"ledger_closed_at"`
	TxHash           string   `json:"tx_hash"`
	OpIndex          int      `json:"op_index"`
	EventIndex       int      `json:"event_index"`
	InSuccessfulCall bool     `json:"in_successful_call"`
	Topics           []string `json:"topics"`
	Value            string   `json:"value"`
}

func loadFixture(t *testing.T) []events.Event {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("../../../test/fixtures/pyth_onchain", fixtureWASM, "events.json"))
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		ContractID string       `json:"contract_id"`
		Events     []fixtureRow `json:"events"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	out := make([]events.Event, 0, len(doc.Events))
	for _, r := range doc.Events {
		ev := events.Event{
			Type: "contract", Ledger: r.Ledger, LedgerClosedAt: r.LedgerClosedAt, ContractID: doc.ContractID,
			TxHash: r.TxHash, OperationIndex: r.OpIndex, EventIndex: r.EventIndex,
			InSuccessfulContractCall: r.InSuccessfulCall, Topic: r.Topics, Value: r.Value,
		}
		if classify(&ev) {
			// The captured rows carry no op_args_xdr; these are the definitions the pushes name (XLM spot, USDC spot).
			ev.OpArgs = pushArgs(t, def("PythLazer", 23), def("PythLazer", 7))
		}
		out = append(out, ev)
	}
	return out
}

func TestDecoder_VariantFromCallDefinitions(t *testing.T) {
	xlm := tuple(23, 12284417, 8, 1795911761, false)
	xlmEMA := tuple(23, 12290000, 8, 1795911761, true)
	usdc := tuple(7, 99986911, 8, 1795911761, false)
	cases := []struct {
		name    string
		members []xdr.ScVal
		defs    []xdr.ScVal
		assets  []string
		wantErr error
	}{
		{"EMA only", []xdr.ScVal{xlmEMA}, []xdr.ScVal{def("PythLazerEma", 23)}, []string{"raw:pyth-lazer-ema:23"}, nil},
		{
			"spot and EMA, none skipped",
			[]xdr.ScVal{xlm, xlmEMA},
			[]xdr.ScVal{def("PythLazer", 23), def("PythLazerEma", 23)},
			[]string{"crypto:XLM", "raw:pyth-lazer-ema:23"},
			nil,
		},
		{
			"spot and EMA, one skipped",
			[]xdr.ScVal{xlm, usdc},
			[]xdr.ScVal{def("PythLazer", 23), def("PythLazerEma", 23), def("PythLazer", 7)},
			nil, ErrAmbiguousVariant,
		},
		{"undeclared feed", []xdr.ScVal{usdc}, []xdr.ScVal{def("PythLazer", 23)}, nil, ErrUndeclaredMember},
		{"same feed twice", []xdr.ScVal{xlm, xlm}, []xdr.ScVal{def("PythLazer", 23)}, nil, ErrDuplicateMember},
		{"non-feed definitions ignored", []xdr.ScVal{usdc}, []xdr.ScVal{vec(sym("Twap"), u32(1)), def("PythLazer", 7)}, []string{"crypto:USDC"}, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ev := pushEvent(t, tc.members...)
			ev.OpArgs = pushArgs(t, tc.defs...)
			out, err := NewDecoder().Decode(ev)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("err = %v, want %v", err, tc.wantErr)
				}
				return
			}
			if err != nil || len(out) != len(tc.assets) {
				t.Fatalf("out=%d err=%v, want %d rows", len(out), err, len(tc.assets))
			}
			for i, a := range tc.assets {
				u := out[i].(UpdateEvent).Update
				if u.Asset.String() != a || u.Quote.String() != "fiat:USD" {
					t.Errorf("row %d = %s/%s, want %s/fiat:USD", i, u.Asset, u.Quote, a)
				}
			}
		})
	}
}

func TestDecoder_RefusesPushWithoutCallArgs(t *testing.T) {
	ev := pushEvent(t, tuple(23, 12284417, 8, 1795911761, false))
	ev.OpArgs = nil
	if _, err := NewDecoder().Decode(ev); !errors.Is(err, ErrMissingOpArgs) {
		t.Fatalf("err = %v, want ErrMissingOpArgs", err)
	}
	ev.OpArgs = pushArgs(t, def("PythLazer", 23))[:2]
	if _, err := NewDecoder().Decode(ev); !errors.Is(err, ErrMalformedPayload) {
		t.Fatalf("two args: err = %v, want ErrMalformedPayload", err)
	}
}

// The projector's Postgres path: Capture to soroban_events, then Reconstruct, then decode.
func TestDecoder_DecodesThroughSorobanEventsReconstruct(t *testing.T) {
	var decoded int
	for _, ev := range loadFixture(t) {
		row, err := sorobanevents.Capture(ev)
		if err != nil {
			t.Fatal(err)
		}
		back, err := sorobanevents.Reconstruct(row)
		if err != nil {
			t.Fatal(err)
		}
		out, err := NewDecoder().Decode(back)
		if err != nil {
			t.Fatalf("ledger %d: %v", ev.Ledger, err)
		}
		decoded += len(out)
	}
	if decoded != 28 {
		t.Fatalf("decoded %d rows through Reconstruct, want 28", decoded)
	}
}

// Two production lake rows with their real op_args_xdr (ClickHouse Array(String), which the event
// reader scans into Event.OpArgs as []string), decoded directly and through soroban_events.
func TestDecoder_LakeRowsWithRealCallArgs(t *testing.T) {
	raw, err := os.ReadFile("testdata/lake-op-args-samples.json")
	if err != nil {
		t.Fatal(err)
	}
	var rows []struct {
		Ledger           uint32   `json:"ledger"`
		TxHash           string   `json:"tx_hash"`
		OpIndex          int      `json:"op_index"`
		EventIndex       int      `json:"event_index"`
		InSuccessfulCall bool     `json:"in_successful_call"`
		Topics           []string `json:"topics"`
		Value            string   `json:"value"`
		OpArgsXDR        string   `json:"op_args_xdr"`
	}
	if err := json.Unmarshal(raw, &rows); err != nil {
		t.Fatal(err)
	}
	want := map[uint32][2]string{65726009: {"0.12313987", "0.99989044"}, 65725986: {"0.12307540", "0.99989024"}}
	for _, r := range rows {
		args := strings.Split(strings.Trim(r.OpArgsXDR, "[]"), ",")
		for i := range args {
			args[i] = strings.Trim(args[i], "'")
		}
		// The sample has no close time; any time after the members' timestamps leaves the prices unchanged.
		ev := events.Event{
			Type: "contract", Ledger: r.Ledger, LedgerClosedAt: "2026-11-29T02:00:00Z", ContractID: MainnetConsumerContract,
			TxHash: r.TxHash, OperationIndex: r.OpIndex, EventIndex: r.EventIndex,
			InSuccessfulContractCall: r.InSuccessfulCall, Topic: r.Topics, Value: r.Value, OpArgs: args,
		}
		row, err := sorobanevents.Capture(ev)
		if err != nil {
			t.Fatal(err)
		}
		back, err := sorobanevents.Reconstruct(row)
		if err != nil {
			t.Fatal(err)
		}
		for path, e := range map[string]events.Event{"lake": ev, "soroban_events": back} {
			out, err := NewDecoder().Decode(e)
			if err != nil || len(out) != 2 {
				t.Fatalf("%s ledger %d: out=%d err=%v", path, r.Ledger, len(out), err)
			}
			for i, asset := range []string{"crypto:XLM", "crypto:USDC"} {
				u := out[i].(UpdateEvent).Update
				if u.Asset.String() != asset || decimal(u.Price.BigInt(), u.Decimals) != want[r.Ledger][i] {
					t.Errorf("%s ledger %d row %d = %s %s, want %s %s", path, r.Ledger, i,
						u.Asset, decimal(u.Price.BigInt(), u.Decimals), asset, want[r.Ledger][i])
				}
			}
		}
	}
}

// The committed contract spec is the evidence for the member tuple's names and the two feed variants.
func TestContractSpecPinsTupleAndVariants(t *testing.T) {
	raw, err := os.ReadFile("testdata/contractspecv0-" + fixtureWASM + ".json")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`"doc": "Stored members in order: (feed id, value, exponent, unix timestamp, sample admitted)."`,
		`"name": "PythLazerEma"`,
	} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("spec lacks %s", want)
		}
	}
}

// decimal renders price × 10^-decimals exactly.
func decimal(p *big.Int, decimals uint8) string {
	return new(big.Rat).SetFrac(p, new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(decimals)), nil)).FloatString(int(decimals))
}

func TestDecoder_DecodesRealFixture(t *testing.T) {
	d := NewDecoder()
	before := testutil.ToFloat64(obs.SourceUnpersistedEventsTotal.WithLabelValues(SourceName, "alias_bound"))
	var rows, pushes int
	for _, ev := range loadFixture(t) {
		if !d.Matches(ev) {
			t.Fatalf("ledger %d: Matches = false for a consumer event", ev.Ledger)
		}
		out, err := d.Decode(ev)
		if err != nil {
			t.Fatalf("ledger %d: %v", ev.Ledger, err)
		}
		if classify(&ev) {
			pushes++
			if len(out) != 2 {
				t.Fatalf("ledger %d: got %d rows, want 2", ev.Ledger, len(out))
			}
		} else if len(out) != 0 {
			t.Fatalf("ledger %d: config event wrote %d rows", ev.Ledger, len(out))
		}
		rows += len(out)
	}
	if pushes != 14 || rows != 28 {
		t.Fatalf("pushes/rows = %d/%d, want 14/28", pushes, rows)
	}
	if got := testutil.ToFloat64(obs.SourceUnpersistedEventsTotal.WithLabelValues(SourceName, "alias_bound")) - before; got != 2 {
		t.Errorf("alias_bound counted %v, want 2", got)
	}
}

func TestDecoder_GoldenPush(t *testing.T) {
	var ev events.Event
	for _, e := range loadFixture(t) {
		if e.Ledger == 65725136 {
			ev = e
		}
	}
	out, err := NewDecoder().Decode(ev)
	if err != nil {
		t.Fatal(err)
	}
	want := []struct{ asset, price string }{{"crypto:XLM", "0.12284417"}, {"crypto:USDC", "0.99986911"}}
	for i, w := range want {
		u := out[i].(UpdateEvent).Update
		if u.Asset.String() != w.asset || u.Quote.String() != "fiat:USD" {
			t.Errorf("row %d pair = %s/%s, want %s/fiat:USD", i, u.Asset, u.Quote, w.asset)
		}
		if got := decimal(u.Price.BigInt(), u.Decimals); got != w.price || u.Decimals != 8 {
			t.Errorf("row %d price = %s (e-%d), want %s", i, got, u.Decimals, w.price)
		}
		if !u.Timestamp.Equal(time.Unix(1795911761, 0)) {
			t.Errorf("row %d ts = %s", i, u.Timestamp)
		}
		if u.Source != SourceName || u.ContractID != MainnetConsumerContract || u.OpIndex != uint32(i) || u.Ledger != 65725136 {
			t.Errorf("row %d identity = %s %s %d %d", i, u.Source, u.ContractID, u.OpIndex, u.Ledger)
		}
	}
}

func TestDecoder_GateRejectsForeignContract(t *testing.T) {
	for _, ev := range loadFixture(t) {
		ev.ContractID = "CAAFKBE6AMTERARISMMT4TCC4UGNO35XCKQNC5XVLL5WY5GRWXH6AMIO"
		if NewDecoder().Matches(ev) {
			t.Fatalf("ledger %d: a foreign contract's %s matched", ev.Ledger, ev.Topic[0])
		}
	}
}

func TestDecoder_IgnoresUnknownTopicAndFailedCall(t *testing.T) {
	ev := pushEvent(t, tuple(23, 12284417, 8, 1795911761, false))
	ev.Topic = []string{"AAAADwAAAAd1cGdyYWRlAA=="} // Symbol("upgrade")
	if NewDecoder().Matches(ev) {
		t.Error("an undeclared topic matched")
	}
	ev = pushEvent(t, tuple(23, 12284417, 8, 1795911761, false))
	ev.InSuccessfulContractCall = false
	if out, err := NewDecoder().Decode(ev); err != nil || len(out) != 0 {
		t.Errorf("failed call: out=%d err=%v, want none", len(out), err)
	}
}

func TestDecoder_UnknownFeedIsRaw(t *testing.T) {
	before := testutil.ToFloat64(obs.SourceUnknownSymbolsTotal.WithLabelValues(SourceName))
	out, err := NewDecoder().Decode(pushEvent(t, tuple(999, 5, 2, 1795911761, true)))
	if err != nil {
		t.Fatal(err)
	}
	u := out[0].(UpdateEvent).Update
	if u.Asset.String() != "raw:pyth-lazer:999" || u.Quote.String() != "raw:pyth-lazer:unknown-quote" || u.Asset.IsMapped() || u.Quote.IsMapped() {
		t.Errorf("pair = %s/%s, want raw:pyth-lazer:999/raw:pyth-lazer:unknown-quote", u.Asset, u.Quote)
	}
	if testutil.ToFloat64(obs.SourceUnknownSymbolsTotal.WithLabelValues(SourceName))-before != 1 {
		t.Error("unknown feed not counted")
	}
}

func TestDecoder_RefusesBadValues(t *testing.T) {
	cases := []struct {
		name string
		body string
		want error
	}{
		{"zero value", body(t, tuple(23, 0, 8, 1795911761, false)), ErrNonPositivePrice},
		{"exponent 39", body(t, tuple(23, 1, 39, 1795911761, false)), ErrExponentRange},
		{"u64 max at exponent 0", body(t, tuple(23, math.MaxUint64, 0, 1795911761, false)), ErrMalformedPayload},
		{"one bad member fails the push", body(t, tuple(23, 1, 8, 1795911761, false), tuple(7, 0, 8, 1795911761, false)), ErrNonPositivePrice},
		{"four fields", body(t, vec(u32(23), u64(1), u32(8), u64(1795911761))), ErrMalformedPayload},
		{"feed id as u64", body(t, vec(u64(23), u64(1), u32(8), u64(1795911761), boolean(false))), ErrMalformedPayload},
		{"value as i128", body(t, vec(u32(23), xdr.ScVal{Type: xdr.ScValTypeScvI128, I128: &xdr.Int128Parts{Lo: 1}}, u32(8), u64(1), boolean(false))), ErrMalformedPayload},
		{"no prices field", "AAAAEQAAAAEAAAAA", ErrMalformedPayload},
		{"not a map", "AAAAAwAAAAc=", ErrMalformedPayload},
		{"garbage", "!!", ErrMalformedPayload},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ev := pushEvent(t)
			ev.Value = tc.body
			ev.OpArgs = pushArgs(t, def("PythLazer", 23), def("PythLazer", 7))
			if _, err := NewDecoder().Decode(ev); !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestDecoder_HugeValueAtScaleDecodesExactly(t *testing.T) {
	out, err := NewDecoder().Decode(pushEvent(t, tuple(7, math.MaxUint64, 8, 1795911761, false)))
	if err != nil {
		t.Fatal(err)
	}
	if got := decimal(out[0].(UpdateEvent).Update.Price.BigInt(), 8); got != "184467440737.09551615" {
		t.Errorf("price = %s", got)
	}
}

func TestDecoder_ClampsTimestampOutsideWindow(t *testing.T) {
	out, err := NewDecoder().Decode(pushEvent(t, tuple(7, 1, 8, 1, false)))
	if err != nil {
		t.Fatal(err)
	}
	if ts := out[0].(UpdateEvent).Update.Timestamp; !ts.Equal(time.Date(2026, 11, 29, 0, 22, 46, 0, time.UTC)) {
		t.Errorf("ts = %s, want the ledger close", ts)
	}
}

// pushEvent builds a price_pushed whose call args name each member's feed id as a PythLazer (spot) definition.
func pushEvent(t testing.TB, members ...xdr.ScVal) events.Event {
	t.Helper()
	defs := make([]xdr.ScVal, 0, len(members))
	for _, m := range members {
		if m.Vec == nil {
			continue
		}
		if v := *m.Vec; v != nil && len(*v) > 0 && (*v)[0].U32 != nil {
			defs = append(defs, def("PythLazer", uint32(*(*v)[0].U32)))
		}
	}
	return events.Event{
		Type: "contract", Ledger: 65725136, LedgerClosedAt: "2026-11-29T00:22:46Z", ContractID: MainnetConsumerContract,
		TxHash: "551ee4386ed17bdac9af65e7a1bd98287a76f67b6ed6e28b4c6223014b93b52d", InSuccessfulContractCall: true,
		Topic: []string{topicPricePushed}, Value: body(t, members...), OpArgs: pushArgs(t, defs...),
	}
}

// pushArgs encodes push_pyth_lazer(pusher, definitions, message) call args.
func pushArgs(t testing.TB, defs ...xdr.ScVal) []string {
	t.Helper()
	var pub xdr.Uint256
	aid := xdr.AccountId{Type: xdr.PublicKeyTypePublicKeyTypeEd25519, Ed25519: &pub}
	addr := xdr.ScAddress{Type: xdr.ScAddressTypeScAddressTypeAccount, AccountId: &aid}
	msg := xdr.ScBytes("signed")
	var out []string
	for _, sv := range []xdr.ScVal{
		{Type: xdr.ScValTypeScvAddress, Address: &addr}, vec(defs...), {Type: xdr.ScValTypeScvBytes, Bytes: &msg},
	} {
		s, err := xdr.MarshalBase64(sv)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, s)
	}
	return out
}

func def(variant string, id uint32) xdr.ScVal {
	return vec(sym(variant), u32(id))
}

func body(t testing.TB, members ...xdr.ScVal) string {
	t.Helper()
	prices := xdr.ScVec(members)
	pv := &prices
	m := xdr.ScMap{{Key: sym("prices"), Val: xdr.ScVal{Type: xdr.ScValTypeScvVec, Vec: &pv}}}
	mp := &m
	s, err := xdr.MarshalBase64(xdr.ScVal{Type: xdr.ScValTypeScvMap, Map: &mp})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func tuple(id uint32, value uint64, exp uint32, ts uint64, flag bool) xdr.ScVal {
	return vec(u32(id), u64(value), u32(exp), u64(ts), boolean(flag))
}

func vec(els ...xdr.ScVal) xdr.ScVal {
	v := xdr.ScVec(els)
	pv := &v
	return xdr.ScVal{Type: xdr.ScValTypeScvVec, Vec: &pv}
}

func sym(s string) xdr.ScVal {
	v := xdr.ScSymbol(s)
	return xdr.ScVal{Type: xdr.ScValTypeScvSymbol, Sym: &v}
}

func u32(v uint32) xdr.ScVal {
	x := xdr.Uint32(v)
	return xdr.ScVal{Type: xdr.ScValTypeScvU32, U32: &x}
}

func u64(v uint64) xdr.ScVal {
	x := xdr.Uint64(v)
	return xdr.ScVal{Type: xdr.ScValTypeScvU64, U64: &x}
}

func boolean(v bool) xdr.ScVal {
	return xdr.ScVal{Type: xdr.ScValTypeScvBool, B: &v}
}
