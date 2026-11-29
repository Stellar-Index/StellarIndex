-- 0247 up — fx_fixings.binds_at and fx_fixings.provider.
--
--   binds_at — the instant from which the fixing may bind a conversion.
--              NULL means bar_end, which is every row written before this
--              migration and every hourly vendor bar. A daily reference
--              rate binds after its publication or settle time, which is
--              later than its bar_end.
--   provider — the contributor whose series the row carries when the
--              source is a provider series (e.g. ECB, BDL); NULL otherwise.
--
-- RULE 9. Two nullable columns without defaults: catalog-only on PG 11+ and
-- on compressed TimescaleDB chunks (2.26), no rewrite and no decompression
-- (test/integration/pg_fx_frankfurter_migrations_test.go adds them over a
-- compressed chunk). ACCESS EXCLUSIVE on the hypertable and its chunks for
-- the catalog update only, under lock_timeout so the forex worker's insert
-- fails the migration instead of queueing behind it. The previous binary
-- neither reads nor writes either column: its inserts get NULL, which
-- selects exactly as before. No CHECK is added, because a constraint on a
-- compressed hypertable would validate every compressed row.

BEGIN;

SET LOCAL lock_timeout = '5s';

ALTER TABLE fx_fixings
    ADD COLUMN IF NOT EXISTS binds_at timestamptz,
    ADD COLUMN IF NOT EXISTS provider text;

COMMENT ON COLUMN fx_fixings.binds_at IS
    'Earliest instant the fixing may bind; NULL = bar_end. Selection orders by '
    'COALESCE(binds_at, bar_end). Migration 0247.';

COMMENT ON COLUMN fx_fixings.provider IS
    'Contributor of a provider-series row (e.g. ECB); NULL otherwise. Migration 0247.';

COMMIT;
