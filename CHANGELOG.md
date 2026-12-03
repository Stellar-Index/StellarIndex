# Changelog

All notable changes to Stellar Index will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to SemVer (`vX.Y.Z`) — for binary releases
as well as the `pkg/*` compatibility promise. See
[docs/architecture/semver-policy.md](docs/architecture/semver-policy.md)
for the rationale.

Every release lists the Stellar protocol version it was tested
against.

Only the five most recent releases are kept here; older sections
live at their tags (`git show v0.89.0:CHANGELOG.md`) and on GitHub
Releases. `[Unreleased]` is written at the release cut from commit
subjects, not per PR — see CONTRIBUTING.md §Changelog.

---

## [Unreleased]

## [v0.160.3] - 2026-12-03

Tested against Stellar protocol 30. No migrations; the schema version stays at 248. No `pkg/*` break.

### Fixed

- **aggregator:** a pair whose over-spread minutes hold more than 150,000 raw trades no longer serves truncated 5m, 1h and 24h VWAPs for as long as the burst stays in the window. The rows of a resolved minute are kept across ticks and served while the minute's sums are unchanged, so a tick reads only new or changed minutes; a burst larger than one tick's read budget fills over the next few ticks and is flagged `truncated` with `covered_from` until it has. A window stands on its own 150,000 rows plus a 1,000,000-row pool shared by the tick. New metrics `stellarindex_aggregator_tick_duration_seconds` and `stellarindex_aggregator_wide_minute_cache_rows` (#4571).
- **monitoring:** the trade-source freshness check ignores the two backfill-only price sources, which never trade live (#4569).

## [v0.160.2] - 2026-12-03

Tested against Stellar protocol 30. No migrations; the schema version stays at 248. No `pkg/*` break.

### Fixed

- **ops:** `backfill-external -source poloniex_via_btc` can reach the XLM/USD days that have no exchange fill but share a week or month with some. `-allow-mixed-rollups` narrows the mixed-bucket check to the run's own days; the week and month bars at those edges then combine both kinds and name both in `sources`. The source's first span runs from 2014-08-11 to 2017-02-14. A day that holds exchange fills is still refused.

## [v0.160.1] - 2026-12-03

Tested against Stellar protocol 30. No migrations; the schema version stays at 248. No `pkg/*` break.

### Fixed

- **explorer:** the candle chart's All window asks for the API's bar ceiling instead of a fixed five-year span, so a pair with older history draws from its first bar. XLM/USD drew from late 2021 although `/v1/ohlc` serves it from 2014.
- **ops:** `backfill-external -source poloniex_via_btc` also accepts a window inside 2017-08-23 to 2018-02-16, the months Kraken's XLM/USD market was closed, so the derived daily series can fill that hole. A window that bridges the two spans or touches a day with Kraken fills is still refused.

## [v0.160.0] - 2026-12-02

Tested against Stellar protocol 30. No migrations; the schema version stays at 248. No `pkg/*` break.

### Changed

- **indexer:** served data follows a closed ledger sooner. The ledgerstream cursor is committed when a ledger's last row lands instead of when the next ledger arrives, the ClickHouse live sink flushes a lone ledger at once (at most one such flush per 2 s; a backlog still batches), and each projector source cycles when both the cursor and the lake hold a new live ledger. The 5 s projector timer remains as the fallback. The cursor is also held below a ledger whose `soroban_events` rows are not yet written, which closes a window where a hard kill could resume past them. No row changes.

### Fixed

- **explorer:** on `/network`, each protocol upgrade is a dated rule with a short label placed on its own day, close labels step onto a second row, and no label is clipped by the pane edge. The three network charts use compact axis numbers.

## [v0.159.0] - 2026-12-02

Tested against Stellar protocol 27. No migrations; the schema version stays at 248. No `pkg/*` break.

### Changed

- **explorer:** `/divergences` shows the Δ% history chart first, with a pair picker in its header listing every pair on the board and its number of reference sources. A failed refresh keeps the last chart and says it could not refresh. Series points are sorted and de-duplicated before they reach the chart.
- **ci:** the status hostname serves only the status and incident pages; every other path redirects to the same path on the main site. The status build is produced from the explorer deploy's own export, checked for provenance, deployed to a candidate label and smoked before the production label, and the daily crawl fails when it is older than the site.

### Fixed

- **api:** `GET /v1/diagnostics/ingestion` computes each source's `live_lag_seconds` from the close time of the ledger it has processed, read from `ledger_ingest_log`, instead of the newest lake ledger at or before it. The figure never under-states the lag, and the lag and `as_of` are measured against one instant. The status page polls it every 15 s and adds only the snapshot age beyond its normal serving age.
- **api:** `GET /v1/pools?asset=` first pages in volume order are cut from one cached, indexed listing of every pool instead of one store scan per asset. Requests wait on its single fill, fall back to the per-asset scan when the fill fails, and the listing is warmed first after a restart. Rows, order and flags are unchanged.
- **api:** `GET /v1/rwa/assets` no longer withholds every contract asset's price when one contract's storage-supply reading cannot complete. Valuation ends early enough to leave the directory gate its budget, each supply read waits at most 2.5 s and is unread for its own row only, and a large contract's first liveness lookup can finish in the background. A failed directory lookup still withholds every row.
- **monitoring:** `stellarindex_decimals_guard_unconfirmed` tickets an asset whose decimals cannot be derived only when its trailing-24h USD volume reaches the price serve floor, a trade has no USD valuation, or its volume has not been read. Materiality is held for 24 hours. The runbook lists the surfaces that serve an assumed-scale price below the floor without a thin-market flag.
- **explorer:** the home page's recent trades panel picks the first three on-chain markets, so it no longer waits on markets that have no served trade history.
- **explorer:** donut charts draw each slice as its own arc, removing the wedge that appeared where small slices met the top of the ring.

