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
-- selects exactly as before.
--
-- Two CHECKs hold the shape the binding query's redundant bar_start and
-- bar_end bounds rely on: binds_at within [bar_start, bar_end + 72 hours]
-- (the longest settle_hours) and a bar of at most one day. They are NOT
-- VALID: new rows in every chunk are checked, existing rows (all NULL
-- binds_at, 1h or 1d bars) are not scanned, and compressed chunks stay
-- compressed (TimescaleDB 2.26). Every released writer's rows satisfy them.

BEGIN;

SET LOCAL lock_timeout = '5s';

ALTER TABLE fx_fixings
    ADD COLUMN IF NOT EXISTS binds_at timestamptz,
    ADD COLUMN IF NOT EXISTS provider text;

ALTER TABLE fx_fixings ADD CONSTRAINT fx_fixings_binds_at_window  -- migration-compat:ok released writers leave binds_at NULL
    CHECK (binds_at IS NULL OR (binds_at >= bar_start AND binds_at <= bar_end + interval '72 hours')) NOT VALID;

ALTER TABLE fx_fixings ADD CONSTRAINT fx_fixings_bar_at_most_a_day  -- migration-compat:ok released writers insert only 1h and 1d bars
    CHECK (bar_end <= bar_start + interval '1 day') NOT VALID;

COMMENT ON COLUMN fx_fixings.binds_at IS
    'Earliest instant the fixing may bind; NULL = bar_end. Selection orders by '
    'COALESCE(binds_at, bar_end). Migration 0247.';

COMMENT ON COLUMN fx_fixings.provider IS
    'Contributor of a provider-series row (e.g. ECB); NULL otherwise. Migration 0247.';

COMMIT;
