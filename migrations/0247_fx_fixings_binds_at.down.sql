-- 0247 down — drop fx_fixings.binds_at and fx_fixings.provider. A daily row
-- written with them then binds at its bar_end, earlier than intended: run
-- this only where no binary that writes them has run.

BEGIN;

SET LOCAL lock_timeout = '5s';

ALTER TABLE fx_fixings
    DROP CONSTRAINT IF EXISTS fx_fixings_bar_at_most_a_day,
    DROP CONSTRAINT IF EXISTS fx_fixings_binds_at_window,
    DROP COLUMN IF EXISTS provider,
    DROP COLUMN IF EXISTS binds_at;

COMMIT;
