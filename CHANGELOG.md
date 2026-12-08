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

## [v0.162.0] - 2026-12-08

Tested against Stellar protocol 30. Migration 0249; the schema version is 249. No `pkg/*` break.

### Added

- **storage:** migration 0249 adds `trade_pair_days`, each market's latest trade day in each stored direction, kept by a trigger on `trades` (#4610). Nothing reads it yet.
- **ops:** `stellarindex-ops trade-pair-days-build` records the latest day for trades stored before the trigger and marks the table built (#4611). It is a dry run without `-write`.

### Fixed

- **api:** the `/v1/markets` listing computes its lower-bound volume flag with one join instead of one probe per market (#4612). The statement took about 17 s on the reference deployment and its background refresh timed out; it now takes about 1 s and returns the same rows.

## [v0.161.1] - 2026-12-07

Tested against Stellar protocol 30. No migrations; the schema version stays at 248. No `pkg/*` break.

### Fixed

- **aggregator:** a freeze release whose first attempt to close its `freeze_events` row failed now closes the row at the release time when it is retried, not at the retry time; a pair with several frozen windows closes at its last window's end (#4606). A retried close stores no release ledger.
- **api:** for a market frozen in some windows only, `/v1/price` serves the held value of the shortest window that is still frozen and reports `frozen: true` with that window's `window_seconds`, instead of a value from a window that is not frozen (#4607). A market frozen because a leg of its route is frozen is still treated as frozen in every window.

## [v0.161.0] - 2026-12-07

Tested against Stellar protocol 30. No migrations; the schema version stays at 248. No `pkg/*` break.

Operator action after deploy: `projector-replay -source aquarius -from 65856480` (#4601), then the liquidity-only correction in `docs/operations/runbooks/projector.md` for aquarius from ledger 52728375 (#4604), and `projector-replay -source redstone -from 65767678` (#4585).

### Added

- **api:** `/v1/status` lists a firing alert whose rule is scoped `observation` (a condition at a third party) under `observations`, outside the incident counts; a page is never an observation (#4583). An upstream contract upgrade (`stellarindex_wasm_drift`) is scoped that way and the daily drift run no longer fails its unit once it has written its metric (#4602).
- **indexer:** the earnUSDC dollar series is carried on the share-price feed (#4585).
- **indexer:** Aquarius `rewards_gauge_kill_claim` / `rewards_gauge_unkill_claim` decode as the gauges-claim switch events, and the four pool and router builds of the 2026-12-07 upgrade are in the audited set (#4601).
- **aggregator:** `marker_loss_holds` (off by default) holds a freeze whose marker has disappeared (#4594); the deploy template can set it (#4595).
- **ops:** `freeze-unfreeze` has a bulk mode (#4590). A crawl throttle for account routes trusts Cloudflare addresses only when proxied and passes only a key the API would read (#4576, #4578).
- **docs:** the API guide lists the routes that can still quote a frozen market (#4603).

### Fixed

- **indexer:** Aquarius classic and stable pools' `deposit_liquidity` / `withdraw_liquidity` bodies are read shares first. Stored `aquarius_liquidity` rows held the share amount as token 0's amount and each amount one position late; no served route reads those columns (#4604).
- **aggregator:** an automatic freeze release is finished on later ticks (#4591); a freeze row closes only under its lock and only when unheld (#4592); a hold that lapsed during a stall costs no ladder rung (#4593); the freeze webhook hook runs off the price tick (#4588).
- **storage:** token decimals are read from the `Meta` variant key as well (#4580); liveness lookup keys go to ClickHouse as an external table (#4584).
- **explorer:** a rate-limit answer (429) is retried once, like a shed 503 (#4577).
- **ops:** the aggregator soft memory limit is 6G (#4581).
- **ci:** the unit-test binaries get 20 minutes (#4582).

## [v0.160.4] - 2026-12-04

Tested against Stellar protocol 30. No migrations; the schema version stays at 248. No `pkg/*` break.

### Fixed

- **api:** a `/v1/price/batch` read of many dormant pairs no longer takes 1.3-2.0 s. The store remembers for 15 minutes (was one) that a pair has no trades older than the recent window, and the restart warm asks the explorer build's price batches once. A dormant pair whose older trades are backfilled reads as having no last trade for up to 15 minutes (#4574).
- **ci:** the container pre-push check runs on a Linux amd64 Docker host (#4573).

## [v0.160.3] - 2026-12-03

Tested against Stellar protocol 30. No migrations; the schema version stays at 248. No `pkg/*` break.

### Fixed

- **aggregator:** a pair whose over-spread minutes hold more than 150,000 raw trades no longer serves truncated 5m, 1h and 24h VWAPs for as long as the burst stays in the window. The rows of a resolved minute are kept across ticks and served while the minute's sums are unchanged, so a tick reads only new or changed minutes; a burst larger than one tick's read budget fills over the next few ticks and is flagged `truncated` with `covered_from` until it has. A window stands on its own 150,000 rows plus a 1,000,000-row pool shared by the tick. New metrics `stellarindex_aggregator_tick_duration_seconds` and `stellarindex_aggregator_wide_minute_cache_rows` (#4571).
- **monitoring:** the trade-source freshness check ignores the two backfill-only price sources, which never trade live (#4569).

