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

