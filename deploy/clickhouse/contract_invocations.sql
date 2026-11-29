-- si-apply-scope: operator
--
-- NOT applied by any bootstrap. The indexer's live sink and ch-backfill
-- apply the same statements themselves at sink open
-- (clickhouse.EnsureContractInvocationsSchema, idempotent), so there is no
-- deploy-order hazard; this file is the operator copy for applying or
-- inspecting them by hand. A FRESH host's deploy/clickhouse/tier1_schema.sql
-- already declares the table and columns.
-- Scope markers are enforced by scripts/ci/lint-ch-apply-scope.sh; the
-- fresh-host apply set is declared in
-- configs/ansible/roles/archival-node/tasks/08-clickhouse.yml.
--
-- stellar.contract_invocations: every executed contract call, rebuilt by the
-- lake sink (internal/storage/clickhouse/extract_invocations.go) from the
-- fn_call / fn_return / error diagnostic events in each tx's meta. Node-local
-- execution trace, not consensus-hashed (ADR-0033 Claim 1 does not cover it);
-- root_return_verified marks a top-level return value checked against the
-- consensus result hash: 1 verified, 2 mismatch, 0 not checked. trace_truncated = 1 marks every row of a successful
-- tx whose top-level call never returned (the host dropped the trace's tail):
-- success = 0 there means unknown, not trapped.
--
-- ReplacingMergeTree collapses on the whole ORDER BY, which leads with
-- callee_contract: a replay of the same meta collapses, but a re-derive that
-- changes a call's callee leaves the old row too. The runbook's re-derive
-- step deletes the window's older rows.
--
-- stellar.ledgers census columns (NULL = not derived by a counting binary):
--   invocation_count          fn_call events in the meta
--   invocation_truncated_txs  successful txs with trace_truncated rows
--   invocation_missing_txs    successful InvokeContract txs with no fn_call
--   invocation_root_mismatch_txs  successful txs with root_return_verified = 2
--
-- Additive only: CREATE IF NOT EXISTS, and Nullable columns with no default
-- expression, which are metadata-only for existing parts.
--
-- History: docs/operations/runbooks/clickhouse.md#contract-invocations-backfill.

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
SETTINGS deduplicate_merge_projection_mode = 'rebuild';

-- by_tx serves GET /v1/tx/{hash}/invocations; without it the callee-first key reads most of a partition per tx.
-- A table created before it: the setting first (ReplacingMergeTree refuses ADD PROJECTION under 'throw'), then the
-- projection. Parts written before it need `ALTER TABLE stellar.contract_invocations MATERIALIZE PROJECTION by_tx`.
ALTER TABLE stellar.contract_invocations MODIFY SETTING deduplicate_merge_projection_mode = 'rebuild';
ALTER TABLE stellar.contract_invocations
    ADD PROJECTION IF NOT EXISTS by_tx (SELECT * ORDER BY ledger_seq, tx_index, op_index, call_index);

ALTER TABLE stellar.ledgers
    ADD COLUMN IF NOT EXISTS invocation_count Nullable(UInt32),
    ADD COLUMN IF NOT EXISTS invocation_truncated_txs Nullable(UInt32),
    ADD COLUMN IF NOT EXISTS invocation_missing_txs Nullable(UInt32),
    ADD COLUMN IF NOT EXISTS invocation_root_mismatch_txs Nullable(UInt32);

-- Verify: expect 1 row, 1 row, then 4 rows.
-- SELECT name FROM system.tables WHERE database='stellar' AND name='contract_invocations';
-- SELECT name FROM system.projections WHERE database='stellar' AND table='contract_invocations' AND name='by_tx';
-- SELECT name, type FROM system.columns
--  WHERE database='stellar' AND table='ledgers' AND name LIKE 'invocation_%';
