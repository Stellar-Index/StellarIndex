-- 0242 up — the oracle stream registry: when each oracle price stream was
-- first seen.
--
-- One row per (source, contract_id, asset, quote) that oracle_updates has
-- ever held: an oracle publishing a new asset or quote, mapped or recorded
-- as `raw:<symbol>`, becomes a new row within one aggregator cycle. Written
-- only by the aggregator's oracle stream registry job, which reads a bounded
-- recent window of oracle_updates on `ts` and learns which streams are new
-- from INSERT ... ON CONFLICT DO NOTHING RETURNING.
--
--   contract_id      — '' for an off-chain source (oracle_updates stores
--                      NULL there); a key column cannot be NULL.
--   first_seen_*     — the earliest ledger and publication time in the
--                      window that first held the stream. For a row the
--                      job's first run seeded from its bounded lookback,
--                      that is the earliest inside the lookback, not the
--                      stream's true first publication.
--   last_seen_ts     — the latest publication time any window has held.
--   mapped           — false when the asset or the quote is a `raw:` id; the
--                      CHECK pins that definition so the writer cannot drift
--                      from it.
--   acknowledged_at  — set when an operator has handled the stream (and on
--                      every seeded row). An unmapped row with it NULL is
--                      what stellarindex_oracle_unmapped_streams counts.
--
-- No money: no price or amount is stored. Plain table: about 150 rows on
-- pubnet, fewer on the test networks, growing by one per new stream.
--
-- Additive: one new empty table. Old binaries never read or write it; the
-- API role reads it through 0213's default privileges and writes nothing.

BEGIN;

CREATE TABLE oracle_stream_registry (
    source            text         NOT NULL,
    contract_id       text         NOT NULL,
    asset             text         NOT NULL,
    quote             text         NOT NULL,
    first_seen_ledger integer      NOT NULL,
    first_seen_ts     timestamptz  NOT NULL,
    last_seen_ts      timestamptz  NOT NULL,
    mapped            boolean      NOT NULL,
    acknowledged_at   timestamptz,
    PRIMARY KEY (source, contract_id, asset, quote),
    CONSTRAINT oracle_stream_registry_ledger_nonneg
        CHECK (first_seen_ledger >= 0),
    CONSTRAINT oracle_stream_registry_seen_order
        CHECK (last_seen_ts >= first_seen_ts),
    CONSTRAINT oracle_stream_registry_mapped_is_not_raw
        CHECK (mapped = (asset NOT LIKE 'raw:%' AND quote NOT LIKE 'raw:%'))
);

COMMENT ON TABLE oracle_stream_registry IS
    'One row per oracle price stream (source, contract_id, asset, quote) '
    'oracle_updates has held, with when it was first seen. contract_id is '
    'empty for off-chain sources. Written only by the aggregator oracle '
    'stream registry job; rows from its first-run seed are pre-acknowledged. '
    'Migration 0242.';

COMMENT ON COLUMN oracle_stream_registry.acknowledged_at IS
    'When an operator handled the stream, or when the first-run seed wrote '
    'it. An unmapped row with this NULL holds the unmapped-stream ticket open.';

COMMIT;
