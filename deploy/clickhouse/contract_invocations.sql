-- si-apply-scope: operator
--
-- NOT applied by any bootstrap. An operator runs this against an EXISTING
-- deployment (every host: futurenet, testnet, r1). A FRESH host's
-- deploy/clickhouse/tier1_schema.sql already declares the table and column.
-- Scope markers are enforced by scripts/ci/lint-ch-apply-scope.sh; the
-- fresh-host apply set is declared in
-- configs/ansible/roles/archival-node/tasks/08-clickhouse.yml.
--
-- stellar.contract_invocations: every executed contract call, rebuilt by the
-- lake sink (internal/storage/clickhouse/extract_invocations.go) from the
-- fn_call / fn_return / error diagnostic events in each tx's meta. Node-local
-- execution trace, not consensus-hashed (ADR-0033 Claim 1 does not cover it).
-- stellar.ledgers.invocation_count: the per-ledger fn_call census the rows
-- reconcile against. NULL = the ledger has not been derived by a binary that
-- counts; 0 = derived, no calls.
--
-- Both statements are additive: CREATE IF NOT EXISTS, and a Nullable column
-- with no default expression, which is metadata-only for existing parts.
--
-- *** DEPLOY ORDERING (REQUIRED) — apply this BEFORE the indexer ***
-- The new sink's INSERTs name the table and the column, and Sink.Open's schema
-- check refuses to start without them, so a binary that ships first HALTS
-- INGEST. Sequence, per host:
--   1. clickhouse-client --multiquery < contract_invocations.sql
--   2. Verify (the SELECTs at the bottom).
--   3. THEN deploy the indexer and stellarindex-ops binaries.
--
-- Populated go-forward from the deploy. History: `stellarindex-ops ch-backfill
-- -invocations-only -bucket <archive> -from <Soroban start> -to <hi> -write`
-- in bounded windows (docs/operations/runbooks/clickhouse.md#contract-invocations-backfill),
-- which also advances entry_history_watermark name 'contract_invocations'.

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
    ingested_at            DateTime DEFAULT now()
)
ENGINE = ReplacingMergeTree(ingested_at)
PARTITION BY intDiv(ledger_seq, 1000000)
ORDER BY (callee_contract, ledger_seq, tx_index, op_index, call_index);

ALTER TABLE stellar.ledgers
    ADD COLUMN IF NOT EXISTS invocation_count Nullable(UInt32);

-- Verify (step 2): expect 1 row, then 1 row.
-- SELECT name FROM system.tables WHERE database='stellar' AND name='contract_invocations';
-- SELECT type FROM system.columns
--  WHERE database='stellar' AND table='ledgers' AND name='invocation_count';
