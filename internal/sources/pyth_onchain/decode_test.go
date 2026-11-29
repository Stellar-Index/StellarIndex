package pyth_onchain

import (
	"encoding/json"
	"errors"
	"math"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stellar/go-stellar-sdk/xdr"

	"github.com/Stellar-Index/StellarIndex/internal/events"
	"github.com/Stellar-Index/StellarIndex/internal/obs"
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
		out = append(out, events.Event{
			Type: "contract", Ledger: r.Ledger, LedgerClosedAt: r.LedgerClosedAt, ContractID: doc.ContractID,
			TxHash: r.TxHash, OperationIndex: r.OpIndex, EventIndex: r.EventIndex,
			InSuccessfulContractCall: r.InSuccessfulCall, Topic: r.Topics, Value: r.Value,
		})
	}
	return out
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

func pushEvent(t *testing.T, members ...xdr.ScVal) events.Event {
	t.Helper()
	return events.Event{
		Type: "contract", Ledger: 65725136, LedgerClosedAt: "2026-11-29T00:22:46Z", ContractID: MainnetConsumerContract,
		TxHash: "551ee4386ed17bdac9af65e7a1bd98287a76f67b6ed6e28b4c6223014b93b52d", InSuccessfulContractCall: true,
		Topic: []string{topicPricePushed}, Value: body(t, members...),
	}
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
