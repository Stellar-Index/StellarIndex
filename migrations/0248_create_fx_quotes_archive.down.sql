-- 0248 down — drop fx_quotes_archive. On a database a re-derive has run on,
-- this loses the only copy of the overwritten fx_quotes values.

BEGIN;

DROP TABLE IF EXISTS fx_quotes_archive;

COMMIT;
