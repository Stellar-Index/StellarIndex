-- Read-only backtest of the collateral price-jump detector's Rule 1
-- (internal/aggregate/collateraljump) over prices_1m, the table the detector
-- reads: per collateral asset per month, the closed 5-minute windows where the
-- on-chain VWAP sat more than 10% from the trailing 24h VWAP with at least $1
-- of window volume, and the first firing window's end.
--
--   psql -X -q -At -f scripts/ops/collateral-price-jump-backtest.sql stellarindex
--
-- Output rows, pipe-separated:
--   coverage|<first prices_1m bucket>|<last>   a month before the first bucket has no observations;
--   unmapped|<reserve contract id>             a collateral SAC with no row in sac_map, read under its
--                                              contract id only (SDEX trades of a classic asset are keyed
--                                              by code-issuer: add the row and re-run);
--   month|<asset>|<YYYY-MM>|<firing windows>|<observed windows>|<max |move|>|<first firing window end>
--
-- Same rule as the detector: windows [t, t+5m) on time_bucket('5 minutes'), baseline [t-24h, t), legs
-- combined across both stored directions as base = volume_priced and quote = vwap * volume_priced,
-- priced in USDC directly or through XLM (asset/XLM times XLM/USDC over the same windows, so XLM's own
-- move cancels), largest move of the two routes, strict > 10%, no observation for a window under $1 or
-- without a baseline. Differences: collateral is any reserve whose applied config ever had c_factor > 0
-- in any pool (the detector reads the current config of the pools /v1/lending serves, in deployment
-- order, capped at 64 pools and 64 assets), and every window is read after the fact, so buckets materialised late count here but were
-- missed live.
--
-- Read-only and bounded: the session is READ ONLY, every EXECUTE is its own transaction, and each reads
-- prices_1m for one month plus its 24h lookback.

SET SESSION CHARACTERISTICS AS TRANSACTION READ ONLY;
SET statement_timeout = '30min';
SET timezone = 'UTC';

SELECT 'coverage',
       (SELECT bucket FROM prices_1m ORDER BY bucket ASC LIMIT 1),
       (SELECT bucket FROM prices_1m ORDER BY bucket DESC LIMIT 1);

-- $1, $2: the month [from, to); $3: also print the unmapped collateral (once, on the first month).
PREPARE jump_month(timestamptz, timestamptz, boolean) AS
WITH sac_map (contract_id, classic) AS (
    -- One row per collateral SAC; take the classic id from GET /v1/assets/<contract id>.
    VALUES ('CAS3J7GYLGXMF6TDJBBYYSE3HQ6BBSMLNUQ34T6TZMYMW2EVH34XOWMA', 'native'),
           ('CCW67TSZV3SSS2HXMBQ5JFGCKJNXKZM7UQUWUZPUTHXSTZLEO7SJMI75', 'USDC-GA5ZSEJYB37JRC5AVCIA5MOP4RHTM335X2KGX3IHOJAPP5RE34K4KZVN'),
           ('CBLV4ATSIWU67CFSQU2NVRKINQIKUZ2ODSZBUJTJ43VJVRSBTZYOPNUR', 'USTRY-GCRYUGD5NVARGXT56XEZI5CIFCQETYHAPQQTHO2O3IQZTHDH4LATMYWC')
),
config_events AS (
    SELECT contract_id, asset, event_kind, ledger_close_time, attributes->'metadata' AS metadata
      FROM blend_admin
     WHERE asset IS NOT NULL AND asset <> ''
       AND event_kind IN ('queue_set_reserve', 'set_reserve', 'cancel_set_reserve')
    UNION ALL
    SELECT contract_id, asset, event_kind, ledger_close_time, attributes->'metadata'
      FROM blnt_events
     WHERE contract_role = 'pool' AND asset IS NOT NULL AND asset <> ''
       AND event_kind IN ('queue_set_reserve', 'set_reserve', 'cancel_set_reserve')
),
applied AS (
    SELECT asset, event_kind, metadata,
           LEAD(event_kind) OVER (PARTITION BY contract_id, asset ORDER BY ledger_close_time) AS next_kind
      FROM config_events
),
collateral AS (
    SELECT DISTINCT a.asset AS reserve, COALESCE(m.classic, a.asset) AS asset_id, m.classic IS NULL AS unmapped
      FROM applied a
      LEFT JOIN sac_map m ON m.contract_id = a.asset
     WHERE a.event_kind = 'queue_set_reserve' AND a.next_kind = 'set_reserve'
       AND (a.metadata->>'c_factor')::numeric > 0
),
direct AS (
    -- XLM's own USDC book is the shared XLM/USDC leg.
    SELECT reserve, asset_id, CASE WHEN asset_id = 'native' THEN 'XLM/USDC' ELSE asset_id || '/USDC' END AS leg_id -- asset-identity: single-form ok (asset_id is the sac_map-resolved canonical id naming a leg; the prices_1m read binds both on-chain forms)
      FROM collateral
     WHERE asset_id <> 'USDC-GA5ZSEJYB37JRC5AVCIA5MOP4RHTM335X2KGX3IHOJAPP5RE34K4KZVN'
),
legs (leg_id, base_keys, quote_keys) AS (
    SELECT leg_id, ARRAY[reserve, asset_id],
           ARRAY['USDC-GA5ZSEJYB37JRC5AVCIA5MOP4RHTM335X2KGX3IHOJAPP5RE34K4KZVN', 'CCW67TSZV3SSS2HXMBQ5JFGCKJNXKZM7UQUWUZPUTHXSTZLEO7SJMI75']
      FROM direct
    UNION ALL
    SELECT asset_id || '/XLM', ARRAY[reserve, asset_id], ARRAY['native', 'CAS3J7GYLGXMF6TDJBBYYSE3HQ6BBSMLNUQ34T6TZMYMW2EVH34XOWMA']
      FROM collateral WHERE asset_id NOT IN ('native', 'USDC-GA5ZSEJYB37JRC5AVCIA5MOP4RHTM335X2KGX3IHOJAPP5RE34K4KZVN')
    UNION ALL
    SELECT 'XLM/USDC', ARRAY['native', 'CAS3J7GYLGXMF6TDJBBYYSE3HQ6BBSMLNUQ34T6TZMYMW2EVH34XOWMA'],
           ARRAY['USDC-GA5ZSEJYB37JRC5AVCIA5MOP4RHTM335X2KGX3IHOJAPP5RE34K4KZVN', 'CCW67TSZV3SSS2HXMBQ5JFGCKJNXKZM7UQUWUZPUTHXSTZLEO7SJMI75']
),
distinct_legs AS (
    -- The XLM/USDC leg is listed once per asset and for XLM itself; read it once.
    SELECT DISTINCT ON (leg_id) leg_id, base_keys, quote_keys FROM legs ORDER BY leg_id
),
oriented AS (
    SELECT l.leg_id, p.bucket, COALESCE(p.volume_priced, 0) AS b, p.vwap * COALESCE(p.volume_priced, 0) AS q,
           COALESCE(p.volume_usd, 0) AS usd
      FROM distinct_legs l
      JOIN prices_1m p ON p.base_asset = ANY(l.base_keys) AND p.quote_asset = ANY(l.quote_keys)
     WHERE p.bucket >= $1 - INTERVAL '24 hours' AND p.bucket < $2 AND p.vwap IS NOT NULL
    UNION ALL
    SELECT l.leg_id, p.bucket, p.vwap * COALESCE(p.volume_priced, 0), COALESCE(p.volume_priced, 0),
           COALESCE(p.volume_usd, 0)
      FROM distinct_legs l
      JOIN prices_1m p ON p.base_asset = ANY(l.quote_keys) AND p.quote_asset = ANY(l.base_keys)
     WHERE p.bucket >= $1 - INTERVAL '24 hours' AND p.bucket < $2 AND p.vwap IS NOT NULL
),
leg_buckets AS (
    SELECT leg_id, time_bucket('5 minutes', bucket) AS bucket, sum(b) AS b, sum(q) AS q, sum(usd) AS usd
      FROM oriented
     GROUP BY 1, 2
),
leg_windows AS (
    SELECT leg_id, bucket, b, q, usd,
           sum(b) OVER w AS b24, sum(q) OVER w AS q24
      FROM leg_buckets
    WINDOW w AS (PARTITION BY leg_id ORDER BY bucket
                 RANGE BETWEEN INTERVAL '24 hours' PRECEDING AND INTERVAL '5 minutes' PRECEDING)
),
moves AS (
    SELECT d.asset_id, w.bucket, (w.q / w.b) / (w.q24 / w.b24) - 1 AS move
      FROM direct d
      JOIN leg_windows w ON w.leg_id = d.leg_id
     WHERE w.usd >= 1 AND w.b > 0 AND w.q > 0 AND w.b24 > 0 AND w.q24 > 0
    UNION ALL
    SELECT c.asset_id, a.bucket,
           ((a.q / a.b) * (x.q / x.b)) / ((a.q24 / a.b24) * (x.q24 / x.b24)) - 1
      FROM collateral c
      JOIN leg_windows a ON a.leg_id = c.asset_id || '/XLM'
      JOIN leg_windows x ON x.leg_id = 'XLM/USDC' AND x.bucket = a.bucket
     WHERE a.usd >= 1 AND a.b > 0 AND a.q > 0 AND x.b > 0 AND x.q > 0
       AND a.b24 > 0 AND a.q24 > 0 AND x.b24 > 0 AND x.q24 > 0
),
observations AS (
    SELECT asset_id, bucket, max(abs(move)) AS abs_move
      FROM moves
     WHERE bucket >= $1 AND bucket + INTERVAL '5 minutes' <= least($2, now())
     GROUP BY 1, 2
)
SELECT 'unmapped', reserve, '', 0, 0, 0, ''
  FROM collateral WHERE unmapped AND $3
UNION ALL
SELECT 'month', asset_id, to_char($1, 'YYYY-MM'),
       count(*) FILTER (WHERE abs_move > 0.10), count(*), round(max(abs_move), 6),
       COALESCE(to_char(min(bucket) FILTER (WHERE abs_move > 0.10) + INTERVAL '5 minutes',
                        'YYYY-MM-DD"T"HH24:MI:SS"Z"'), '')
  FROM observations
 GROUP BY asset_id
ORDER BY 1, 2;

EXECUTE jump_month('2026-02-01', '2026-03-01', true);
EXECUTE jump_month('2026-03-01', '2026-04-01', false);
EXECUTE jump_month('2026-04-01', '2026-05-01', false);
EXECUTE jump_month('2026-05-01', '2026-06-01', false);
EXECUTE jump_month('2026-06-01', '2026-07-01', false);
EXECUTE jump_month('2026-07-01', '2026-08-01', false);
EXECUTE jump_month('2026-08-01', '2026-09-01', false);
EXECUTE jump_month('2026-09-01', '2026-10-01', false);
EXECUTE jump_month('2026-10-01', '2026-11-01', false);
EXECUTE jump_month('2026-11-01', '2026-12-01', false);
