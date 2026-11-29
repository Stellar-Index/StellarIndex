package clickhouse

import (
	"context"
	"errors"
	"fmt"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
)

// InvocationsWatermarkName is the entry_history_watermark row for stellar.contract_invocations: rows are complete
// from the lake's first Soroban ledger through thru_ledger.
const InvocationsWatermarkName = "contract_invocations"

// sorobanMinProtocol is the first protocol with Soroban; its first ledger in the lake is where invocations start.
const sorobanMinProtocol = 20

// ErrInvocationCensusShortfall reports a refused advance over a window whose rows or census are incomplete.
var ErrInvocationCensusShortfall = errors.New("clickhouse: contract_invocations window does not match its census")

// The ledgers side collapses each ledger to its latest row first; tuple() keeps a NULL (not derived) count, which
// argMax would otherwise skip.
const invocationWindowCensusQuery = `
	SELECT
		(SELECT toUInt64(countIf(cnt IS NULL)) FROM (
			SELECT ledger_seq, argMax(tuple(invocation_count), ingested_at).1 AS cnt
			FROM stellar.ledgers WHERE ledger_seq BETWEEN ? AND ?
			GROUP BY ledger_seq
		)),
		(SELECT toUInt64(sum(ifNull(cnt, 0))) FROM (
			SELECT ledger_seq, argMax(tuple(invocation_count), ingested_at).1 AS cnt
			FROM stellar.ledgers WHERE ledger_seq BETWEEN ? AND ?
			GROUP BY ledger_seq
		)),
		(SELECT toUInt64(uniqExact((ledger_seq, tx_index, op_index, call_index)))
			FROM stellar.contract_invocations WHERE ledger_seq BETWEEN ? AND ?)`

// AdvanceInvocationsWatermark moves the contract_invocations watermark to thru after a derive of [from, thru]: the
// first advance must start at or below the lake's first Soroban ledger, later ones at or below watermark+1, the lake
// must hold every ledger, and every ledger's census must be derived and equal the rows. A window at or below the
// watermark is a no-op.
func AdvanceInvocationsWatermark(ctx context.Context, addr string, from, thru uint32) error {
	return advanceEntryRow(ctx, addr, InvocationsWatermarkName, entryWatermarkRow, from, thru, func(ctx context.Context, conn driver.Conn) error {
		if err := invocationsStartCovered(ctx, conn, from); err != nil {
			return err
		}
		var underived, expected, present uint64
		if err := conn.QueryRow(ctx, invocationWindowCensusQuery, from, thru, from, thru, from, thru).Scan(&underived, &expected, &present); err != nil {
			return fmt.Errorf("clickhouse: contract_invocations window [%d,%d] census: %w", from, thru, err)
		}
		if underived > 0 || present != expected {
			return fmt.Errorf("%w: [%d,%d] has %d ledger(s) with no invocation_count and %d rows against a census of %d",
				ErrInvocationCensusShortfall, from, thru, underived, present, expected)
		}
		return nil
	})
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
