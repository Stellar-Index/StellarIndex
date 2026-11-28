package blend_backstop

import (
	"bufio"
	"encoding/json"
	"os"
	"testing"

	"github.com/Stellar-Index/StellarIndex/internal/events"
	"github.com/Stellar-Index/StellarIndex/internal/scval"
)

// v1WASMFixture holds one real V1 event of each kind with no other real V1 frame, plus the SEP-41 transfers in the same
// transactions (stellar.contract_events): the anchors the decoded amounts are checked against.
const v1WASMFixture = "../../../test/fixtures/blend_backstop/62f61b32fff99f7eec052a8e573c367759f161c481a5caf0e76a10ae4617c3b4/v1_events.jsonl"

type v1FixtureRow struct {
	Role       string   `json:"role"`
	Ledger     uint32   `json:"ledger"`
	TxHash     string   `json:"tx_hash"`
	EventIndex int      `json:"event_index"`
	ContractID string   `json:"contract_id"`
	Topic      string   `json:"topic"`
	Topics     []string `json:"topics"`
	Data       string   `json:"data"`
}

// v1Transfer is a SEP-41 transfer anchor: token, from, to, amount.
type v1Transfer struct{ token, from, to, amount string }

func loadV1Fixture(t *testing.T) (map[string]v1FixtureRow, map[string][]v1Transfer) {
	t.Helper()
	f, err := os.Open(v1WASMFixture)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	evs, anchors := map[string]v1FixtureRow{}, map[string][]v1Transfer{}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var r v1FixtureRow
		if err := json.Unmarshal(sc.Bytes(), &r); err != nil {
			t.Fatal(err)
		}
		if r.Role == "v1" {
			evs[r.Topic] = r
			continue
		}
		var addr [2]string
		for i := range addr {
			v, err := scval.Parse(r.Topics[i+1])
			if err != nil {
				t.Fatal(err)
			}
			if addr[i], err = scval.AsAddressStrkey(v); err != nil {
				t.Fatal(err)
			}
		}
		amount, err := i128String(r.Data)
		if err != nil {
			t.Fatal(err)
		}
		anchors[r.TxHash] = append(anchors[r.TxHash], v1Transfer{r.ContractID, addr[0], addr[1], amount})
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	return evs, anchors
}

// TestV1WASM_DecodesRealEventsAgainstTransfers audits Backstop V1 WASM 62f61b32… (byte-identical to Blend's published
// backstop_v1.0.0.wasm) against real V1 events: every amount the decoder reads equals the token transfer the same
// transaction made, so neither scale nor sign nor field order can be off. queue/dequeue move no token; they pin the
// raw values instead.
func TestV1WASM_DecodesRealEventsAgainstTransfers(t *testing.T) {
	const (
		lp   = "CAS3FL6TLZKDGGSISDBWGGPXT3NRR4DYTZD7YOD3HMYO6LTJUVGRVEAM" // the backstop token, Comet BLND:USDC LP
		blnd = "CD25MNVTZDL4Y3XBCPCJXGXATV5WUHHOWMYFF4YBEGU5FCPGMYTVG5JY"
		pool = "CDVQVKOY2YSXS2IC7KN6MNASSHPAO7UN2UR2ON4OI2SKMFJNVAMDX6DP"
	)
	evs, anchors := loadV1Fixture(t)
	decode := func(kind string) (Event, []v1Transfer) {
		r, ok := evs[kind]
		if !ok {
			t.Fatalf("fixture has no V1 %s", kind)
		}
		ev, err := decodeOne(&events.Event{
			ContractID: r.ContractID, Ledger: r.Ledger, TxHash: r.TxHash, EventIndex: r.EventIndex, Topic: r.Topics, Value: r.Data,
			LedgerClosedAt: "2024-05-01T00:00:00Z",
		}) // the fixture does not carry close time; nothing here reads it
		if err != nil || ev.EventType != kind {
			t.Fatalf("%s: decodeOne = %+v, %v", kind, ev, err)
		}
		return ev, anchors[r.TxHash]
	}
	lpMove := func(kind string, xs []v1Transfer) v1Transfer {
		for _, x := range xs {
			if x.token == lp {
				return x
			}
		}
		t.Fatalf("%s: no LP transfer anchor", kind)
		return v1Transfer{}
	}

	// These early V1 samples ran at one share per token, so they cannot tell the two legs apart; the order is pinned by
	// the V2 goldens (same source order) and by the release source.
	dep, xs := decode(EventDeposit) // tokens in, then shares minted
	if a := lpMove("deposit", xs); dep.Pool != pool || dep.UserAddress != a.from || a.to != MainnetBackstopV1 || dep.Amount != a.amount || dep.Amount2 == "" {
		t.Errorf("deposit = %+v, anchor %+v", dep, a)
	}
	wd, xs := decode(EventWithdraw) // shares burned, then tokens out
	if a := lpMove("withdraw", xs); wd.Pool != pool || wd.UserAddress != a.to || a.from != MainnetBackstopV1 || wd.Amount != a.amount || wd.Amount2 == "" {
		t.Errorf("withdraw = %+v, anchor %+v", wd, a)
	}
	dr, xs := decode(EventDraw)
	if a := lpMove("draw", xs); dr.Pool != pool || dr.Attributes["to"] != a.to || a.from != MainnetBackstopV1 || dr.Amount != a.amount {
		t.Errorf("draw = %+v, anchor %+v", dr, a)
	}
	don, xs := decode(EventDonate)
	if a := lpMove("donate", xs); don.Pool != pool || a.to != MainnetBackstopV1 || don.Amount != a.amount {
		t.Errorf("donate = %+v, anchor %+v", don, a)
	}
	// V1's claim amount is BLND claimed (V2's is backstop LP): it equals the BLND the backstop moved into the LP.
	cl, xs := decode(EventClaim)
	if len(xs) != 1 || xs[0].token != blnd || xs[0].from != MainnetBackstopV1 || cl.Amount != xs[0].amount || cl.Pool != "" {
		t.Errorf("claim = %+v, anchors %+v", cl, xs)
	}
	q, _ := decode(EventQueueWithdrawal)
	if q.Pool != pool || q.Amount != "20000000000" || q.Attributes["expiration"] != uint64(1716637931) {
		t.Errorf("queue_withdrawal = %+v", q)
	}
	dq, _ := decode(EventDequeueWithdrawal)
	if dq.Pool != pool || dq.UserAddress != q.UserAddress || dq.Amount != "44509806428" {
		t.Errorf("dequeue_withdrawal = %+v", dq)
	}
}
