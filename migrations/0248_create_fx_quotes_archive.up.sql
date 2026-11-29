-- 0248 up — fx_quotes_archive: the prior value of every fx_quotes row a
-- history re-derive overwrites.
--
-- fx_quotes rows are upserted in place, so re-deriving a range from another
-- provider would destroy the values that were served. The re-derive tool
-- copies each row here, in the same transaction, before it overwrites it,
-- tagged with the run (the sha256 of the snapshot file it applies). Nothing
-- serves from this table. Append-only (trigger from 0244). Size: one row per
-- re-derived (ticker, day), about 2e5.
--
-- Lock: new table only. Old-binary-safe (rule 9): the previous binary does
-- not know the table.

BEGIN;

CREATE TABLE fx_quotes_archive (
    bucket             timestamptz NOT NULL,
    ticker             text        NOT NULL,
    rate_usd           numeric     NOT NULL,
    inverse_usd        numeric     NOT NULL,
    source             text,
    observed_at        timestamptz NOT NULL,
    derive_generation  bigint      NOT NULL,
    archive_run        text        NOT NULL CHECK (archive_run <> ''),
    archived_at        timestamptz NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (ticker, bucket, archive_run)
);

COMMENT ON TABLE fx_quotes_archive IS
    'fx_quotes rows as they were before a history re-derive overwrote them; '
    'archive_run names the re-derive snapshot. Never served. Append-only. '
    'Migration 0248.';

CREATE TRIGGER fx_quotes_archive_append_only  -- migration-compat:ok table created in this migration; no released binary writes it
    BEFORE UPDATE OR DELETE ON fx_quotes_archive
    FOR EACH ROW EXECUTE FUNCTION fx_observations_append_only();

CREATE TRIGGER fx_quotes_archive_no_truncate  -- migration-compat:ok table created in this migration; no released binary writes it
    BEFORE TRUNCATE ON fx_quotes_archive
    FOR EACH STATEMENT EXECUTE FUNCTION fx_observations_append_only();

COMMIT;
