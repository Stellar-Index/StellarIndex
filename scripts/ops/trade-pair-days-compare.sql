-- Compares, for every market whose latest recorded day in trade_pair_days is before the recent window, the newest trade
-- inside the API bound found by the full walk (\o before) and by the latest recorded day (\o after), in one snapshot.
-- A market with a NEWER trade in `before` than in `after` has a trade the table does not cover: delete the row in
-- trade_pair_days_built and rebuild. A market with a trade in `before` and none in `after` whose recorded day is later than
-- that trade is harmless (the day's trades were deleted, moved or zero-amount): the reader falls back to the walk for it.
--
-- This reads only markets the table lists. A market missing from it entirely is found by the build, not here:
-- `stellarindex-ops trade-pair-days-build` without -write walks every trades chunk and must report 0 rows to record.
-- Run both after the build and after any load that could bypass the trigger on trades. Reads only; the temp tables are
-- session-local. About 20 minutes for 170,000 markets:
--   psql -X -At -v before=/tmp/tpd-before.out -v after=/tmp/tpd-after.out -f scripts/ops/trade-pair-days-compare.sql
--   cmp /tmp/tpd-before.out /tmp/tpd-after.out
BEGIN ISOLATION LEVEL REPEATABLE READ;
SET LOCAL statement_timeout = '2h';
CREATE TEMP TABLE b AS SELECT date_trunc('day', now() AT TIME ZONE 'UTC' - interval '400 days') AT TIME ZONE 'UTC' AS since,
                              date_trunc('day', now() AT TIME ZONE 'UTC' - interval '7 days') AT TIME ZONE 'UTC' AS recent;
CREATE TEMP TABLE m AS
  SELECT a, q, max(day) AS day FROM (
    SELECT least(base_asset, quote_asset) AS a, greatest(base_asset, quote_asset) AS q, day FROM trade_pair_days) x
   GROUP BY a, q
  HAVING max(day) < (SELECT recent::date FROM b)
   ORDER BY md5(a || '|' || q);
\o :before
SELECT m.a, m.q, w.tx_hash, w.ts, w.source, w.ledger, w.op_index
  FROM m LEFT JOIN LATERAL (
    SELECT * FROM (
      (SELECT tx_hash, ts, source, ledger, op_index FROM trades WHERE base_asset = m.a AND quote_asset = m.q AND base_amount > 0 AND quote_amount > 0
          AND ts >= (SELECT since FROM b) ORDER BY ts DESC, ledger DESC, tx_hash DESC, op_index DESC, source DESC LIMIT 1)
      UNION ALL
      (SELECT tx_hash, ts, source, ledger, op_index FROM trades WHERE base_asset = m.q AND quote_asset = m.a AND base_amount > 0 AND quote_amount > 0
          AND ts >= (SELECT since FROM b) ORDER BY ts DESC, ledger DESC, tx_hash DESC, op_index DESC, source DESC LIMIT 1)) u
     ORDER BY ts DESC, ledger DESC, tx_hash DESC, op_index DESC, source DESC LIMIT 1) w ON true
 ORDER BY m.a, m.q;
\o :after
SELECT m.a, m.q, w.tx_hash, w.ts, w.source, w.ledger, w.op_index
  FROM m LEFT JOIN LATERAL (
    SELECT * FROM (
      (SELECT tx_hash, ts, source, ledger, op_index FROM trades WHERE base_asset = m.a AND quote_asset = m.q AND base_amount > 0 AND quote_amount > 0
          AND ts >= greatest(m.day::timestamp AT TIME ZONE 'UTC', (SELECT since FROM b)) AND ts < (m.day + 1)::timestamp AT TIME ZONE 'UTC'
          ORDER BY ts DESC, ledger DESC, tx_hash DESC, op_index DESC, source DESC LIMIT 1)
      UNION ALL
      (SELECT tx_hash, ts, source, ledger, op_index FROM trades WHERE base_asset = m.q AND quote_asset = m.a AND base_amount > 0 AND quote_amount > 0
          AND ts >= greatest(m.day::timestamp AT TIME ZONE 'UTC', (SELECT since FROM b)) AND ts < (m.day + 1)::timestamp AT TIME ZONE 'UTC'
          ORDER BY ts DESC, ledger DESC, tx_hash DESC, op_index DESC, source DESC LIMIT 1)) u
     ORDER BY ts DESC, ledger DESC, tx_hash DESC, op_index DESC, source DESC LIMIT 1) w ON true
 ORDER BY m.a, m.q;
\o
SELECT 'sample', count(*), min(day), max(day), count(*) FILTER (WHERE day < (SELECT since::date FROM b)) AS before_bound FROM m;
COMMIT;
