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

## [v0.156.0] - 2026-12-01

Tested against Stellar protocol 27. No migrations; the schema version stays at 248. No `pkg/*` break.

### Added

- **api:** a `/v1/chart` read slower than 200 ms logs its time by phase, and `stellarindex_api_chart_slot_wait_seconds` records the wait for a rebuild slot. `stellarindex_api_cache_ops_total` gains `result="coalesced"` for a read that waited on another request's build; it was counted as a hit (#4543).
- **api:** the post-start warm covers the charts the embed pages read (#4543).
- **monitoring:** the API exports eight derived-index watermarks at start and every five minutes, so `stellarindex_derived_index_watermark_missing` no longer goes silent after a restart (#4541).

### Fixed

- **api:** a response to a request the client abandoned is counted under `request_cancelled`, and the degraded-ratio alerts leave that reason out of both sides of the ratio. The lookup failure it caused logs at debug unless the request had run five seconds (#4541).
- **storage:** TTL liveness for a contract's storage entries is one lookup for any key count; it was a serial read per 1,500 keys and timed out the `contract_storage_supply` refresh for a large contract under load (#4542).
- **api:** a warm lane no longer gives up on a fill that is still running, which let a third fill start (#4543).

## [v0.155.0] - 2026-12-01

Tested against Stellar protocol 27. No migrations; the schema version stays at 248. No `pkg/*` break.

### Changed

- **api:** an expired `/v1/chart` entry is served for up to 60 seconds, marked `X-Stellarindex-Cache: STALE`, while one rebuild runs in the background, and at most eight chart builds run at once. A served chart trails a fresh read by at most 60 seconds past the moment the two could differ and is never older than 15 minutes (#4539).
- **aggregator:** under the daily fiat primary a currency resolved from the multi-bank blend carries its newest published fixing for up to five days, as single-provider currencies do, and every carried rate keeps its own value date in the snapshot and in `fx_quotes` (#4538).

### Fixed

- **api:** the post-start warm no longer reports `incomplete` because some listed pairs have no chart. A 404 is not a client error for the verdict; a warm with no successful read, or with more than half of a phase's reads answered 404, reports `incomplete` (#4539).
- **ops:** `fx-flip-check` no longer reports blend currencies as withheld when it runs shortly after 00:00 UTC (#4538).

## [v0.154.0] - 2026-12-01

Tested against Stellar protocol 27. No migrations; the schema version stays at 248.

### Changed

- **api:** `/v1/chart` answers are cached until the first of their next bucket close, one view refresh interval, and 15 minutes. A replayed body, including its thin-market label, can be that old; `as_of` is the time the body was built. `market_cap` charts are not cached (#4535).
- **api:** the post-start warm reads each listed pair's chart and reports `incomplete` when more than 2 % of its reads are rejected with a client error (#4535).
- **ops:** `fx-flip-check` skips the base ticker, judges a peg by the rule production applies, and fails a peg whose constant is more than 2 % from any witness or more than 5 % from the stored rate (#4534).

### Removed

- **api, explorer, ops (breaking):** the curated RWA series read from an external query. Response fields `curated`, `curated_assets` and rows' `curator`, the enum values `third_party_curated`, `third_party_curator`, `curator_uploaded_price` and `reference_is_a_curator_price`, the `curated-rwa-sync` subcommand, the `[external.dune]` config table and the explorer panel are gone. A config that still has the table loads with a warning. `pkg/client` loses the matching exported types, among them `RWACurator` and `RWACuratedCensus` (#4536).

## [v0.153.0] - 2026-11-30

Tested against Stellar protocol 27. No migrations; the schema version stays at 248. No `pkg/*` break.

### Added

- **api, ops:** fiat reference rates can be switched to central-bank daily fixings at a configured `switch_at` instant, identical on every host. Until that instant is set and reached nothing served changes. New operator subcommands `fx-flip-check` and `fx-history-backfill` verify a host before the switch and re-derive the fiat history after it (#4531).

### Fixed

- **api:** after the post-start warm ends, the asset listing and every asset detail it lists are re-read once a minute for 30 minutes, so the explorer build no longer reads asset pages whose 120-second cache entries had expired. The cache lifetime and `/v1/readyz` are unchanged (#4532).

## [v0.152.0] - 2026-11-30

Tested against Stellar protocol 27. No migrations; the schema version stays at 248. No `pkg/*` break.

### Changed

- **api, explorer:** a stale price on the lending routes is reported on the object it values. The protocol token carries `price_stale`, and a stale-priced backstop entry is left out of `backstop_total_usd` and listed under `excluded`. The envelope's `flags.stale` is set only when the state or the cache is old or every price in the response is stale; before, one stale token price marked the whole of `/v1/lending/protocols` stale (#4528).
- **api:** `warm` on `/v1/readyz` gains the value `incomplete`, reported when a listing did not answer or fewer than 98 % of the warm's reads returned 200 (#4529).

### Fixed

- **api, ci:** the post-start warm for the explorer build no longer exhausts the shared fill slots and reports `done` on a failed run. Fill-backed reads use two lanes, failed reads are retried within a 15-minute budget, and the warm's own requests are exempt from the anonymous rate limit through a per-process token (#4529).

