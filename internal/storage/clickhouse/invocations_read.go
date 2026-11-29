package clickhouse

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// ContractInvocation is one executed call row of stellar.contract_invocations as the read side serves it.
type ContractInvocation struct {
	LedgerSeq          uint32
	CloseTime          time.Time
	TxHash             string
	TxIndex            uint32
	OpIndex            uint32
	CallIndex          uint32
	Depth              uint16
	CallPath           []uint16
	CallerContract     string
	CalleeContract     string
	FunctionName       string
	ArgsXDR            string
	ReturnXDR          string
	Success            uint8
	InSuccessfulTx     uint8
	TraceTruncated     uint8
	RootReturnVerified uint8
}

// InvocationsCursor is the (ledger_seq, tx_index, op_index, call_index) of the last call a page served; with the callee fixed it
// is the row's full sort-key identity.
type InvocationsCursor struct {
	Ledger    uint32
	TxIndex   uint32
	OpIndex   uint32
	CallIndex uint32
}

// IsSet reports whether the cursor names a row (ledger 0 is not a ledger).
func (c InvocationsCursor) IsSet() bool { return c.Ledger != 0 }

// ErrInvocationsDuplicateStorm means the over-fetch rounds could not fill a page with distinct calls; a short page would end
// pagination early, so it is an error, never a page.
var ErrInvocationsDuplicateStorm = errors.New("clickhouse: contract_invocations page did not fill within its read rounds")

// ErrInvocationsAbsent means stellar.contract_invocations does not exist on this host: nothing is derived, whatever the
// ledgers census or the watermark say.
var ErrInvocationsAbsent = errors.New("clickhouse: stellar.contract_invocations is absent")

const (
	invocationColumns = `ledger_seq, close_time, tx_hash, tx_index, op_index, call_index, depth, call_path, caller_contract,
		callee_contract, function_name, args_xdr, return_xdr, success, in_successful_tx, trace_truncated, root_return_verified`
	// invocationsDedupHeadroom over-fetches for un-merged duplicates, as contractEventsDedupHeadroom does.
	invocationsDedupHeadroom = 100
	// invocationsMaxRounds bounds the keyset continuation; each round skips at least one whole identity.
	invocationsMaxRounds = 4
	// The cursor expanded as L < l OR (L = l AND (T,O,C) < (t,o,c)), see recentOperationsCursorPredicate.
	invocationsCursorPredicate = ` AND (ledger_seq < ? OR (ledger_seq = ? AND (tx_index, op_index, call_index) < (?, ?, ?)))`
)

// InvocationsWatermark is the ledger through which ch-backfill proved contract_invocations loaded against its census (0 = never
// proven, or the watermark table is absent).
func (r *ExplorerReader) InvocationsWatermark(ctx context.Context) (uint32, error) {
	return entryWatermarkOn(ctx, r.conn, InvocationsWatermarkName)
}

// ContractInvocations returns, newest first, the calls whose callee is contractID (optionally one function), below cur when set.
// The read walks the callee's sort-key prefix in reverse order with no FINAL: adjacent copies of one identity collapse here
// (ingested_at DESC keeps the copy a merge would keep), and a round the duplicates ate continues strictly below its last identity.
// An absent table is ErrInvocationsAbsent.
func (r *ExplorerReader) ContractInvocations(ctx context.Context, contractID, function string, limit int, cur InvocationsCursor) ([]ContractInvocation, error) {
	if limit <= 0 {
		return nil, nil
	}
	var out []ContractInvocation
	for range invocationsMaxRounds {
		fetch := limit - len(out) + invocationsDedupHeadroom
		page, err := r.contractInvocationsPage(ctx, contractID, function, cur, fetch)
		if err != nil {
			if isSchemaAbsent(err) {
				return nil, ErrInvocationsAbsent
			}
			return nil, err
		}
		for _, c := range page {
			if n := len(out); n > 0 && sameInvocation(out[n-1], c) {
				continue
			}
			out = append(out, c)
		}
		if len(out) >= limit {
			return out[:limit], nil
		}
		if len(page) < fetch {
			return out, nil
		}
		last := page[len(page)-1]
		cur = InvocationsCursor{Ledger: last.LedgerSeq, TxIndex: last.TxIndex, OpIndex: last.OpIndex, CallIndex: last.CallIndex}
	}
	return nil, fmt.Errorf("%w: contract %s", ErrInvocationsDuplicateStorm, contractID)
}

func sameInvocation(a, b ContractInvocation) bool {
	return a.LedgerSeq == b.LedgerSeq && a.TxIndex == b.TxIndex && a.OpIndex == b.OpIndex && a.CallIndex == b.CallIndex
}

func (r *ExplorerReader) contractInvocationsPage(ctx context.Context, contractID, function string, cur InvocationsCursor, fetch int) ([]ContractInvocation, error) {
	q := `SELECT ` + invocationColumns + ` FROM stellar.contract_invocations WHERE callee_contract = ?`
	args := []any{contractID}
	if function != "" {
		q += ` AND function_name = ?`
		args = append(args, function)
	}
	if cur.IsSet() {
		q += invocationsCursorPredicate
		args = append(args, cur.Ledger, cur.Ledger, cur.TxIndex, cur.OpIndex, cur.CallIndex)
	}
	q += ` ORDER BY ledger_seq DESC, tx_index DESC, op_index DESC, call_index DESC, ingested_at DESC LIMIT ?` + explorerScanSettings
	args = append(args, fetch)
	return r.queryInvocations(ctx, q, args...)
}

// TxInvocations returns one transaction's calls in pre-order (op_index, call_index). ledger_seq = ? prunes to one partition and
// the by_tx projection's (ledger_seq, tx_index, …) key to the tx's granules; no FINAL, which would bypass the projection. One
// row per call position: LIMIT 1 BY keeps the newest copy, including over a re-derive that moved a call's callee.
func (r *ExplorerReader) TxInvocations(ctx context.Context, seq, txIndex uint32, txHash string) ([]ContractInvocation, error) {
	q := `SELECT ` + invocationColumns + ` FROM stellar.contract_invocations
		WHERE ledger_seq = ? AND tx_index = ? AND tx_hash = ?
		ORDER BY op_index, call_index, ingested_at DESC LIMIT 1 BY op_index, call_index` + explorerScanSettings
	out, err := r.queryInvocations(ctx, q, seq, txIndex, txHash)
	if err != nil && isSchemaAbsent(err) {
		return nil, ErrInvocationsAbsent
	}
	return out, err
}

// LedgerInvocationCensus is one ledger's latest invocation census row.
type LedgerInvocationCensus struct {
	Count      uint32
	MissingTxs uint32 // successful InvokeContract txs whose meta carried no fn_call
}

// LedgerInvocationCensus returns the ledger's census, or nil when no counting binary derived it, the ledger has no row, or the
// columns are absent.
func (r *ExplorerReader) LedgerInvocationCensus(ctx context.Context, seq uint32) (*LedgerInvocationCensus, error) {
	// tuple() keeps a NULL that argMax would skip.
	const q = `SELECT tupleElement(t, 1), tupleElement(t, 2) FROM (
		SELECT argMax(tuple(invocation_count, invocation_missing_txs), ingested_at) AS t FROM stellar.ledgers WHERE ledger_seq = ?)`
	var n, missing *uint32
	if err := r.conn.QueryRow(ctx, q, seq).Scan(&n, &missing); err != nil {
		if isSchemaAbsent(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("clickhouse: ledger %d invocation census: %w", seq, err)
	}
	if n == nil || missing == nil {
		return nil, nil
	}
	return &LedgerInvocationCensus{Count: *n, MissingTxs: *missing}, nil
}

func (r *ExplorerReader) queryInvocations(ctx context.Context, q string, args ...any) ([]ContractInvocation, error) {
	rows, err := r.conn.Query(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("clickhouse: contract_invocations: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []ContractInvocation
	for rows.Next() {
		var c ContractInvocation
		if err := rows.Scan(&c.LedgerSeq, &c.CloseTime, &c.TxHash, &c.TxIndex, &c.OpIndex, &c.CallIndex, &c.Depth, &c.CallPath,
			&c.CallerContract, &c.CalleeContract, &c.FunctionName, &c.ArgsXDR, &c.ReturnXDR, &c.Success, &c.InSuccessfulTx,
			&c.TraceTruncated, &c.RootReturnVerified); err != nil {
			return nil, fmt.Errorf("clickhouse: scan contract invocation: %w", err)
		}
		out = append(out, c)
	}
	return out, rows.Err()
}
