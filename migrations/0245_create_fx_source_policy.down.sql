-- 0245 down — drop fx_source_policy. Its rows come only from migrations
-- (0246), so nothing is lost that a re-apply does not restore.

BEGIN;

DROP TABLE IF EXISTS fx_source_policy;

COMMIT;
