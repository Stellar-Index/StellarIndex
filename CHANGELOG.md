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

## [v0.149.0] - 2026-11-30

Tested against Stellar protocol 27. Migration 0243 adds two columns to `price_source_contributions`, `truncated` (boolean, NOT NULL, default false) and `covered_from` (timestamptz, NULL unless truncated), taking the schema version from 242 to 243; existing rows read as not truncated. Migrations 0244–0248 add the daily-FX tables (`fx_observation_fetches`, `fx_observations`, `fx_source_policy` with its seed, `fx_quotes_archive`) and two nullable columns plus NOT VALID checks on `fx_fixings` (`binds_at`, `provider`), taking the schema version to 248; nothing reads them while `forex.primary` keeps its default. The new ClickHouse table `stellar.contract_invocations` is created by the lake sink when it opens, so no manual DDL is needed. No `pkg/*` break: every API change below is additive.

### Added

- **api:** `GET /v1/contracts/{id}/invocations` lists the calls whose callee is the contract, newest first, keyset-paged, with an optional `?function=` filter and `limit` 1-200 (default 50). `GET /v1/tx/{hash}/invocations` returns every call in one transaction as a flat pre-order list with `depth` and `call_path`. Both state their coverage, and the explorer renders each (#4494)
- **storage:** the lake sink now rebuilds each Soroban operation's executed call tree from diagnostic events into the new `stellar.contract_invocations` table, failed transactions included, and counts transactions whose trace was cut short or missing (#4492)
- **api:** `GET /v1/oracle/board` lists every market a public oracle published in the trailing 7 days, ordered by how many oracle sources cover it, each beside our `/v1/price` answer and the divergence in basis points. `/divergences` in the explorer renders it. The divergence worker, its alerts and its pair set are unchanged (#4495)
- **api:** `GET /v1/protocol-incidents` and `GET /v1/protocol-incidents/{id}` serve a versioned registry of protocol incident records, filterable by `?protocol=` and `?contract=`. It opens with the YieldBlox pool oracle exploit and the Comet pool exploit, and the explorer renders both. `/v1/incidents` (our own outages) is unchanged (#4497)
- **api:** `/v1/price` prices a `crypto:<TICKER>` that was unpriced, or priced only by a declared peg, from the ticker's one vetted Stellar issuance. The row echoes the ticker and carries `price_tier: stellar_issuance` and `issuance_asset_id`. A pair with no price keeps the price-not-found type and gains a `reason` of `no_observable_market` or `ambiguous_issuance` (#4502)
- **api:** `GET /v1/oracle/streams` rows carry `first_seen_at` (omitted when the registry has no row, and a lower bound for a stream that predates it), plus `oracle_only: true` and `published_name` on `raw:<symbol>` rows we do not price. Existing fields and ordering are unchanged (#4505)
- **api:** `/v1/rwa` takes a reference NAV directly from two issuers' public APIs (Spiko share classes, Etherfuse bonds), bound by exact contract or (code, issuer), converted to USD at a dated FX rate and credited to the issuer. An issuer NAV more than 20% from the series' previous value, dated in the future, or older than five days is refused; new statuses `reference_outside_listing_bound` and alert `stellarindex_issuer_nav_refused` (#4507).
- **api:** three contract-identified RWA tokens (XAUm, deJTRSY, deJAAA) take their reference value from an on-chain oracle feed bound by contract address and pinned to one oracle source, and appear in `/v1/rwa/history`. A feed outside 3x of the listing price is refused; new statuses `reference_uncorroborated` and history reason `decimals_unavailable`. `/v1/rwa/history` now honours operator source exclusions for every member (#4508).
- **api, storage, ops:** groundwork for daily central-bank FX reference rates behind `[forex] primary` (default unchanged, so served answers are the same): a daily rates client that keeps exact decimal text, per-currency source policy with dated pegs, binding-time selection on every fiat read path, a 124-hour age limit for daily rows, and the ops commands `fx-flip-check` and `fx-history-backfill -source frankfurter-v2` (dry run, resumable, archives each row before overwriting it) (#4509).

### Changed

- **api:** `/v1/price`, `/v1/price/batch` and SEP-40 `lastprice` now withhold a thin on-chain asset on the cached off-chain-quoted path (a Redis VWAP or a cross over it), the same verdict the asset listing applies. No default pair is affected; `include_thin=true` admits it with the thin-market fields (#4503)
- **aggregator:** wide minutes are now read to the end in pages under a 150,000-row budget per target and window, shared by the target's stablecoin-proxy legs, instead of ten reads of at most 10,000 rows. The unresolved wide-minutes counter carries a `cause` label (#4496)
- **aggregator:** a truncated window's coverage mark now reaches composites such as BTC/GBP and ETH/GBP, which no longer serve truncation as unknown, and `price_source_contributions` stores it in `truncated` and `covered_from` (#4498)
- **ci:** `lint-lake-dedup` watches `stellar.contract_invocations` (#4493)
- **deps:** the explorer npm minor/patch group, 16 updates, including next 16.4.6, eslint 10.15, vitest 5.1 and tailwindcss 4.3.5 (#4499)
- **deps:** the pinned workflow actions minor/patch group, 5 updates, SHA pins kept (#4318)

### Fixed

- **ops:** `ch-backfill` stops at the first ledger that fails to extract and exits non-zero naming it, instead of printing a line and writing every later ledger. `ch-full-backfill.sh` resumes by re-running the window (#4504)
- **explorer:** test-net pages no longer preload `/v1/price`, which returned 404 there on every load, and the archival-node preflight refuses an API bound off loopback while the trusted proxy CIDRs are loopback-only (#4501)
- **api:** fiat/fiat crosses carry `price_type: reference_rate`; a cross whose tip FX leg is stale is withheld as `price-withheld` with reason `fx_leg_unavailable` instead of served (#4506).

### Security

- **deps:** the Go minor/patch group, 17 updates (pgx 5.13, go-redis 9.24, grpc 1.85, clickhouse-go and others), moves `golang.org/x/net` to v0.63.0 and `go-jose/v4` to v4.1.6, past the versions the vulnerability scan flags (#4500)

