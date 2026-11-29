package clickhouse

import (
	"context"
	"fmt"
)

// contractInvocationsDDL is stellar.contract_invocations (lockstep with deploy/clickhouse/tier1_schema.sql).
const contractInvocationsDDL = `
CREATE TABLE IF NOT EXISTS stellar.contract_invocations
(
    callee_contract        String,
    ledger_seq             UInt32,
    close_time             DateTime('UTC'),
    tx_hash                String,
    tx_index               UInt32,
    op_index               UInt32,
    call_index             UInt32,
    depth                  UInt16,
    call_path              Array(UInt16),
    caller_contract        String,
    function_name          String,
    args_xdr               String CODEC(ZSTD(3)),
    return_xdr             String CODEC(ZSTD(3)),
    error_xdr              Array(String) CODEC(ZSTD(3)),
    unattributed_error_xdr Array(String) CODEC(ZSTD(3)),
    success                UInt8,
    in_successful_tx       UInt8,
    meta_version           UInt8,
    trace_truncated        UInt8,
    root_return_verified   UInt8,
    ingested_at            DateTime DEFAULT now(),
    PROJECTION by_tx (SELECT * ORDER BY ledger_seq, tx_index, op_index, call_index)
)
ENGINE = ReplacingMergeTree(ingested_at)
PARTITION BY intDiv(ledger_seq, 1000000)
ORDER BY (callee_contract, ledger_seq, tx_index, op_index, call_index)
SETTINGS deduplicate_merge_projection_mode = 'rebuild'`

// A table created before by_tx gets it here; a ReplacingMergeTree refuses ADD PROJECTION under the default
// deduplicate_merge_projection_mode (throw), so the setting goes first. Parts written before need MATERIALIZE PROJECTION.
const (
	contractInvocationsProjectionModeDDL = `ALTER TABLE stellar.contract_invocations
    MODIFY SETTING deduplicate_merge_projection_mode = 'rebuild'`
	contractInvocationsProjectionDDL = `ALTER TABLE stellar.contract_invocations
    ADD PROJECTION IF NOT EXISTS by_tx (SELECT * ORDER BY ledger_seq, tx_index, op_index, call_index)`
)

// ledgersInvocationCensusDDL adds the census columns; Nullable with no default is metadata-only on existing parts, and
// NULL reads "not derived".
const ledgersInvocationCensusDDL = `
ALTER TABLE stellar.ledgers
    ADD COLUMN IF NOT EXISTS invocation_count Nullable(UInt32),
    ADD COLUMN IF NOT EXISTS invocation_truncated_txs Nullable(UInt32),
    ADD COLUMN IF NOT EXISTS invocation_missing_txs Nullable(UInt32),
    ADD COLUMN IF NOT EXISTS invocation_root_mismatch_txs Nullable(UInt32)`

// EnsureContractInvocationsSchema creates the table and census columns the sink writes (idempotent), so no deploy order
// can leave the sink's schema check failing; deploy/clickhouse/contract_invocations.sql is the operator copy.
func EnsureContractInvocationsSchema(ctx context.Context, addr string) error {
	conn, err := openRead(ctx, addr)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	for _, q := range []string{contractInvocationsDDL, contractInvocationsProjectionModeDDL, contractInvocationsProjectionDDL, ledgersInvocationCensusDDL} {
		if err := conn.Exec(ctx, q); err != nil {
			return fmt.Errorf("clickhouse: ensure contract_invocations schema: %w", err)
		}
	}
	return nil
}
