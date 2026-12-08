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

## [v0.164.0] - 2026-12-08

Tested against Stellar protocol 30. No migrations; the schema version stays at 249. No `pkg/*` break.

### Fixed

- **api:** `/v1/assets` no longer carries `flags.stale` between cache cycles when nothing failed (#4618). A cached page is rebuilt when its rows fall due instead of a full page TTL later, so a page requested at least every 10s is not replayed over rows past their stale bound. A page requested less often can still carry the flag once per rows cycle.
- **api:** `/v1/lending/pools/{pool}/top-accounts` and the account-position reads behind earnings, bad debt and rates use a pool's reserve list when that ledger entry is TTL-archived (#4618). Ten Blend pools answered `reserve_list_unreadable` with no rows; an archived entry keeps its stored value until restored. An absent or undecodable list is still unreadable.

### Added

- **explorer:** the Blend and BLNT lending pages show the backstop in USD, marked as a lower bound when the API says so, and say how many pool backstops are left out where it is not valued (#4617).

## [v0.163.0] - 2026-12-08

Tested against Stellar protocol 30. No migrations; the schema version stays at 249. No `pkg/*` break.

### Changed

- **api:** `/v1/price` answers a market with no trade in the last week from its latest recorded day in `trade_pair_days` instead of walking every `trades` chunk in the bound (#4613). It applies once `stellarindex-ops trade-pair-days-build -write` has marked the table built and while its trigger is enabled; otherwise the walk runs as before. The result is the same either way.

### Added

- **ops:** `scripts/ops/trade-pair-days-compare.sql` compares the full walk with the `trade_pair_days` answer for every market the table lists (#4613). Run it, and `trade-pair-days-build` without `-write`, after any load that could bypass the trigger on `trades`.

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

