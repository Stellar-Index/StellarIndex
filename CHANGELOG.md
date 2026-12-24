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

## [v0.165.0] - 2026-12-24

Tested against Stellar protocol 30. No migrations; the schema version stays at 249. No `pkg/*` break.

Before deploying to a lake with history, apply `deploy/clickhouse/tx_hash_lookup.sql` and fill it in the order that file gives. Without it `GET /v1/tx/{hash}` stays right but slow, and the MEV and `trades.tx_index` lookups fail.

### Changed

- **storage:** transaction lookups read `stellar.tx_hash_lookup`, keyed on the raw 32-byte hash, in place of `stellar.tx_hash_index`, which held each hash as 64 hex characters and about 2.9 copies per transaction (#4651). The old table can be dropped once no older binary may run.
- **api:** first volume-ordered `/v1/pools` pages filtered by `base` or `quote` are served from the shared pools listing instead of their own scan (#4646).
- **api:** a liquidations page reads its assets' prices concurrently (#4649).
- **ops:** every API proxy drops `CF-IPCountry`, and the test-net proxy can resolve the client address behind Cloudflare, off by default. The privacy page describes the edge (#4647).

### Fixed

- **indexer:** `savUSD_FUNDAMENTAL/USD` is registered as savUSD against the dollar, and the bare feed is quoted in avUSD (#4644). Rows stored earlier need the `projected-rebuild` its pull request describes.
- **ops:** the ledger exporter restarts after a clean exit too (#4645), and the nightly archive checks retry once after the next fill (#4643).

### Added

- **ops:** `lake-slice-check` proves that every ledger change in a lake partition survives its deduplication, before and after the merge (#4642, #4650).

## [v0.164.1] - 2026-12-21

Tested against Stellar protocol 30. No migrations; the schema version stays at 249. No `pkg/*` break. Built with Go 1.27.5.

### Fixed

- **storage:** the account-cohort rollup's movements walk pins its join build side to the cohort membership (#4631). On the newest, partly filled ledger window the planner built from the movements instead, memory followed the window's size, and the cycle failed at its 8 GiB budget, leaving the previous snapshot served.
- **ops:** the crawl guard covers every per-item explorer route, flags a network for many lone one-item readers rather than any twenty items, flags a /20 only for a spread crawl, skips networks it already throttles and counts a shared item once (#4625).
- **monitoring:** `stellarindex_oracle_stream_unmapped` and `stellarindex_oracle_stream_new_mapped` carry `scope: observation`, so `/v1/status` lists them under `observations` rather than in the incident counts (#4630).

### Security

- **build:** Go 1.27.5 and `golang.org/x/net` 0.64.0 (#4633), for standard-library advisories GO-2026-7037, 7038, 7039, 7049, 7051 and 7052.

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
