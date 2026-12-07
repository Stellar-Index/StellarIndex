-- 0249 down — drop the trigger-kept per-market trade days. A reader that
-- consults them errors once the tables are gone, so take the reader back
-- to a pre-0249 binary first.

BEGIN;

SET LOCAL lock_timeout = '5s';

DROP TRIGGER IF EXISTS trade_pair_days_track ON trades;
DROP FUNCTION IF EXISTS trade_pair_days_track();
DROP TABLE IF EXISTS trade_pair_days_built;
DROP TABLE IF EXISTS trade_pair_days;

COMMIT;
