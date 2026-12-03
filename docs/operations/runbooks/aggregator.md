---
title: Runbook — aggregator alerts
last_verified: 2026-11-21
status: draft
---
# Aggregator alerts

## At a glance

Aggregator, FX snap and VWAP alerts; each section below is one alert.

Alert group `stellarindex.aggregator` (`configs/prometheus/rules.r1/aggregator.yml`; twin `deploy/monitoring/rules/aggregator.yml`). Aggregator metrics `:9465`, indexer `:9464`; r1 is `ssh root@136.243.90.96`.

## stellarindex_aggregator_bootstrap_cap_reengaged

P3 (ticket). Expr: `count((stellarindex_aggregator_bootstrap_capped == 1) and (last_over_time(stellarindex_aggregator_bootstrap_capped[2d] offset 1h) == 0)) >= 3`, `for: 10m`. Three or more pairs released from the ADR-0019 bootstrap cap are pinned at confidence 0.5 again (`/v1/price` shows `bootstrap_capped: true`); prices still serve.

The cap releases at 28.5 days of 1-minute buckets in the 30-day baseline and re-caps below 27; several pairs together lost the same minutes.

### Check

Graph `stellarindex_aggregator_baseline_density_days` for the capped pairs (a step of N days = N x 1,440 missing buckets), then count buckets per day for one pair:

```sql
SELECT date_trunc('day', bucket) AS day, count(*) AS buckets
FROM prices_1m
WHERE base_asset = '<base>' AND quote_asset = '<quote>'
  AND bucket > now() - INTERVAL '30 days'
GROUP BY 1 ORDER BY 1;
```

Trades present for the short day: aggregate never materialised. Trades missing: ingestion gap.

### Likely causes

- Ingestion outage or aggregator outage.
- Three thin pairs hovering at the gate (no common short day): false positive.

### Fix

1. Buckets missing, trades present: `CALL refresh_continuous_aggregate('prices_1m', '<from>', '<to>');`. The cap releases after the next baseline refresh and confidence compute.
2. Trades missing: repair ingestion first ([`ingestion.md#stellarindex_ingestion_all_sources_stopped`](ingestion.md#stellarindex_ingestion_all_sources_stopped) or `#stellarindex_ingestion_source_stopped`), then refresh.
3. Unrepairable gap: the cap stays until it leaves the 30-day window.

Related: [`anomaly.md#stellarindex_anomaly_freeze_engaged`](anomaly.md#stellarindex_anomaly_freeze_engaged).

## stellarindex_aggregator_cache_write_errors

Page. Expr: `sum(rate(stellarindex_aggregator_vwap_cache_write_errors_total[5m])) > 0`, `for: 2m`. Corroborates `stellarindex_redis_writes_blocked`. VWAP cache writes fail, so `/v1/price` on rewritten / triangulated / stablecoin-proxy pairs 404s; pairs served from `prices_1m` still work and `flags.stale` does not fire. May escalate to [`api.md`](api.md#stellarindex_ratelimit_fail_closed) (whole-API 503).

Usual cause: root FS full, so Redis refuses writes (`MISCONF`). Aggregator logs WARN `refresh failed` every tick.

### Check

```sh
ssh root@136.243.90.96 'redis-cli SET test:probe x'  # -> MISCONF Redis is configured to save RDB...
ssh root@136.243.90.96 'df -h /'
ssh root@136.243.90.96 'tail -20 /var/log/redis/redis-server.log'
```

### Likely causes

- Root FS full (journal, syslog archives, WASM-audit stderr captures, Postgres logs).
- Redis down or out of memory instead: [`cache.md#stellarindex_redis_master_down`](cache.md#stellarindex_redis_master_down), [`cache.md#stellarindex_redis_memory_saturated`](cache.md#stellarindex_redis_memory_saturated).

### Fix

1. Free disk on `/` on r1 (target under 80% used, 10 GB+ free), lowest-risk first:

```sh
journalctl --vacuum-size=200M
truncate -s 0 /var/log/syslog.1
pgrep -af 'stellarindex-ops wasm-history'   # empty = no walk running; -f is required
rm -f /var/log/wasm-audit/*.stderr /var/log/wasm-history-*.stderr
ls -la /var/log/postgresql/
df -h /
```

2. Unblock Redis (a successful BGSAVE clears the flag):

```sh
ssh root@136.243.90.96 'redis-cli BGSAVE'      # -> Background saving started
ssh root@136.243.90.96 'redis-cli LASTSAVE'    # timestamp moves to ~now
ssh root@136.243.90.96 'redis-cli SET test:probe ok && redis-cli GET test:probe && redis-cli DEL test:probe'  # -> OK / ok / 1
```

3. Confirm: `journalctl -u stellarindex-aggregator --since "30 seconds ago" -o cat | grep -c "refresh failed"` returns 0, and `/v1/price` returns a recent `observed_at`.
4. Fix the disk per [`postgres.md#stellarindex_timescale_disk_full`](postgres.md#stellarindex_timescale_disk_full).

Escalate: disk will not free, or Redis still rejects writes after BGSAVE. Past incident: `internal/incidents/data/2026-05-10-redis-writes-blocked-disk-full.md`.

## stellarindex_aggregator_contribution_write_errors

Ticket. `increase(stellarindex_aggregator_contribution_write_errors_total[15m]) > 0`, `for: 0m`. The `ContributionSink` failed to write a per-(pair, window) batch to `price_source_contributions`. The write is atomic, so the bucket's per-source record is lost while its VWAP still served. Check the aggregator log for the write error and its Postgres connectivity; a lost bucket is not backfilled.

## stellarindex_aggregator_window_truncated

Ticket. `sum by (pair, window) (increase(stellarindex_aggregator_window_truncated_total[10m])) > 0`, `for: 30m`. A leg read for that (pair, window) hit `max_trades_per_window` and the minute-sum fill could not cover the older part, so the served VWAP covers `[covered_from, to)` only and carries `truncated`. The fill re-reads over-spread minutes raw, newest first, each paged on the trades primary key in reads of at most `max_trades_per_window` rows until the minute is exhausted, so no minute is too busy to resolve; a pair's windows share what one of them read in the tick. A resolved minute's rows are kept across ticks and across pairs sharing the leg, and served again while the minute's sums are unchanged, so a tick reads only minutes that are new or changed. Two budgets bound the work: a pair reads at most 150,000 raw rows a tick for these minutes (`wideReadBudget`), and one (pair, window) stands on at most 150,000 of them, shared by all its stablecoin-proxy legs (`wideRowBudget`), plus what is left of a 1,000,000-row pool that every (pair, window) of the tick draws on (`wideTickPool`). The pool is what a burst can add to a tick's outlier-filter time, about 16 s per million rows, however many pairs it reaches. After a restart or at the start of a burst larger than the read budget the window is truncated for a few ticks while they read the rest, newest first (`cause="read_budget"`). A firing alert therefore means the burst outgrew the window's rows and the tick's pool (`cause="row_budget"`), the read budget cannot keep up, or the store failed (`cause="read_error"`): `stellarindex_aggregator_window_wide_minutes_unresolved_total` rising with the truncated counter says which. If the over-spread minute left unresolved is the one the cap cut inside (the seam), the plain capped read is served. With neither cause rising, the log's `reason` names why the minute sums were unusable.

1. Read the aggregator WARN line `trade window truncated` for the pair: `window`, `fetch_pair` (the leg), `covered_from`, `rows`, `reason`. A `covered_from` near `to` means most of the window is missing.
2. If the log also shows `minute-sums read failed`, `re-read failed`, or the window is past 25h, the fill did not complete: fix that cause first (Postgres, `trade_sums_1m` watermark).
3. With `cause="row_budget"` the window's over-spread minutes, across its legs, hold more rows than the window's 150,000 and the pool left by the pairs refreshed before it: it clears on its own as the bursts leave their windows (up to 24h for the `24h` window). With `cause="read_budget"` for more than a few ticks, the kept rows are not surviving between ticks: check `stellarindex_aggregator_wide_minute_cache_rows` against its 1,500,000 cap: at the cap a minute is kept for its pair's refresh only, so a burst that needs more than the read budget cannot finish until other pairs' bursts leave their windows. A single minute holding more than 150,000 rows cannot be read inside one tick's read budget either and stays unresolved while it is in the window. The served value is honestly flagged; no data is wrong or lost.

Escalate: a pair truncated on most days, which means the budget or `max_trades_per_window` no longer fits its volume.

## stellarindex_aggregator_class_drop_spike

P3. Expr: `sum(rate(stellarindex_aggregator_dropped_trades_total{reason="class"}[10m]))` above 10x its `offset 1h` baseline, `for: 15m`. The class filter is dropping trades; most often a new venue not yet in `external.Registry` hits the fail-closed `IncludeInVWAP=false` fallback. Ingest still records rows.

### Check

```sh
ssh root@136.243.90.96
curl -fs http://localhost:9464/metrics \
  | grep '^stellarindex_source_events_total{' | sort -t'"' -k2
grep -E '"[a-z][a-z0-9_-]+":\s*\{' \
  internal/sources/external/registry.go
runuser -u postgres -- psql -d stellarindex -c \
  "SELECT source, COUNT(*) AS rows, MIN(timestamp) AS first_seen
   FROM trades
   WHERE timestamp > now() - interval '1 hour'
   GROUP BY source
   ORDER BY first_seen DESC
   LIMIT 20;"
```


### Likely causes

- Net-new venue not yet registered.
- Unintended source name (typo, renamed connector, dev binary; check `stellarindex_source_enabled`).
- Aggregator/oracle source volume spike (expected; dropped from VWAP).

### Fix

1. New venue: add a one-line `external.Registry` entry under the right `Class*` constant (`ClassExchange + IncludeInVWAP=true` once classified; paid-tier aggregator/oracle stays false).
2. Rogue source name: find the process and roll back; its trades stay valid.
3. Existing aggregator/oracle spike: document the cause and silence; no code change.
4. Verify the `reason="class"` rate returns to baseline (after a registry update `vwap_writes_total` also rises).

See [`aggregation-plan.md`](../../architecture/aggregation-plan.md).

## stellarindex_aggregator_fx_snap_fallback_dominant

P3, `for: 30m`:

```promql
sum(rate(stellarindex_aggregator_fx_snap_fallback_total[15m]))
/
clamp_min(
  sum(rate(stellarindex_aggregator_triangulations_total{outcome="ok"}[15m])),
  1
) > 0.5
```

Chained-fiat triangulation (e.g. XLM/EUR) lacks the bucket-end FX snap required by ADR-0018. On r1 all four default chains (XLM/EUR, XLM/GBP, ETH/GBP, BTC/GBP) use fiat/fiat legs with no VWAP cache fallback, so a snap miss is `outcome="missing_leg"` and the chain does NOT publish; `/v1/price` chained-fiat responses stop updating. Blind spot: with `ok` at zero the ratio cannot reach 0.5, so a total drought is [chains_dry](#stellarindex_aggregator_triangulation_chains_dry).

FX source: the `massive` forex worker in the API binary (key `MASSIVE_API_KEY`) writes hourly rows to `fx_quotes`; `FXQuoteAtOrBefore` reads them with a 7-day lookback.

### Check

```sh
ssh root@136.243.90.96
curl -fs http://localhost:9465/metrics \
  | grep '^stellarindex_aggregator_fx_snap_fallback_total'
curl -fs http://localhost:3000/metrics | grep external_fx_last_quote_unix
runuser -u postgres -- psql -d stellarindex -c \
  "SELECT ticker, max(bucket) FROM fx_quotes WHERE ticker IN ('EUR','GBP') GROUP BY 1;"
```

### Likely causes

- `fx_quotes` fresh (under 2 h): snap-rule logic bug with healthy FX; check recent commits to the snap path, `FXQuoteAtOrBefore`, and that API and aggregator agree on `external.FXSources()`.
- Stale 2 h - 7 d or older than 7 d: worker lagging; `stellarindex_external_fx_feed_stale` should also fire ([external-pollers.md](external-pollers.md#stellarindex_external_fx_feed_stale)). Over 7 d, chains are dry.
- No rows: worker never ran; check `MASSIVE_API_KEY` in `/etc/default/stellarindex` (worker is in the API binary, not the indexer).

### Fix

1. Feed stale or absent: usually an expired or missing `MASSIVE_API_KEY` or upstream degradation; fix the env, restart the API service.
2. Chains stopped publishing: handle as `chains_dry`. Verify the fallback rate nears zero within 30 min.

Escalate: attach the 1 h metric range and the `missing_leg` rate.

## stellarindex_aggregator_outlier_storm

P3, `for: 15m`. Expr: `max by (pair)(stellarindex_aggregator_venue_vwap{window="5m"}) / min by (pair)(...) - 1 > 0.01` with 2 or more venue series: venues disagree by over 1% on 5m VWAPs. One venue is stale, thin, mis-decoding amounts, or a stablecoin leg is skewed. The published price is protected (time-local filtered VWAP); this is a source-health signal. Check `flags.divergence_warning` and `stellarindex_divergence_max_abs_fraction` for price impact.

### Check

```sh
curl -fs http://localhost:9465/metrics \
  | grep '^stellarindex_aggregator_venue_vwap{' | grep 'window="5m"' | sort
curl -fs http://localhost:9465/metrics \
  | grep '^stellarindex_aggregator_window_trades{' | grep 'window="24h"' | sort
curl -fs http://localhost:9465/metrics \
  | grep '^stellarindex_aggregator_window_base_volume{' | sort
psql -d stellarindex -c \
  "SELECT pair, source, COUNT(*) AS rows
   FROM trades
   WHERE timestamp > now() - interval '15 minutes'
   GROUP BY pair, source ORDER BY 3 DESC LIMIT 10;"
```

### Likely causes

- Trade rate up, many pairs: one venue lagging a real market-wide move (stale feed, throttled poller).
- Trade rate up, one pair: pair-specific dislocation or depeg; consider pausing the stablecoin proxy for that quote.
- Trade rate normal, one pair and source: single connector misbehaving (amount-decimal regression); also an SDEX token-farm spam wave (one issuer self-trading, 25-37% gaps, dust volumes; a single venue cannot disagree with itself, so [trim_fraction](#stellarindex_aggregator_outlier_trim_fraction) fires instead and the filter is doing its job).

### Fix

1. Real market event: leave the filter alone.
2. Connector regression: find the source via `stellarindex_source_events_total` x `stellarindex_source_decode_errors_total` and the deploy diff. Set `[external.<venue>] enabled = false` and restart `stellarindex-indexer` (it runs the connectors); add it to `aggregate.excluded_sources` (drops stored trades from the aggregator's VWAP windows at read time) and restart the aggregator. `/v1/price` still serves the venue's stored `prices_1m` buckets until newer ones close, and history keeps them: [Excluding a bad source](../../architecture/oracle-manipulation-defense.md#excluding-a-bad-source).
3. Mis-calibration (`trim_fraction` sustained over 1 h, neither case above): raise `aggregate.outlier_sigma_threshold` 4.0 to 5.0 or 6.0 while RCA continues. An agreed move being trimmed is a filter bug: capture pair and window and file it.
4. Verify venue spread (`max/min - 1`) is under 1%.

False positive: USDT-quoted vs USD-quoted venues differ by the USDT/USD basis (over 1% sustained is a real depeg).

Often co-fires with [silent](#stellarindex_aggregator_silent).

## stellarindex_aggregator_outlier_trim_fraction

P3, `for: 30m`. Expr: `window="24h"` and `1 - window_trades{stage="outlier"} / window_trades{stage="class"} > 0.2` with class count at least 20. The time-local filter rejects over 20% of one pair's 24h window: a spam / wash / dust wave, typically single-venue (invisible to [outlier_storm](#stellarindex_aggregator_outlier_storm)). The published price stays protected; the harm is a source wholesale-rejected or a thin survivor sample.

Check and Fix: use the outlier_storm checks 2, 3 and 4 (`window_trades` per stage, trade rate by pair/source, `topk` on the drop counter), then the single-issuer pattern in `trades`. A wave still self-validates when it is the majority of the 24h window, within the ~4% anchor tolerance of the honest level, or a random walk in steps of 4% or less. Verify the ratio returns under 0.2; if sustained over 1 h with no spam or connector cause, raise `aggregate.outlier_sigma_threshold`.

## stellarindex_aggregator_outlier_volume_trim_fraction

P3, `for: 15m`. Expr: on any window, `1 - window_base_volume{stage="outlier"} / window_base_volume{stage="class"} > 0.2` with class volume above 0. The filter removed over 20% of a pair's base volume. A value of exactly 1 with `window_trades{stage="class"} > 0` means the window is WITHHELD (contested, no price published): a wash-over-block shape.

Check: read `window_base_volume{stage}` (outlier_storm check 2b) beside `window_trades`: many prints but little volume removed is dust; few prints and most volume removed is a large print outside the band, or wash prints outvoting an honest block. Then the trade rate and `topk` as in [outlier_storm](#stellarindex_aggregator_outlier_storm). Fix: withheld windows clear once the contested prints leave the window or the wash source is added to `aggregate.excluded_sources`.

A third shape is honest: a thin single-venue pair (a dozen prints an hour) trending a few percent inside a long window. The early prints sit outside the band set by the later cluster, and their buckets are too thin to vouch for them. List the window's prints in time order (`quote_amount / base_amount` by `ts`): a monotone climb or fall from one source is this case. It clears once the early prints leave the window; do not widen the band for it.

## stellarindex_aggregator_silent

P1 (page), `for: 5m`. Expr: `sum(rate(stellarindex_aggregator_vwap_writes_total[5m])) == 0 OR absent_over_time(stellarindex_aggregator_vwap_writes_total[10m]) == 1`. Zero VWAP cache writes for 5+ min: `/v1/price` serves staler cached VWAPs (`flags.stale` flips) and rewritten / triangulated pairs 404 as key TTLs lapse. `/v1/vwap` is unaffected (scans raw trades on-query).

### Check

```sh
ssh root@136.243.90.96
systemctl status stellarindex-aggregator
journalctl -u stellarindex-aggregator -n 50 --no-pager
curl -fs http://localhost:9465/metrics | grep -E '^stellarindex_aggregator_(ticks_total|empty_windows|dropped_trades|vwap_writes)'
redis-cli PING
redis-cli SET _aggregator_probe "$(date -Iseconds)" EX 60
runuser -u postgres -- psql -d stellarindex -c "SELECT pair, COUNT(*) FROM trades WHERE timestamp > now() - interval '5 minutes' GROUP BY pair ORDER BY 2 DESC LIMIT 10;"
```

### Likely causes

- `ticks_total{outcome="ok"}` advancing, `vwap_writes_total` flat: every (pair, window) lands in the empty-window branch; check `empty_windows_total` and Timescale trade volume.
- Only `ticks_total{outcome="error"}` advancing: refresh failures (`refresh failed` in journal); Timescale or Redis side.
- `ticks_total` flat: tick loop stuck.
- Redis down or `MISCONF`; there is no standby (single local redis-server).

### Fix

1. Redis: fix the local redis-server and restart the unit; for `MISCONF` free disk per [cache_write_errors](#stellarindex_aggregator_cache_write_errors). The aggregator retries next tick.
2. Wedged loop: `systemctl restart stellarindex-aggregator`; writes resume within `interval_seconds` (default 30 s).
3. Empty windows with trades present: check whether `enable_stablecoin_fiat_proxy` is needed (a `XLM/fiat:USD` pair without expansion matches only direct FX trades).
4. Verify `vwap_writes_total` advances.

False positive: aggregator not deployed in this environment. Escalate: capture `journalctl -u stellarindex-aggregator --since='15 minutes ago'`, metrics before and after, and `cfg.Aggregate.*`.

## stellarindex_aggregator_triangulation_chains_dry

P3, `for: 30m`. Expr: `sum(rate(stellarindex_aggregator_triangulations_total{outcome="missing_leg"}[15m])) > 0 and sum(rate(stellarindex_aggregator_triangulations_total{outcome="ok"}[15m])) == 0`. The `triangulation_agreement` factor contributes nothing, so thin pairs (XLM/GBP, XLM/EUR, ETH/GBP) lose one independent check (`triangulation_checked=false`). Served prices are unaffected.

Default chains: XLM/EUR, XLM/GBP, ETH/GBP, BTC/GBP. No `fx_quotes` row in the 7-day lookback means `missing_leg` and the chain does not publish. Partial degradation: [fx_snap_fallback_dominant](#stellarindex_aggregator_fx_snap_fallback_dominant).

### Check

```sh
curl -fs http://localhost:9465/metrics \
  | grep '^stellarindex_aggregator_triangulations_total'
curl -fs http://localhost:3000/metrics \
  | grep '^stellarindex_external_fx_last_quote_unix'
psql -d stellarindex -c \
  "SELECT ticker, source, max(bucket_day) AS latest, now()::date - max(bucket_day) AS days_old
     FROM fx_quotes
    WHERE ticker IN ('EUR','GBP')
    GROUP BY ticker, source
    ORDER BY latest DESC;"
```

### Likely causes

- Newest `fx_quotes` row older than 7 days or table empty: forex worker dead or never started in the API binary.
- Chain references a cross with no feed.

### Fix

1. Dry FX feed: check the `massive` worker is up and `stellarindex_external_fx_last_quote_unix{source="massive"}` advances, then the upstream credential or quota. Chains recover on the next tick; no aggregator restart.
2. Cross with no feed: add it to the forex worker's ticker list or drop the chain from `aggregate.triangulations` (chains come from the ansible template, not `config.Default()`).
3. Crypto leg missing: confirm the deep USD pair (e.g. XLM/USD) publishes; else see [silent](#stellarindex_aggregator_silent).


## stellarindex_asset_character_rollup_failing

P3 (informational), `for: 5m`. Expr: `sum(increase(stellarindex_asset_character_rollup_sweeps_total{outcome="refresh_error"}[13h])) > 0 unless sum(increase(stellarindex_asset_character_rollup_sweeps_total{outcome="ok"}[13h])) > 0` (two failed 6 h sweeps in a row). Last-good `volume_character` keeps serving.

### Check

```sh
curl -s localhost:9464/metrics | grep stellarindex_asset_character_rollup_sweeps_total
journalctl -u stellarindex-aggregator --since -12h | grep -i "asset-character rollup"
sudo -u postgres psql stellarindex -c '\d asset_volume_character'
sudo -u postgres psql stellarindex -c \
  'SELECT count(*), max(computed_at) FROM asset_volume_character;'
```

### Likely causes

- Table missing: migration 0149 did not apply.
- Postgres down, lock contention, or statement timeout.

### Fix

1. Missing table: run the migrator (deploy.yml auto-applies).
2. Postgres trouble: follow the storage runbook. No manual catch-up; the worker retries every 6 h (a restart re-runs the first sweep after 30 min).


## stellarindex_asset_volume_rollup_failing

P3, `for: 5m`. Expr: `sum(increase(stellarindex_asset_volume_rollup_sweeps_total{outcome="ok"}[10m])) < 1` (sweeps every ~2 min), so it fires ~15 min after the last good sweep whether the sweeps fail or hang. The sweep writes `asset_volume_24h` and `asset_price_snapshot`; listings ignore snapshot rows older than 15 min, so by the time it fires listing price, change and market cap are blank and `volume_24h_usd` is stale. `/v1/price` is unaffected.

### Check

```sh
curl -s localhost:9464/metrics | grep stellarindex_asset_volume_rollup_sweeps_total
journalctl -u stellarindex-aggregator --since -30min | grep -i "asset-volume rollup"
sudo -u postgres psql stellarindex -c '\d asset_volume_24h'
sudo -u postgres psql stellarindex -c \
  'SELECT count(*), max(computed_at) FROM asset_volume_24h;'
```

### Likely causes

- Postgres reachability or served-tier lock/IO pressure (check what else fired).
- Migration 0087 not applied.

### Fix

1. Missing table: run the migrator (deploy.yml auto-applies; manual: `stellarindex-migrate -migrations /usr/local/share/stellarindex/migrations up`).
2. Postgres down or locked: follow the storage runbook. The alert clears on the next good sweep; the full trailing-24h volume is recomputed, so no catch-up step.


## stellarindex_aggregator_baseline_refresh_stale

P3, `for: 15m`. Expr: `(time() - stellarindex_aggregator_baseline_refresh_last_success_unix{job="stellarindex-aggregator"}) > 10800 and stellarindex_aggregator_baseline_refresh_last_success_unix{job="stellarindex-aggregator"} > 0`. No hourly volatility-baseline pass has finished within its 45-minute timeout without a read or write error for 3 h; `baseline_refresh_total{outcome=~"read_error|write_error"}` names which. Past 24 h every pair's confidence step returns `baseline_stale` and the ADR-0019 Phase-2 freeze is unscored. A second arm fires when more than half of the pairs report `stellarindex_aggregator_baseline_age_seconds` above 86400: the stamp restarts with the process, the stored row age does not, so a refresher that dies on every pass in a restart loop still tickets.

### Check

```sh
journalctl -u stellarindex-aggregator --since "-4h" | grep 'baseline refresh complete'
```

`timed_out=true` means a `prices_1m` read hung (lock wait, migration); `read_errors` equal to the pair count means every read failed.

### Fix

1. Clear the blocking lock or Postgres fault; the next hourly pass refreshes every pair.
2. Verify `stellarindex_aggregator_baseline_refresh_last_success_unix` advances within 1 h.

## stellarindex_mev_detect_failing

P3, `for: 30m`. Expr: `sum by (job) (increase(stellarindex_mev_detect_runs_total{outcome=~"scan_error|write_error"}[1h])) > sum by (job) (increase(stellarindex_mev_detect_runs_total{outcome="ok"}[1h]))`. Over the last hour more MEV detection runs failed than succeeded. The worker runs every 5 min; while it fails, no new MEV events are written and `/v1/mev` serves the last good set.

### Check

```sh
journalctl -u stellarindex-aggregator --since "-1h" | grep -i mev
```

`scan_error` means the trades scan failed (oracle and auction read failures only skip their detectors). `write_error` means the `mev_events` insert failed.

### Fix

1. Clear the Postgres fault (reachability, lock wait, missing migration); the storage runbook covers each.
2. Overlapping windows are deduplicated, so no catch-up step is needed. Verify `stellarindex_mev_detect_runs_total{outcome="ok"}` rises within 10 min.

## stellarindex_mev_detect_stalled

P3, `for: 30m`. Expr: `sum by (job) (increase(stellarindex_mev_detect_runs_total[1h])) == 0`. No MEV detection run finished with any outcome in the last hour although the aggregator is up. The worker runs every 5 min and cannot be disabled, so it is hung. `/v1/mev` serves the last good set.

### Check

```sh
journalctl -u stellarindex-aggregator --since "-2h" | grep -i mev
```

The last `mev` log line shows where the run stopped. A Postgres or ClickHouse call without a deadline is the usual cause.

### Fix

1. Restart `stellarindex-aggregator` (take a goroutine dump first if you want the stuck frame).
2. Overlapping windows are deduplicated, so no catch-up step is needed. Verify `stellarindex_mev_detect_runs_total{outcome="ok"}` rises within 10 min.

## stellarindex_change_summary_stale

P3, `for: 15m`. Expr: `(time() - stellarindex_change_summary_last_success_unix{job="stellarindex-aggregator"}) > 1800 and stellarindex_change_summary_last_success_unix{job="stellarindex-aggregator"} > 0`. No pass upserted any entity for 30 min (`stellarindex_change_summary_passes_total{outcome="failed"}` usually rising); explorer delta strips serve frozen rows. `partial` passes are normal.

### Check

```sh
systemctl is-active stellarindex-aggregator
journalctl -u stellarindex-aggregator --since "-30min" | grep 'change-summary pass had failures'
```

The warn carries `first_err`.

### Likely causes

- `no closed observations in window` for every entity: `prices_1m` is not advancing (check price CAGG refresh and ingest freshness).
- Postgres error: reachability, lock contention, or missing `change_summary_5m` migration.
- Aggregator down: [silent](#stellarindex_aggregator_silent).

### Fix

1. Fix the cause; the next 5-minute pass upserts every entity.
2. Verify `stellarindex_change_summary_last_success_unix` advances within 5 min.

To clear a bad all-time high or low (`change_summary_5m` ratchets `ath`/`atl` with `GREATEST`/`LEAST`, so only deleting the row clears it; the worker rebuilds from 30 days within 5 min; dry run unless `-write`):

```sh
stellarindex-ops change-summary-reset -config /etc/stellarindex.toml -entity-type coin -entity-id crypto:XLM -write
```

## stellarindex_decimals_guard_sweep_stale

P3, `for: 15m`. Expr: `(time() - stellarindex_decimals_guard_sweep_last_success_unix{job="stellarindex-aggregator"}) > 2700 and stellarindex_decimals_guard_sweep_last_success_unix{job="stellarindex-aggregator"} > 0`. The decimals guard (`internal/decimalsguard`, 15 min sweep) has not completed a pass in 45 min: never armed (ClickHouse dial retrying or startup Backfill) or wedged. A gauge of 0 means deliberately disabled and is excluded.

### Check

```sh
journalctl -u stellarindex-aggregator | grep decimals-guard
```

Look for `decimals-guard: ClickHouse decimals resolver unavailable` / `decimals-guard started` / `decimals-guard exited with error`, and check ClickHouse reachability.

### Fix

1. Restart the aggregator if wedged.
2. Rest: [dex.md#dex-nonstandard-decimals](dex.md#dex-nonstandard-decimals).

## stellarindex_nonstandard_decimals_correction_failing

P3 ticket, `for: 5m`. Fires on any of: increase over 15 m of `stellarindex_nonstandard_decimals_cache_refresh_failures_total` (API cache refresh against Postgres failing), `stellarindex_price_serve_declined_nonstandard_decimals_total` (should be permanently zero; regression signal), or `stellarindex_nonstandard_decimals_lockstep_mismatch_total{site,asset}` (lake `decimals()` and the `nonstandard_decimals_assets` projection disagree for `asset`; only this arm names the token). New non-7-decimal tokens may serve raw, skewed ratios.

### Check

```sh
curl -s http://localhost:9465/metrics | grep -E 'nonstandard_decimals_cache_refresh_failures_total|price_serve_declined_nonstandard_decimals_total'
journalctl -u stellarindex-aggregator | grep decimals-guard
```

For a lockstep hit read the ERROR `decimals-guard: nonstandard_decimals_assets row DISAGREES with the lake` for `persisted_decimals` vs `lake_decimals`.

### Fix

Mitigation, hand-seeding and the lockstep `site` meanings: [dex.md#dex-nonstandard-decimals](dex.md#dex-nonstandard-decimals).

## stellarindex_nonstandard_decimals_partial_alias_family

P3 ticket, `for: 5m`. `stellarindex_nonstandard_decimals_partial_alias_family_total` rose: `nonstandard_decimals_assets` flags one spelling of an asset and not another. The lookup does not alias-fold, so a price or supply read under the unflagged spelling is served unscaled, off by a power of ten against the other leg. The counter rises on every 60 s cache refresh while the row is missing.

### Check

```sh
journalctl -u stellarindex-api --since '-30m' | grep 'UNFLAGGED alias'
```

The line carries `flagged` (the row that exists) and `unflagged_alias` (the row that is missing).

### Fix

Seed the missing spelling with the flagged row's decimals: [dex.md#dex-nonstandard-decimals](dex.md#dex-nonstandard-decimals). The alert clears 15 minutes after the next refresh sees the full family.

## stellarindex_decimals_guard_unconfirmed

P3 ticket, `for: 1h`. A correction write is stranded, or an unreadable asset's trading turned material in the last day.

- `stellarindex_decimals_guard_pending_writes`: a token's `decimals()` was confirmed non-7 and the `nonstandard_decimals_assets` write keeps failing. Its pairs are served uncorrected. The guard retries every 15 minutes.
- `stellarindex_decimals_guard_unresolved_asset_material`: the lake could not derive `decimals()` for a traded Soroban asset, and its trailing-24h USD volume across all its pairs reaches the price serve floor (`pricing_guard.substance_min_volume_usd`, default $1,000; any valued trade when the gate is off or its window exceeds 24h) or includes a trade with no USD valuation. Its pairs are priced on the 7-decimals assumption. An asset stays material for 24 h after the last sweep that found it so, so volume hovering at the floor tickets once instead of resetting `for:` on every dip. The alert fires for an asset that was not material at any time in the previous day, so a standing member does not ticket and a new one tickets for one day, named in the `asset` label. An asset no enumeration returns for 24 h leaves the set; if it trades again it is new and logged again.
- Below the floor an unresolved asset is counted in `stellarindex_decimals_guard_unresolved_asset` and logged, without a ticket, yet its price on the assumed scale is still served: `/v1/vwap`, `/v1/twap`, `/v1/ohlc` and charts flag it `thin_market`; `/v1/markets`, `/v1/pools` and `/v1/pairs` `last_price` and the `/v1/history` trade `price` carry no thin flag. `/v1/price` and asset prices withhold it unless `include_thin` is set.
- Restart: the 24 h hold is in memory and is lost. The first volume read after a restart decides again, and until a read succeeds an asset counts as material, so a Postgres outage lasting over an hour at restart tickets every unresolved asset.
- The floor is read from the aggregator's own `[pricing_guard]` table; the API applies its own. The reference deployment renders one `/etc/stellarindex.toml` that both binaries read, so they agree there; a deployment that configures them separately must keep `substance_min_volume_usd` and `substance_window_hours` equal.

### Check

```sh
journalctl -u stellarindex-aggregator --since '-7h' | grep -E 'failed to persist confirmed|not derivable from the lake'
```

Each line names the asset. The unresolved line is logged once per asset per process.

### Fix

Pending write: fix what the upsert error names (Postgres reachability, the table's CHECK); the next tick writes it. Unresolved asset: read the contract's `decimals()` yourself and, if it is not 7, hand-seed it: [dex.md#dex-nonstandard-decimals](dex.md#dex-nonstandard-decimals). A hand-seeded asset leaves the count on the next tick, and so does one the lake later answers for. An asset you checked and found to be 7 cannot be seeded; it stays in the count and stops ticketing after a day.

## stellarindex_customer_webhook_fanout_failing

P3, `for: 5m`. Expr: `sum by (event_type, reason) (increase(stellarindex_customer_webhook_fanout_failures_total[1h])) > 0`; one occurrence is worth a ticket. A subscriber got no delivery row written, so nothing retries and the event is lost to them until re-emitted. Delivery-attempt failures after a row exists are [`api.md#stellarindex_customer_webhook_delivery_failing`](api.md#stellarindex_customer_webhook_delivery_failing). Fan-out failure means no delivery row was written, so nothing retries; delivery attempts that do exist retry on a 15-attempt budget whose last retry lands ~4–8 h after the event.

`reason`: `enqueue` (one subscriber's INSERT failed), `list_subscribers` (every subscriber of that event type), `invalid_payload` (producer code bug), `queue_full` (the aggregator's off-tick fan-out queue had no room: the fan-out worker is stuck or Postgres is not answering), `price_unmeasured` (an `anomaly.freeze` whose pricing_guard substance read failed twice was not sent unguarded; see [`api.md#stellarindex_price_serve_substance_fail_open`](api.md#stellarindex_price_serve_substance_fail_open)).

### Check

```promql
sum by (event_type, reason) (
  increase(stellarindex_customer_webhook_fanout_failures_total[1h])
)
```

Each increment pairs with an ERROR naming the lost event:

```sh
journalctl -u stellarindex-aggregator --since '-2h' \
  | grep -E 'customerwebhook.fanout|fan-out lost'
```

For `enqueue` / `list_subscribers` check Postgres (connections, disk, statement timeout, grants):

```sh
ssh r1 'sudo -u postgres psql stellarindex -c "
  SELECT count(*) FROM webhook_deliveries WHERE created_at > now() - interval '\''1 hour'\'';
"'
```

### Likely causes

- Postgres saturated, disk full, statement timeout, or grants (`enqueue`, `list_subscribers`).
- Producer marshalling bug (`invalid_payload`).

### Fix

1. Fix the store first.
2. Find losses from the source of truth and compare the window with `webhook_deliveries` (expected rows that are missing are the losses): `anomaly.freeze` from `freeze_events`; `divergence.firing` from `divergence_runs`; `incident.sev1` / `incident.resolved` from incident markdown under `deploy/comms/`; `price.alert` from `price_alerts`.
3. Re-emit incidents with `stellarindex-ops emit-incident -slug <slug> -event <sev1|resolved> -write` (non-zero exit if the fan-out loses anything). Freeze and divergence have no re-emit command: contact the customer directly.
4. `invalid_payload`: find the call site from the log line and fix the marshalling. Do not make the fan-out blocking (it would stall the price pipeline).

See also [admin-audit-write-failing](api.md#stellarindex_admin_audit_write_failing).

## stellarindex_protocol_events_rollup_failing

P3 (informational), `for: 30m`. Expr: `sum(rate(stellarindex_protocol_events_rollup_sweeps_total{outcome="refresh_error"}[15m])) > 0` (sweeps every ~2 min). `events_24h` on `/v1/protocols` freezes.

### Check

```sh
curl -s localhost:9464/metrics | grep stellarindex_protocol_events_rollup_sweeps_total
journalctl -u stellarindex-aggregator --since -30min | grep -i "protocol-events rollup"
sudo -u postgres psql stellarindex -c '\d protocol_events_24h'
sudo -u postgres psql stellarindex -c 'SELECT source, events_24h FROM protocol_events_24h ORDER BY events_24h DESC;'
```

### Likely causes

- Postgres reachability or served-tier lock pressure (check what else fired).
- Migration 0086 not applied.

### Fix

1. Missing table: run `stellarindex-migrate -migrations /usr/local/share/stellarindex/migrations up` (deploy.yml auto-applies).
2. Postgres down or locked: follow the storage runbook. The next good sweep clears the alert; the full trailing-24h census is recomputed.

## stellarindex_lending_collateral_price_jump

Informational, no `for:`. Expr: `stellarindex_lending_collateral_price_jump > 0.10 or ... < -0.10`. A lending collateral asset's price moved more than 10% in 5 minutes against the 24h average: rule `vwap_5m_vs_24h` is the closed 5-minute on-chain VWAP against the 24h VWAP before it (window volume at least $1), rule `oracle_round_vs_24h` the latest Reflector DEX round against that 24h VWAP. Collateral is every reserve with `c_factor` > 0 in a pool whose reserves `/v1/lending` serves (a `protocol_contracts` Blend pool from a known Blend factory; a BLNT pool admitted by the BLNT factory or the in-code curated set, `factory_id` `curated`, excluding the named module contracts), re-read hourly. Pools are read curated first, then in deployment order (`first_ledger`), at most 64 pools per refresh, until 64 assets are watched, so a later pool cannot evict an earlier pool's collateral; past either cap the aggregator logs `collateral set reached a cap` at WARN once per refresh with `pools_unread_or_cut`: pools left unread (which may hold only assets already watched) plus pools whose new collateral did not fit. A failed refresh keeps the last good set and counts stage `collateral`. Prices are in USDC, directly or through XLM with XLM's own move divided out. This is a shadow detector: nothing is frozen, excluded or changed in what we serve.

Evidence for the 10% and $1: on USTRY from 2026-02-08 to 02-21, 0 of 1,201 windows passed 10% (largest 5.09%, a $0.00 trade); on 2026-02-22 the 00:10-00:15 window read about +9,987% (one 0.0501 USTRY trade at 106.74 against about 1.057), and the first borrow followed at about 00:21. The detector reads a window about 2 minutes after it closes, once `prices_1m` has materialised it, so live it would have fired at about 00:17: about 4 minutes before the first borrow.

Known property of this shadow signal: `prices_1m` aggregates every stored trade, including trades from sources we exclude when serving a price (`source_exclusions`, `[aggregate].excluded_sources`), so a move made only on an excluded source can fire here while the served price does not move.

Each window is read once, about 2 minutes after it closes; a trade ingested after that read never reaches the window, so a lagging ingest under-counts firings (shadow false negatives are understated, and the backtest, read after the fact, can show firings the live detector missed). If the detector's goroutine dies it stops updating and its last gauge values stay set until the aggregator restarts; `stellarindex_worker_panicked` (page) covers that.

### Check

```sh
curl -s localhost:9465/metrics | grep stellarindex_lending_collateral_price_jump
journalctl -u stellarindex-aggregator --since "-1h" | grep 'collateral price moved against its 24h average'
```

The log line carries `asset`, `rule`, `move_pct` and `window_end`. Read the window's trades from `trades` for that asset and window (bounded on `ts`): how many trades, how many distinct accounts, which venue.

### Likely causes

- A stablecoin depeg or a real market move (look at other venues and the asset's issuer news).
- A new listing's first trades, or a thin book where one small trade sets the price.
- A trade far from the market on a book a lending pool's oracle reads.

### Fix

Nothing to fix in our system. Record the firing with its counts for the 30-day shadow review. Backtest per asset per month: `scripts/ops/collateral-price-jump-backtest.sql` (read-only; results recorded here).

## stellarindex_lending_collateral_price_jump_read_errors

Informational, `for: 15m`. Expr: `sum by (instance, stage) (increase(stellarindex_lending_collateral_price_jump_read_errors_total[10m])) > 0`. It fires only when reads fail in every 10-minute span for 15 minutes, which at one evaluation per 5-minute window means three or more failing windows in a row; one bad window (which can count one error per reserve) clears after 10 minutes without firing. The shadow detector's reads failed: `collateral` (pool and reserve-config reads; the last good set is kept), `vwap` (`prices_1m`) or `oracle` (`oracle_updates`). Affected assets have no observation for those windows. Nothing served depends on it.

### Check

```sh
journalctl -u stellarindex-aggregator --since "-1h" | grep 'collateral jump:'
```

### Fix

Clear the Postgres fault (the storage runbook covers each). The next window reads again; there is nothing to catch up.

## Related

- [Alerts catalogue](../alerts-catalog.md)
