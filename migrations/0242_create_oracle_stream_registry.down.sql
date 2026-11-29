-- 0242 down — drop the oracle stream registry.
-- Its first_seen times are lost; the aggregator job re-seeds it from a
-- bounded lookback, pre-acknowledged, on its next first run.

BEGIN;

DROP TABLE IF EXISTS oracle_stream_registry;

COMMIT;
