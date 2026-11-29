package explorer

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/storage/clickhouse"
)

func (r *capReader) ContractInvocations(ctx context.Context, _, _ string, _ int, _ clickhouse.InvocationsCursor) ([]clickhouse.ContractInvocation, error) {
	r.probe.record(ctx)
	return nil, nil
}

func (r *capReader) TxInvocations(ctx context.Context, _, _ uint32, _ string) ([]clickhouse.ContractInvocation, error) {
	r.probe.record(ctx)
	return nil, nil
}

func (r *capReader) LedgerInvocationCensus(ctx context.Context, _ uint32) (*clickhouse.LedgerInvocationCensus, error) {
	r.probe.record(ctx)
	return nil, nil
}

func (r *capReader) InvocationsWatermark(ctx context.Context) (uint32, error) {
	r.probe.record(ctx)
	return 0, nil
}

func (r *timeoutReader) InvocationsWatermark(context.Context) (uint32, error) {
	return 0, context.DeadlineExceeded
}

func (downReader) ContractInvocations(context.Context, string, string, int, clickhouse.InvocationsCursor) ([]clickhouse.ContractInvocation, error) {
	return nil, errLakeDown
}

func (downReader) TxInvocations(context.Context, uint32, uint32, string) ([]clickhouse.ContractInvocation, error) {
	return nil, errLakeDown
}

func (downReader) LedgerInvocationCensus(context.Context, uint32) (*clickhouse.LedgerInvocationCensus, error) {
	return nil, errLakeDown
}

func (downReader) InvocationsWatermark(context.Context) (uint32, error) { return 0, errLakeDown }

// invocationsStub serves fixed invocation rows over capReader's zero values.
type invocationsStub struct {
	*capReader
	wm      uint32
	rows    []clickhouse.ContractInvocation
	census  *clickhouse.LedgerInvocationCensus
	tx      clickhouse.TxSummary
	gotFn   string
	gotCur  clickhouse.InvocationsCursor
	gotTxIx uint32
}

func (s *invocationsStub) InvocationsWatermark(context.Context) (uint32, error) { return s.wm, nil }

func (s *invocationsStub) ContractInvocations(_ context.Context, _, fn string, limit int, cur clickhouse.InvocationsCursor) ([]clickhouse.ContractInvocation, error) {
	s.gotFn, s.gotCur = fn, cur
	return s.rows[:min(limit, len(s.rows))], nil
}

func (s *invocationsStub) TxInvocations(_ context.Context, _, txIndex uint32, _ string) ([]clickhouse.ContractInvocation, error) {
	s.gotTxIx = txIndex
	return s.rows, nil
}

func (s *invocationsStub) LedgerInvocationCensus(context.Context, uint32) (*clickhouse.LedgerInvocationCensus, error) {
	return s.census, nil
}

func (s *invocationsStub) TransactionByHash(context.Context, string) (clickhouse.TxSummary, bool, error) {
	return s.tx, s.tx.TxHash != "", nil
}

func invocationsHandler(reader ExplorerReader, limit int) (*Handler, *any, *int) {
	var body any
	status := 0
	h := newProbeHandler(reader, nil)
	h.ParseLimit = func(http.ResponseWriter, *http.Request, int, int) (int, bool) { return limit, true }
	h.WriteJSON = func(_ http.ResponseWriter, data any, _ bool) { body, status = data, http.StatusOK }
	h.WriteProblem = func(w http.ResponseWriter, _ *http.Request, _, _ string, st int, _ string) {
		status = st
		w.WriteHeader(st)
	}
	return h, &body, &status
}

func call(c uint32, success, truncated uint8) clickhouse.ContractInvocation {
	return clickhouse.ContractInvocation{
		LedgerSeq: 500, CloseTime: time.Unix(1_700_000_000, 0), TxHash: validTestTxHash, TxIndex: 3, CallIndex: c,
		Depth: uint16(c), CallPath: []uint16{0}, CalleeContract: validTestContract, FunctionName: "swap",
		Success: success, InSuccessfulTx: 1, TraceTruncated: truncated, RootReturnVerified: 1,
	}
}

func TestInvocationOutcome(t *testing.T) {
	for _, tc := range []struct {
		success, truncated uint8
		want               string
	}{
		{1, 0, invocationSucceeded},
		{1, 1, invocationSucceeded},
		{0, 0, invocationFailed},
		{0, 1, invocationUnknownTruncate},
	} {
		if got := invocationOutcome(tc.success, tc.truncated); got != tc.want {
			t.Errorf("outcome(success=%d, truncated=%d) = %q, want %q", tc.success, tc.truncated, got, tc.want)
		}
	}
	for v, want := range map[uint8]string{0: "not_checked", 1: "verified", 2: "mismatch"} {
		if got := rootReturnVerifiedName(v); got != want {
			t.Errorf("root_return_verified %d = %q, want %q", v, got, want)
		}
	}
}

func TestContractInvocations_PageCursorAndCoverage(t *testing.T) {
	stub := &invocationsStub{
		capReader: &capReader{probe: &deadlineProbe{}}, wm: 400,
		rows: []clickhouse.ContractInvocation{call(1, 1, 0), call(0, 0, 1)},
	}
	h, body, status := invocationsHandler(stub, 2)
	r := httptest.NewRequest(http.MethodGet, "/v1/contracts/"+validTestContract+"/invocations?function=swap&cursor=600.1.0.4", nil)
	r.SetPathValue("contract_id", validTestContract)
	h.ContractInvocations(httptest.NewRecorder(), r)
	if *status != http.StatusOK {
		t.Fatalf("status %d", *status)
	}
	v := (*body).(ContractInvocationsView)
	if stub.gotFn != "swap" || stub.gotCur != (clickhouse.InvocationsCursor{Ledger: 600, TxIndex: 1, OpIndex: 0, CallIndex: 4}) {
		t.Fatalf("reader got function %q cursor %+v", stub.gotFn, stub.gotCur)
	}
	if v.NextCursor != "500.3.0.0" {
		t.Fatalf("next_cursor = %q on a full page, want the last row's identity", v.NextCursor)
	}
	if v.Invocations[1].Outcome != invocationUnknownTruncate || !v.Invocations[1].TraceTruncated {
		t.Fatalf("truncated unreturned call = %+v, want unknown_truncated", v.Invocations[1])
	}
	c := v.Coverage
	if c.History != invocationHistoryProven || c.ProvenThroughLedger == nil || *c.ProvenThroughLedger != 400 ||
		c.TraceSource != invocationTraceSource || c.State != "" {
		t.Fatalf("coverage = %+v", c)
	}

	// Short page: no cursor. No watermark: not_loaded with a null ledger, still 200.
	stub.wm = 0
	h, body, _ = invocationsHandler(stub, 5)
	r = httptest.NewRequest(http.MethodGet, "/v1/contracts/"+validTestContract+"/invocations", nil)
	r.SetPathValue("contract_id", validTestContract)
	h.ContractInvocations(httptest.NewRecorder(), r)
	v = (*body).(ContractInvocationsView)
	if v.NextCursor != "" || v.Coverage.History != invocationHistoryNotLoaded || v.Coverage.ProvenThroughLedger != nil {
		t.Fatalf("short page / not_loaded = cursor %q coverage %+v", v.NextCursor, v.Coverage)
	}
}

func TestContractInvocations_RejectsBadInput(t *testing.T) {
	stub := &invocationsStub{capReader: &capReader{probe: &deadlineProbe{}}}
	for _, q := range []string{"function=bad-name", "function=" + strings.Repeat("a", 33), "cursor=1.2.3", "cursor=0.0.0.0", "cursor=a.b.c.d"} {
		h, _, status := invocationsHandler(stub, 5)
		r := httptest.NewRequest(http.MethodGet, "/v1/contracts/"+validTestContract+"/invocations?"+q, nil)
		r.SetPathValue("contract_id", validTestContract)
		h.ContractInvocations(httptest.NewRecorder(), r)
		if *status != http.StatusBadRequest {
			t.Errorf("%s: status %d, want 400", q, *status)
		}
	}
}

// A reader without the invocation reads (an older lake reader) answers 503, never an empty list.
func TestInvocations_ReaderWithoutSeamIsUnavailable(t *testing.T) {
	type plain struct{ ExplorerReader }
	h, _, status := invocationsHandler(plain{&capReader{probe: &deadlineProbe{}}}, 5)
	r := httptest.NewRequest(http.MethodGet, "/v1/tx/"+validTestTxHash+"/invocations", nil)
	r.SetPathValue("hash", validTestTxHash)
	h.TxInvocations(httptest.NewRecorder(), r)
	if *status != http.StatusServiceUnavailable {
		t.Fatalf("status %d, want 503", *status)
	}
}

func TestTxInvocations_CoverageStates(t *testing.T) {
	complete := &clickhouse.LedgerInvocationCensus{Count: 4}
	lacking := &clickhouse.LedgerInvocationCensus{Count: 4, MissingTxs: 1}
	const txBand = "public, max-age=60, s-maxage=300"
	for _, tc := range []struct {
		name      string
		wm        uint32
		census    *clickhouse.LedgerInvocationCensus
		rows      []clickhouse.ContractInvocation
		wantState string
		wantTrunc bool
		wantCache string
	}{
		{"at the watermark, empty is proven none", 500, nil, nil, invocationTxProven, false, txBand},
		{"above the watermark with census and rows", 499, complete, []clickhouse.ContractInvocation{call(0, 1, 0)}, invocationTxDerivedUnproven, false, txBand},
		{"above the watermark, empty, no tx missing diagnostics", 499, complete, nil, invocationTxDerivedUnproven, false, txBand},
		{"above the watermark, empty, a tx missing diagnostics", 499, lacking, nil, invocationTxNotDerived, false, "public, max-age=10, s-maxage=15"},
		{"above the watermark, census NULL", 499, nil, nil, invocationTxNotDerived, false, "public, max-age=10, s-maxage=15"},
		{"no watermark: not_loaded keeps the short band", 0, complete, []clickhouse.ContractInvocation{call(0, 1, 0)}, invocationTxDerivedUnproven, false, "public, max-age=10, s-maxage=15"},
		{"truncated under the watermark", 900, nil, []clickhouse.ContractInvocation{call(0, 0, 1), call(1, 1, 1)}, invocationTxProven, true, txBand},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stub := &invocationsStub{
				capReader: &capReader{probe: &deadlineProbe{}}, wm: tc.wm, census: tc.census, rows: tc.rows,
				tx: clickhouse.TxSummary{Seq: 500, TxHash: validTestTxHash, TxIndex: 3},
			}
			h, body, status := invocationsHandler(stub, 5)
			r := httptest.NewRequest(http.MethodGet, "/v1/tx/"+validTestTxHash+"/invocations", nil)
			r.SetPathValue("hash", validTestTxHash)
			rec := httptest.NewRecorder()
			rec.Header().Set("Cache-Control", txBand) // what the middleware set for the tx band
			h.TxInvocations(rec, r)
			if got := rec.Header().Get("Cache-Control"); got != tc.wantCache {
				t.Fatalf("Cache-Control = %q, want %q", got, tc.wantCache)
			}
			if *status != http.StatusOK {
				t.Fatalf("status %d", *status)
			}
			v := (*body).(TxInvocationsView)
			if stub.gotTxIx != 3 || v.Ledger != 500 {
				t.Fatalf("read tx_index %d ledger %d, want the looked-up tx's 3 and 500", stub.gotTxIx, v.Ledger)
			}
			if v.Coverage.State != tc.wantState || v.Coverage.TraceTruncated == nil || *v.Coverage.TraceTruncated != tc.wantTrunc {
				t.Fatalf("coverage = %+v, want state %s truncated %v", v.Coverage, tc.wantState, tc.wantTrunc)
			}
			if tc.wantTrunc && (!strings.Contains(v.Coverage.Note, "truncated") || v.Invocations[0].Outcome != invocationUnknownTruncate) {
				t.Fatalf("truncated trace note %q / outcome %q", v.Coverage.Note, v.Invocations[0].Outcome)
			}
			if v.Invocations == nil {
				t.Fatal("invocations must serialise as [], not null")
			}
		})
	}
}

func TestTxInvocations_UnknownHashIs404(t *testing.T) {
	stub := &invocationsStub{capReader: &capReader{probe: &deadlineProbe{}}}
	h, _, status := invocationsHandler(stub, 5)
	r := httptest.NewRequest(http.MethodGet, "/v1/tx/"+validTestTxHash+"/invocations", nil)
	r.SetPathValue("hash", validTestTxHash)
	h.TxInvocations(httptest.NewRecorder(), r)
	if *status != http.StatusNotFound {
		t.Fatalf("status %d, want 404", *status)
	}
}
