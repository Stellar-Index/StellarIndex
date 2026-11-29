-- 0243 down — drop the truncation mark from price_source_contributions.

BEGIN;

SET LOCAL lock_timeout = '5s';

ALTER TABLE price_source_contributions
    DROP COLUMN IF EXISTS covered_from,
    DROP COLUMN IF EXISTS truncated;

COMMIT;
