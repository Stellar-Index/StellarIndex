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

## [v0.158.0] - 2026-12-01

Tested against Stellar protocol 27. No migrations; the schema version stays at 248. No `pkg/*` break.

### Fixed

- **api:** `GET /v1/status` counts an on-chain source as active when its contract is quiet and its reader is current: projector lag at most 256 ledgers, a non-error projector cycle in the last 15 minutes, and a ledger cursor that advanced in the last 5 minutes. It counted a source active only on events in the last seven days, so a dormant contract set `freshness_status` to `degraded`. A reader that is behind, hung, failing or fed by a stalled ingest still reads inactive; off-chain connectors keep the event rule.
- **monitoring:** `stellarindex_derived_index_watermark_missing` excludes the `contract_invocations` index while its history has not been built. Built indexes still alert after 30 minutes at zero. Remove the matcher once the index is backfilled.

## [v0.157.0] - 2026-12-01

Tested against Stellar protocol 27. No migrations; the schema version stays at 248. No `pkg/*` break.

### Fixed

- **api:** a chart, OHLC, price-at or history read with an empty series reads every coverage floor it needs in one statement; it read one pair at a time, about 400 ms for a typical asset. At most six such statements run at once, and a lookup that panics is a failed lookup instead of a crash (#4545).
- **storage:** the `contract_storage_supply` refresh skips the TTL lookup for entries that cannot have changed since the last fill, and repeats a full lookup at least hourly. For a large contract the lookup read about a sixth of the TTL table on every refresh and timed out when the host was busy. A failed fill's error carries the time spent in each step (#4546).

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

