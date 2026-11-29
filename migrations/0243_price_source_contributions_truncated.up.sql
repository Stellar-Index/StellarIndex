-- 0243 up — mark a price_source_contributions breakdown computed from a
-- truncated window.
--
-- When a window's trade read stays capped (row budget exhausted, a read
-- failure, an unmaterialised tail too long to compute live) the VWAP is
-- over the newest slice only. The served value carries `truncated` and
-- `covered_from`; the per-source breakdown written for it did not, so its
-- volume_usd and trade_count were partial totals stored as totals.
--
--   truncated    — the breakdown covers only the trades after covered_from:
--                  weights are the slice's, volume_usd and trade_count are
--                  lower bounds for the window.
--   covered_from — every trade after it is in the breakdown; NULL unless
--                  truncated.
--
-- No back-fill: rows written before this migration stay false. A
-- breakdown is an append-per-tick snapshot of an in-memory VWAP and cannot
-- be recomputed, and no stored row records whether its window was capped.
--
-- RULE 9. Two columns, one with a constant default, one nullable: both
-- catalog-only on PG 11+ and on compressed TimescaleDB chunks, no rewrite.
-- ACCESS EXCLUSIVE on the hypertable and its chunks for the catalog update
-- only, under lock_timeout so a stuck writer fails the migration instead of
-- queueing behind it. The previous binary neither reads nor writes either
-- column: its inserts get false/NULL and its ON CONFLICT update leaves them,
-- i.e. its own unmarked behaviour, unchanged.

BEGIN;

SET LOCAL lock_timeout = '5s';

ALTER TABLE price_source_contributions
    ADD COLUMN IF NOT EXISTS truncated boolean NOT NULL DEFAULT false,
    ADD COLUMN IF NOT EXISTS covered_from timestamptz;

COMMENT ON COLUMN price_source_contributions.truncated IS
    'true when the window''s trade read stayed capped: the breakdown covers only trades after covered_from, so volume_usd and trade_count are lower bounds for the window. false on rows written before migration 0243 whatever their window''s coverage.';

COMMENT ON COLUMN price_source_contributions.covered_from IS
    'With truncated, every trade after this instant is in the breakdown; NULL otherwise.';

COMMIT;
