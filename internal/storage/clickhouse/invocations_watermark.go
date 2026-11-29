package clickhouse

import (
	"context"
	"errors"
	"fmt"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
)

// InvocationsWatermarkName is the entry_history_watermark row for stellar.contract_invocations: every ledger from the
// lake's first Soroban ledger through thru_ledger is derived, carries diagnostics, and matches its census per ledger.
// It does not promise every call is present: a truncated trace is labelled (trace_truncated) and counted
// (ledgers.invocation_truncated_txs), because truncation is permanent in the source and would block history forever.
const InvocationsWatermarkName = "contract_invocations"

// sorobanMinProtocol is the first protocol with Soroban; its first ledger in the lake is where invocations start.
const sorobanMinProtocol = 20

// invocationProofSpan bounds one proof query (~5M call rows at the tip) so a long window never meets the read cap.
const invocationProofSpan = 10_000

// ErrInvocationCensusShortfall reports a refused advance over a window whose rows or census are incomplete.
var ErrInvocationCensusShortfall = errors.New("clickhouse: contract_invocations window does not match its census")

// Per ledger: the latest ledgers row (tuple() keeps a NULL, which argMax would skip) against the call rows, whose
// FINAL row count must equal their distinct identities (a re-derive that moved a call to another callee leaves two).
const invocationLedgerProofQuery = `
	SELECT
		toUInt64(countIf(tupleElement(c.t, 1) IS NULL OR tupleElement(c.t, 3) IS NULL)),
		toUInt64(sum(ifNull(tupleElement(c.t, 3), 0))),
		toUInt64(countIf(ifNull(tupleElement(c.t, 1), 0) != r.ids OR r.final_rows != r.ids)),
		toUInt64(sum(ifNull(tupleElement(c.t, 2), 0)))
	FROM (
		SELECT ledger_seq, argMax(tuple(invocation_count, invocation_truncated_txs, invocation_missing_txs), ingested_at) AS t
		FROM stellar.ledgers WHERE ledger_seq BETWEEN ? AND ?
		GROUP BY ledger_seq
	) AS c
	LEFT JOIN (
		SELECT ledger_seq, toUInt64(count()) AS final_rows, toUInt64(uniqExact((tx_index, op_index, call_index))) AS ids
		FROM stellar.contract_invocations FINAL WHERE ledger_seq BETWEEN ? AND ?
		GROUP BY ledger_seq
	) AS r ON r.ledger_seq = c.ledger_seq`

// AdvanceInvocationsWatermark moves the contract_invocations watermark to thru after a derive of [from, thru] and
// returns the window's truncated-trace tx count. The first advance must start at or below the lake's first Soroban
// ledger, later ones at or below watermark+1; the lake must hold every ledger; and per ledger the census must be
// derived, report no missing-diagnostics tx, and equal the rows. A failed proof query is an error, never a verdict.
func AdvanceInvocationsWatermark(ctx context.Context, addr string, from, thru uint32) (uint64, error) {
	var truncated uint64
	err := advanceEntryRow(ctx, addr, InvocationsWatermarkName, entryWatermarkRow, from, thru, func(ctx context.Context, conn driver.Conn) error {
		if err := invocationsStartCovered(ctx, conn, from); err != nil {
			return err
		}
		for lo := uint64(from); lo <= uint64(thru); lo += invocationProofSpan {
			hi := min(lo+invocationProofSpan-1, uint64(thru))
			n, err := proveInvocationSpan(ctx, conn, uint32(lo), uint32(hi)) //nolint:gosec // bounded by thru
			if err != nil {
				return err
			}
			truncated += n
		}
		return nil
	})
	return truncated, err
}

func proveInvocationSpan(ctx context.Context, conn driver.Conn, lo, hi uint32) (uint64, error) {
	var underived, missing, mismatched, truncated uint64
	if err := conn.QueryRow(ctx, invocationLedgerProofQuery, lo, hi, lo, hi).Scan(&underived, &missing, &mismatched, &truncated); err != nil {
		return 0, fmt.Errorf("clickhouse: contract_invocations proof [%d,%d]: %w", lo, hi, err)
	}
	if underived > 0 || missing > 0 || mismatched > 0 {
		return 0, fmt.Errorf("%w: [%d,%d] has %d underived ledger(s), %d tx(s) with no diagnostics, %d ledger(s) whose rows differ from the census",
			ErrInvocationCensusShortfall, lo, hi, underived, missing, mismatched)
	}
	return truncated, nil
}

// invocationsStartCovered refuses a first advance that does not reach down to the lake's first Soroban ledger.
func invocationsStartCovered(ctx context.Context, conn driver.Conn, from uint32) error {
	wm, err := entryWatermarkRow(ctx, conn, InvocationsWatermarkName)
	if err != nil || wm > 0 {
		return err
	}
	// min over no rows is 0 in ClickHouse, and ledger 0 is not a ledger.
	const q = `SELECT toUInt32(min(ledger_seq)) FROM stellar.ledgers WHERE protocol_version >= ?`
	var start uint32
	if err := conn.QueryRow(ctx, q, uint32(sorobanMinProtocol)).Scan(&start); err != nil {
		return fmt.Errorf("clickhouse: first Soroban ledger: %w", err)
	}
	if start == 0 {
		return fmt.Errorf("%w: the lake holds no protocol >= %d ledger", ErrEntryHistorySkippedPrefix, sorobanMinProtocol)
	}
	if from > start {
		return fmt.Errorf("%w: first %s window starts at %d, above the first Soroban ledger %d",
			ErrEntryHistorySkippedPrefix, InvocationsWatermarkName, from, start)
	}
	return nil
}
