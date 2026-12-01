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

## [v0.151.0] - 2026-11-30

Tested against Stellar protocol 27. No migrations; the schema version stays at 248. No `pkg/*` break.

### Added

- **api, explorer:** `/v1/rwa/assets` carries curated per-company figures beside the verified totals, and a separately labelled `face_value` block. `stellarindex-ops curated-rwa-sync` reads the curated query (#4516).
- **api, explorer:** `/v1/diagnostics/ingestion` reports `last_processed_ledger` and `live_lag_seconds` per source. The status page's coverage table shows a "Verified" tick and a "Live lag" column in place of "Data age" (#4520).
- **api, explorer:** a TTL-archived lending reserve, backstop balance or pool instance is served at its last written state and counted in totals, marked `archived` with `archived_entries` and `last_write_ledger`. An archived reserve does not rank on the rates and yields routes (#4523).
- **api:** `/v1/readyz` reports an informational `warm` field (`running`, `done`, `off`) (#4518).

### Changed

- **api:** a lending reserve whose price is stale is left out of every USD total on the lending routes; the total is flagged `lower_bound` and the reserve is listed under `excluded` with reason `price_stale`. `flags.stale` is set only when the data itself is old or every price is stale (#4517).
- **api:** a lending response whose total is a lower bound only because an item cannot be valued is no longer marked degraded: it is cacheable (`max-age=30, s-maxage=60`) and does not count in the degraded-response metrics. A failed or partial read, including an entry that does not decode, still does (#4521).
- **ci:** the release gate passes a NOT PROVEN weekly SLA proof with a warning when every availability row passes, each missed latency row was over target for at most 1.0 % of the window and no endpoint repeats a miss from the preceding proof. The proof generator writes a machine-readable record beside each document (#4519).

### Fixed

- **api, ci:** the post-start warm covers every read the explorer build makes, and the deploy workflow waits for it before dispatching the build, so a deploy no longer serves the build from cold caches (#4518).
- **api:** the served-price guard retries its baseline read once on a stale pooled connection before serving a candidate unguarded; `stellarindex_pricingguard_trailing_fetch_recovered_total` counts the recoveries (#4522).
- **ops:** the data-freshness check gives the Spiko NAV source a four-day bound, so a source that publishes on business days does not raise `stellarindex_data_source_stale` over a weekend (#4515).

## [v0.150.0] - 2026-11-30

Tested against Stellar protocol 27. No migrations; the schema version stays at 248. No `pkg/*` break.

### Changed

- **api:** `GET /v1/lending/protocols` is rebuilt by the self-prewarm on every pass, so a reader on this little-read route gets a value inside its fresh window instead of the previous reader's snapshot. Degraded responses from it and from the pool backstop and auctions routes now count under a named reason (`partial_read`, `refresh_failed`, `source_stale`) where they counted `other` (#4511, #4512).
- **api:** an issuer NAV's age is counted in missed weekdays: labelled stale after more than one, refused as `reference_expired` after more than three. A holiday weekend no longer expires a figure. For a source that stamps every response with a new time the age runs from when the figure last changed, so a figure that stops moving goes stale and expires (#4513).

### Fixed

- **ops:** `ch-entry-history -lending-only` and the scheduled lending writer bring a newly deployed pool's interest rows up to the watermark themselves instead of stopping until `-interest-pool` was run by hand. A timer run shares its 100,000-ledger backlog across uncovered pools; the watermark still never passes an incomplete pool (#4512).
- **aggregator, monitoring:** issuer NAV rows no longer register as unmapped oracle streams, which raised `stellarindex_oracle_stream_unmapped` for a source that has no oracle mapping to make. `stellarindex_issuer_nav_stale` uses the same missed-weekday count as the API (#4513).

