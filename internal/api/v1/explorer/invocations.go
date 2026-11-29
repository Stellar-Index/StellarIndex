package explorer

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/canonical"
	"github.com/Stellar-Index/StellarIndex/internal/scval"
	"github.com/Stellar-Index/StellarIndex/internal/storage/clickhouse"
)

// InvocationsReader is the lake read behind the invocations routes, satisfied by *clickhouse.ExplorerReader; a Reader without it
// serves the routes as unavailable.
type InvocationsReader interface {
	ContractInvocations(ctx context.Context, contractID, function string, limit int, cur clickhouse.InvocationsCursor) ([]clickhouse.ContractInvocation, error)
	TxInvocations(ctx context.Context, seq, txIndex uint32, txHash string) ([]clickhouse.ContractInvocation, error)
	LedgerInvocationCensus(ctx context.Context, seq uint32) (*clickhouse.LedgerInvocationCensus, error)
	InvocationsWatermark(ctx context.Context) (uint32, error)
}

var _ InvocationsReader = (*clickhouse.ExplorerReader)(nil)

// Wire values of the invocations coverage and rows.
const (
	invocationTraceSource = "execution trace reported by the node, not consensus-hashed"

	invocationHistoryProven    = "proven_through"
	invocationHistoryNotLoaded = "not_loaded"

	invocationTxProven          = "proven"
	invocationTxDerivedUnproven = "derived_unproven"
	invocationTxNotDerived      = "not_derived"

	invocationSucceeded       = "succeeded"
	invocationFailed          = "failed"
	invocationUnknownTruncate = "unknown_truncated"
)

// InvocationV is one executed contract call. Caller is empty for a top-level call; the table holds no invoking account.
type InvocationV struct {
	Ledger         uint32   `json:"ledger"`
	CloseTime      string   `json:"close_time"`
	TxHash         string   `json:"tx_hash"`
	OpIndex        uint32   `json:"op_index"`
	CallIndex      uint32   `json:"call_index"`
	Depth          uint16   `json:"depth"`
	CallPath       []uint16 `json:"call_path"`
	Caller         string   `json:"caller"`
	Contract       string   `json:"contract"`
	Function       string   `json:"function"`
	Success        bool     `json:"success"`
	Outcome        string   `json:"outcome"`
	InSuccessfulTx bool     `json:"in_successful_tx"`
	TraceTruncated bool     `json:"trace_truncated"`
	// RootReturnVerified is checked only on a top-level return: verified | mismatch | not_checked.
	RootReturnVerified string `json:"root_return_verified"`
	ArgsXDR            string `json:"args_xdr"`
	ArgsDisplay        string `json:"args_display,omitempty"`
	ReturnXDR          string `json:"return_xdr,omitempty"`
	ReturnDisplay      string `json:"return_display,omitempty"`
}

// InvocationsCoverageV states how far the served list can be trusted.
type InvocationsCoverageV struct {
	// History is proven_through when ch-backfill proved every ledger through ProvenThroughLedger against its census, else not_loaded.
	History             string  `json:"history"`
	ProvenThroughLedger *uint32 `json:"proven_through_ledger"`
	TraceSource         string  `json:"trace_source"`
	// State (tx only): proven at or below the watermark; derived_unproven above it with a census and either rows or no tx
	// missing diagnostics in the ledger; else not_derived.
	State string `json:"state,omitempty"`
	// TraceTruncated (tx only): the host dropped the trace's tail, so later calls are missing.
	TraceTruncated *bool  `json:"trace_truncated,omitempty"`
	Note           string `json:"note"`
}

// ContractInvocationsView is GET /v1/contracts/{contract_id}/invocations.
type ContractInvocationsView struct {
	ContractID  string               `json:"contract_id"`
	Function    string               `json:"function,omitempty"`
	Invocations []InvocationV        `json:"invocations"`
	NextCursor  string               `json:"next_cursor,omitempty"`
	Coverage    InvocationsCoverageV `json:"coverage"`
}

// TxInvocationsView is GET /v1/tx/{hash}/invocations: the executed calls in pre-order; depth and call_path rebuild the tree.
type TxInvocationsView struct {
	TxHash      string               `json:"tx_hash"`
	Ledger      uint32               `json:"ledger"`
	Invocations []InvocationV        `json:"invocations"`
	Coverage    InvocationsCoverageV `json:"coverage"`
}

// sorobanSymbolRe is a Soroban function name: an SCSymbol of at most 32 [A-Za-z0-9_] characters.
var sorobanSymbolRe = regexp.MustCompile(`^[A-Za-z0-9_]{1,32}$`)

func (h *Handler) invocationsReader(w http.ResponseWriter, r *http.Request) (InvocationsReader, bool) {
	ir, ok := h.Reader.(InvocationsReader)
	if h.Reader == nil || !ok {
		h.unavailable(w, r)
		return nil, false
	}
	return ir, true
}

// ContractInvocations serves GET /v1/contracts/{contract_id}/invocations: calls where the contract is the callee, newest first.
func (h *Handler) ContractInvocations(w http.ResponseWriter, r *http.Request) {
	ir, ok := h.invocationsReader(w, r)
	if !ok {
		return
	}
	cid := r.PathValue("contract_id")
	if !canonical.IsContractID(cid) {
		h.WriteProblem(w, r, "https://api.stellarindex.io/errors/invalid-contract-id",
			"Invalid contract id", http.StatusBadRequest,
			"the contract id must be a valid C-strkey")
		return
	}
	fn := r.URL.Query().Get("function")
	if fn != "" && !sorobanSymbolRe.MatchString(fn) {
		h.WriteProblem(w, r, "https://api.stellarindex.io/errors/invalid-function",
			"Invalid function", http.StatusBadRequest,
			"function must be a contract function name: 1-32 characters of [A-Za-z0-9_]")
		return
	}
	limit, ok := h.ParseLimit(w, r, 50, 200)
	if !ok {
		return
	}
	cur, ok := h.parseInvocationsCursor(w, r)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), explorerReadTimeout)
	defer cancel()

	// The watermark first: rows read after it can only be newer, never fewer.
	wm, err := ir.InvocationsWatermark(ctx)
	var rows []clickhouse.ContractInvocation
	if err == nil {
		rows, err = ir.ContractInvocations(ctx, cid, fn, limit, cur)
	}
	if errors.Is(err, clickhouse.ErrInvocationsAbsent) {
		wm, rows, err = 0, nil, nil
	}
	if err != nil {
		if h.ClientAborted(r, err) {
			return
		}
		if retryableColdMiss(ctx, err) {
			h.Logger.Warn("explorer ContractInvocations deadline/saturation", "contract", cid, "err", err)
			h.writeRetryable(w, r, err, "https://api.stellarindex.io/errors/contract-invocations-timeout",
				"Contract invocations timed out")
			return
		}
		h.Logger.Error("explorer ContractInvocations failed", "err", err, "contract", cid)
		h.WriteProblem(w, r, "https://api.stellarindex.io/errors/internal",
			"Internal error", http.StatusInternalServerError, "")
		return
	}
	out := ContractInvocationsView{ContractID: cid, Function: fn, Invocations: invocationViews(rows), Coverage: contractInvocationsCoverage(wm)}
	if n := len(rows); n == limit {
		last := rows[n-1]
		out.NextCursor = fmt.Sprintf("%d.%d.%d.%d", last.LedgerSeq, last.TxIndex, last.OpIndex, last.CallIndex)
	}
	_, stale, _ := h.lakeTip(ctx)
	h.writeJSONAt(w, out, stale, false, time.Time{})
}

// TxInvocations serves GET /v1/tx/{hash}/invocations, read by the tx's (ledger, tx_index) from the existing hash lookup.
func (h *Handler) TxInvocations(w http.ResponseWriter, r *http.Request) {
	ir, ok := h.invocationsReader(w, r)
	if !ok {
		return
	}
	hash := normalizeHexHash(r.PathValue("hash"))
	if !txHashRe.MatchString(hash) {
		h.WriteProblem(w, r, "https://api.stellarindex.io/errors/invalid-tx-hash",
			"Invalid transaction hash", http.StatusBadRequest,
			"the hash must be 64 hexadecimal characters")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), explorerReadTimeout)
	defer cancel()

	tx, found, err := h.Reader.TransactionByHash(ctx, hash)
	if err == nil && !found {
		tip, stale, tipOK := h.lakeTip(ctx)
		h.WriteProblem(w, r, "https://api.stellarindex.io/errors/tx-not-found",
			"Transaction not found", http.StatusNotFound, txNotFoundDetail(tip, stale, tipOK))
		return
	}
	var (
		wm     uint32
		rows   []clickhouse.ContractInvocation
		census *clickhouse.LedgerInvocationCensus
	)
	if err == nil {
		wm, err = ir.InvocationsWatermark(ctx)
	}
	if err == nil {
		rows, err = ir.TxInvocations(ctx, tx.Seq, tx.TxIndex, tx.TxHash)
	}
	if err == nil {
		census, err = ir.LedgerInvocationCensus(ctx, tx.Seq)
	}
	if errors.Is(err, clickhouse.ErrInvocationsAbsent) {
		wm, rows, census, err = 0, nil, nil, nil
	}
	if err != nil {
		if h.txReadFailed(w, r, ctx, err, "TxInvocations", hash) {
			return
		}
		h.Logger.Error("explorer TxInvocations failed", "err", err, "hash", hash)
		h.WriteProblem(w, r, "https://api.stellarindex.io/errors/internal",
			"Internal error", http.StatusInternalServerError, "")
		return
	}
	_, stale, _ := h.lakeTip(ctx)
	cov := txInvocationsCoverage(wm, tx.Seq, census, rows)
	if cov.State == invocationTxNotDerived || cov.History == invocationHistoryNotLoaded {
		shortenCache(w)
	}
	h.writeJSONAt(w, TxInvocationsView{
		TxHash:      tx.TxHash,
		Ledger:      tx.Seq,
		Invocations: invocationViews(rows),
		Coverage:    cov,
	}, stale, false, time.Time{})
}

// shortenCache moves an answer that a backfill will change off the closed-ledger band (5 min at the CDN) onto the
// explorer's 10 s band, keeping the middleware's CDN choice.
func shortenCache(w http.ResponseWriter) {
	if strings.Contains(w.Header().Get("Cache-Control"), "s-maxage") {
		w.Header().Set("Cache-Control", "public, max-age=10, s-maxage=15")
		return
	}
	w.Header().Set("Cache-Control", "public, max-age=10")
}

func (h *Handler) parseInvocationsCursor(w http.ResponseWriter, r *http.Request) (clickhouse.InvocationsCursor, bool) {
	raw := r.URL.Query().Get("cursor")
	if raw == "" {
		return clickhouse.InvocationsCursor{}, true
	}
	parts := strings.Split(raw, ".")
	var n [4]uint32
	valid := len(parts) == len(n)
	for i := 0; valid && i < len(n); i++ {
		v, err := strconv.ParseUint(parts[i], 10, 32)
		valid = err == nil
		n[i] = uint32(v)
	}
	if !valid || n[0] == 0 {
		h.WriteProblem(w, r, "https://api.stellarindex.io/errors/invalid-cursor",
			"Invalid cursor", http.StatusBadRequest,
			"cursor must be an opaque value returned in a prior next_cursor")
		return clickhouse.InvocationsCursor{}, false
	}
	return clickhouse.InvocationsCursor{Ledger: n[0], TxIndex: n[1], OpIndex: n[2], CallIndex: n[3]}, true
}

// invocationOutcome: a call that never returned inside a truncated trace may have succeeded; only the host knows.
func invocationOutcome(success, truncated uint8) string {
	switch {
	case success == 1:
		return invocationSucceeded
	case truncated == 1:
		return invocationUnknownTruncate
	default:
		return invocationFailed
	}
}

func rootReturnVerifiedName(v uint8) string {
	switch v {
	case 1:
		return "verified"
	case 2:
		return "mismatch"
	default:
		return "not_checked"
	}
}

func invocationViews(rows []clickhouse.ContractInvocation) []InvocationV {
	out := make([]InvocationV, len(rows))
	for i, c := range rows {
		path := c.CallPath
		if path == nil {
			path = []uint16{}
		}
		out[i] = InvocationV{
			Ledger:             c.LedgerSeq,
			CloseTime:          c.CloseTime.UTC().Format(time.RFC3339),
			TxHash:             c.TxHash,
			OpIndex:            c.OpIndex,
			CallIndex:          c.CallIndex,
			Depth:              c.Depth,
			CallPath:           path,
			Caller:             c.CallerContract,
			Contract:           c.CalleeContract,
			Function:           c.FunctionName,
			Success:            c.Success == 1,
			Outcome:            invocationOutcome(c.Success, c.TraceTruncated),
			InSuccessfulTx:     c.InSuccessfulTx == 1,
			TraceTruncated:     c.TraceTruncated == 1,
			RootReturnVerified: rootReturnVerifiedName(c.RootReturnVerified),
			ArgsXDR:            c.ArgsXDR,
			ArgsDisplay:        scval.DisplayB64(c.ArgsXDR),
			ReturnXDR:          c.ReturnXDR,
			ReturnDisplay:      scval.DisplayB64(c.ReturnXDR),
		}
	}
	return out
}

func invocationsHistory(wm uint32) InvocationsCoverageV {
	cov := InvocationsCoverageV{History: invocationHistoryNotLoaded, TraceSource: invocationTraceSource}
	if wm > 0 {
		cov.History = invocationHistoryProven
		cov.ProvenThroughLedger = &wm
	}
	return cov
}

func contractInvocationsCoverage(wm uint32) InvocationsCoverageV {
	cov := invocationsHistory(wm)
	if wm == 0 {
		cov.Note = "invocation history is not loaded on this deployment: the list holds only the calls the live lake sink " +
			"captured and is not complete"
	} else {
		cov.Note = fmt.Sprintf("every call is loaded through ledger %d; calls above it come from the live lake sink and are "+
			"not yet proven complete. A row with trace_truncated has later calls missing from its transaction", wm)
	}
	return cov
}

func txInvocationsCoverage(wm, seq uint32, census *clickhouse.LedgerInvocationCensus, rows []clickhouse.ContractInvocation) InvocationsCoverageV {
	cov := invocationsHistory(wm)
	truncated := false
	for _, c := range rows {
		truncated = truncated || c.TraceTruncated == 1
	}
	cov.TraceTruncated = &truncated
	switch {
	case wm > 0 && seq <= wm:
		cov.State = invocationTxProven
		cov.Note = fmt.Sprintf("ledger %d is at or below the proven watermark: the calls listed are every call its diagnostics recorded", seq)
	// Above the watermark an empty list means "no calls" only when the census says no tx in the ledger lacked diagnostics.
	case census != nil && (len(rows) > 0 || census.MissingTxs == 0):
		cov.State = invocationTxDerivedUnproven
		cov.Note = fmt.Sprintf("ledger %d is above the proven watermark: its calls were derived but not yet proven against the census", seq)
	default:
		cov.State = invocationTxNotDerived
		cov.Note = fmt.Sprintf("the call trace for ledger %d is not derived yet: an empty list here does not mean the transaction made no calls", seq)
	}
	if truncated {
		cov.Note += "; the host truncated this trace, so later calls are missing and a call marked unknown_truncated may have succeeded"
	}
	return cov
}
