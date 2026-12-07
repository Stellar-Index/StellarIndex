---
title: Aquarius — contract & event verification
last_verified: 2026-07-05
status: current
---

# Aquarius — contract & event verification

> **For the Aquarius team:** this is how Stellar Index attributes Aquarius
> pools and the router. The pool set is now pinned (router-anchored,
> cross-checked against your registry API); the remaining asks are
> ratification + one identification question — see the bottom of
> "Verification 2026-07-05".
>
> - **Enumeration method:** router-anchored (the router's own events
>   announce every pool in their data payload), cross-checked against the
>   protocol's public registry API and per-contract WASM hashes — see
>   "Verification 2026-07-05" below.
> - **Last verified:** 2026-07-05 (r1 lake, tip ledger 63,343,398).
> - **Gate status:** ✅ GATED (ADR-0035/0040, shipped 2026-07-05): trust
>   root = the router; in-code seed = the 395 router-announced pools
>   (census 2026-11-26: 332 classic + 63 concentrated); live
>   `add_pool` events self-register new pools. Deploy precondition: the
>   re-derive + foreign-row cleanup below.

## Router

| Role | Contract | Lake events |
|---|---|---|
| Liquidity-pool router | `CBQDHNBFBZYE4MKPWBSJOPIYLW4SFSXAXUTSXJN76GNKYVYPCKWC6QUK` | `swap`, `deposit`, `withdraw`, `config_rewards` ×52,492, `add_pool` ×338, `commit_upgrade`, `apply_upgrade`, `set_protocol_fee`, … (counts re-verified 2026-07-05; the 2026-06-12 pass saw only 6 `add_pool` because the lake's event backfill was still partial) |

The router is the user entry point; it proxies to the correct pool, which
emits the trade event.

## Pools

Pinned (census 2026-11-26, every canonical-router `add_pool` from the lake,
decoding `data.vec[0].address` and the type Symbol `data.vec[1]`):
**395 pools** — `constant` 281 and `stable` 51 in `aquarius.MainnetPools`
(332), `concentrated` 63 in `aquarius.MainnetConcentratedPools`. The two
lists are disjoint, and `internal/sources/aquarius/testdata/router_add_pool_census.tsv`
pins every row's type to its list. See "Verification 2026-07-05" for the
earlier registry cross-check + flagged non-registry emitters.

## ✅ Open question (2026-06-12) — RESOLVED 2026-07-05

The two questions this page used to carry are answered by the lake itself:

1. **Authoritative enumeration** = the router's `add_pool` events. The
   2026-06-12 pass saw only 6 because the lake's event backfill was
   partial; the full lake holds 338 announcing exactly the registry set.
2. **Is `trade` aquarius-only?** NO — the lake contains a parallel
   non-registry router deployment, a foreign-WASM look-alike fork, and a
   3-topic `trade` emitter. Topic-only matching was injectable; hence the
   identity gate.

## Events decoded

| Source (topic[0]) | Where it lands |
|---|---|
| pool `trade` | `trades` (source=aquarius) |
| pool `deposit` / `withdraw` / `update_reserves` | liquidity / reserves tracking |
| pool `reserves_sync` | `aquarius_reserves_sync` (migration 0128) — one row per position in the synced vector |
| router `add_pool` | pool registration (gate fan-out — registers the pool in the contract-identity registry; emits no flow/trade row) |
| pool rewards-gauge (12 kinds, incl. router-side `config_rewards`) | `aquarius_rewards_events` (migration 0099) |
| router/pool `set_protocol_fee` / `claim_protocol_fee` | `aquarius_protocol_fee` (migration 0129) |
| router/pool kill-switch (`kill_*` / `unkill_*`, emergency mode) | `aquarius_kill_switches` (migration 0130) |
| router `swap` / `deposit` / `withdraw` | not decoded — known gap (see the connector README's "Known gap"); the pools' own `trade` / `deposit_liquidity` / `withdraw_liquidity` carry the fills |
| router/pool governance + upgrade (8 kinds) | `aquarius_admin` (migration 0100) |

## ✅ Rewards-gauge + governance topics — decoded (ROADMAP #89, closed 2026-07-10)

A full topic census against the gated set (332 pools + router) found
**20 real, distinct topics with no decoder** — a rewards-gauge
subsystem (`pool_state` 339,712 · `claim_reward` 263,673 ·
`set_rewards_config` 47,530 · `position_update` 12,403 · bare
`deposit` 7,213 · `claim_fees` 5,056 · `rewards_gauge_claim` 1,121 ·
bare `claim` 168 · `rewards_gauge_schedule_reward` 64 ·
`set_rewards_state` 25 · `rewards_gauge_add` 12) and a governance
surface (`apply_upgrade` 706 · `commit_upgrade` 705 ·
`set_privileged_addrs` 173 · `apply_transfer_ownership` 48 ·
`commit_transfer_ownership` 48 · `enable_emergency_mode` 35 ·
`disable_emergency_mode` 35 · `pool_gauge_switch_token` 31). `transfer`
/ `approve` / `mint` / `burn` are the SEP-41 token layer, correctly
out of scope. All 20 (plus a 12th rewards-family bonus, the
router-side `config_rewards` this page already listed at line 23
above but which had no decoder either) are now decoded into two new
hypertables, `aquarius_rewards_events` (0099) and `aquarius_admin`
(0100). Full per-topic wire shapes, gating, and provenance caveats
(AquaToken's contract-source repo is no longer public — every field
below is reverse-engineered from real lake bytes, not a cloned Rust
source): `internal/sources/aquarius/README.md`.

## ✅ Rewards + governance analytics surface — served (2026-07-10)

The decoders above landed the full-history backfill on r1 (7.3M+ events
across `aquarius_rewards_events` + `aquarius_admin`) but nothing served it
— this closes that gap. `GET /v1/protocols/aquarius`'s `bespoke` block
(category `amm`, `internal/api/v1/protocols.go` `ProtocolBespoke` — a
generic KPI/series/table container, documented free-form in the OpenAPI
spec per board #33 / ADR-0042 `x-stability: experimental`) now carries,
alongside the pre-existing trade-volume and reserve-depth content:

- **KPIs:** `Rewards-gauge events (lifetime)` (sum of all 12 kinds,
  all-time), `Reward claims (30d)` / `Distinct claimants (30d)` (the
  `claim_reward` drill-down, fixed at a trailing 30 days regardless of the
  page's overall analytics window), `Reward volume (30d)` only when every
  claim in that window paid the same reward token (its hint names the
  token), and `Governance events (lifetime)` (sum of all 8
  `aquarius_admin` kinds).
- **`Reward volume by token (30d)` table:** one row per `claim_reward`
  reward token (`attributes.reward_token`) — token / claims / summed amount
  in that token's base units, busiest first. Base units of different
  tokens are never added together.
- **`Rewards events by kind (lifetime)` table:** all 12 rewards-gauge
  kinds with a nonzero lifetime count, in migration-0099 census order
  (busiest first) — kind / event count. No amount column: a kind's rows
  span many reward and pool-share tokens.
- **`Recent governance events` table:** the most recent 25 rows across all
  8 `aquarius_admin` kinds — when / kind / contract / admin / target /
  ledger, newest first, unwindowed (governance actions are rare enough
  that a trailing-window bound could render empty between them).
- **`Daily reward claims` series:** daily `claim_reward` event count over
  the page's overall analytics window (matches the reserve-depth block's
  own series convention).

**Reader design** (`internal/storage/timescale/aquarius_rewards.go` +
`aquarius_admin.go`, wired in `protocol_bespoke.go`'s
`aquariusRewardsBlocks`): every query is indexed and bounded — never an
unqualified scan of the two multi-million-row hypertables.

- The two "lifetime" (all-time, unwindowed) aggregates
  (`AquariusRewardsLifetimeByKind`, `AquariusAdminLifetimeTotal`) LATERAL-
  join each known kind literal against its table, forcing Postgres to plan
  one `event_kind = <literal>` index scan per kind against
  `aquarius_rewards_events_kind_ts_idx` / `aquarius_admin_kind_ts_idx`
  (migrations 0099/0100) rather than a `GROUP BY event_kind` that would
  visit every row regardless of index. Both tables compress with
  `compress_segmentby = 'contract_id, event_kind'`, so on compressed
  chunks the same per-kind predicate also lets TimescaleDB skip whole
  non-matching segments — the per-kind filter is the physically cheap
  access path, not just a workaround.
- The windowed `claim_reward` drill-down (`AquariusRewardsClaimWindow`,
  `AquariusRewardsDailyClaimSeries`) filters on `event_kind = 'claim_reward'
  AND ledger_close_time > now() - <interval>` — a single sargable
  predicate against the same compound kind index (no function wraps the
  indexed column itself, per the price-latency sargable-WHERE lesson).
- `LatestAquariusAdminEvents` is deliberately **un**windowed —
  `ORDER BY ledger_close_time DESC LIMIT 25` — because governance actions
  are too rare (~1.8K lifetime rows across all 8 kinds) for a trailing-
  window bound to reliably show anything; it stays indexed via
  `ledger_close_time` being the leading column of `aquarius_admin`'s
  primary-key index (a backward index scan capped by `LIMIT`, not a
  full-table scan).

No explorer code change was needed: `BespokeSection.tsx` renders every
`bespoke.kpis` / `.series` / `.tables` entry generically, so the new
content appears on `/protocols/aquarius` automatically once the server
populates it.

## ✅ Pool enumeration — answered (2026-06-12, lake-derived)

The Dune community dashboard (claw, "Aquarius Base Metrics") revealed the
derivation: **the router's own `swap`/`deposit`/`withdraw`/`add_pool`
events carry the pool address in the event data** (`data.vec[0]`). The
router is the factory-equivalent trust root — fan-out via event *data*
rather than creation events. Replaying that derivation over our lake:

- **174 distinct pools** from 56,769 router events (zero parse errors);
  **all 174 also emit pool-level `trade` events** (174/174 overlap with
  the trade-emitter set).
- **4 additional contracts** emit the full Aquarius pool signature
  (`trade` + `update_reserves` + `pool_state` + `rewards_gauge_add` +
  `claim_fees`, all from ledger ~61.9M+) but haven't appeared in router
  event data yet — recent pools, pending first routed swap.
- **Authoritative set: 178 pools** (list reproducible from the lake:
  decode `data.vec[0].address` of router-emitted events from
  `CBQDHNBFBZYE4MKPWBSJOPIYLW4SFSXAXUTSXJN76GNKYVYPCKWC6QUK`).

**Gate design (ADR-0035 variant):** trust root = the router; a pool is
registered when the ROUTER's event data announces it (+ the 4
signature-matched recents pending router confirmation). Remaining
question for the team narrows to: ① confirm the router is the sole entry
point that announces every pool (incl. how pools are created — we see
only 6 `add_pool` events vs 178 pools, so most predate our lake or
register otherwise), and ② is the `trade` topic emitted by anything that
is NOT an Aquarius pool?

## ✅ Verification 2026-07-05 — gate evidence (lake tip 63,343,398)

Full re-enumeration of everything emitting the aquarius trade shape, plus
the router fan-out derivation, plus two independent cross-checks (the
protocol's public registry API and per-contract WASM code identity).

### The trade-shape emitter census

- **346 contracts** have EVER emitted a 4-topic `trade` event
  (3,986,241 events total, 52.70M → tip; up from 177 on 2026-06-12 —
  pool creation is continuous).
- **1 contract** (`CDX3TMDOQ66A7UTZWDSEGPS3BVGYWHJRCXVBCMEXKLRF6X3JQNBI3UMN`)
  emits a 3-topic `trade` look-alike (505 events, 60.86M → 61.73M) — never
  decodable (wrong arity), now also identity-rejected.

### The trust root: router `add_pool` events == the protocol registry

The canonical router `CBQDHNBFBZYE4MKPWBSJOPIYLW4SFSXAXUTSXJN76GNKYVYPCKWC6QUK`
has emitted **338 `add_pool` events announcing 332 distinct pools**
(`data.vec[0].address`; zero parse failures). Cross-check:
`https://amm-api.aqua.network/pools/` serves **exactly 332 pools — the two
sets are byte-for-byte identical**. The router IS the protocol's registry,
so the gate anchors on it:

- in-code seed: `aquarius.MainnetPools` + `aquarius.MainnetConcentratedPools`
  (395 at the 2026-11-26 census);
- live fan-out: any future `add_pool` from the router registers the
  announced pool before its first trade (blend-style);
- provenance persistence: `protocol_contracts` warm + live-upsert hook.

Of the 346 trade emitters, **338 are router-announced** (283 by the
canonical router; see flagged sets below for the rest) and **73 announced
pools have not yet traded directly** (routed-only or new).

### WASM cross-check

Every pool announced by the canonical router (and its parallel deployment,
below) that still has a live contract instance runs genuine aquarius pool
WASM. The per-hash inventory — the never-upgraded cohort on
`ae0da5a8…` (volatile) / `f1077e0b…` (stableswap) / `8875f0c7…`
(rewards-enhanced), the upgraded cohort's five-WASM chain, and the decoder
verdict for each — is [wasm-audits/aquarius.md](../operations/wasm-audits/aquarius.md).
A router-announced pool is registered without a WASM check, so a new
family is caught only by re-running that audit.

### Concentrated-liquidity pools

The router's `add_pool` body is `Vec[Address(pool), Symbol(pool_type), …]`.
The 2026-11-26 census of all 395 `add_pool` events found exactly three type
names: `constant` (281), `stable` (51) and `concentrated` (63, the first at
ledger 62,339,683, `CCV2X5THRWCT7HCGJU42DMOVYLAARVIPEDG2LQOVVA2WGONF2MZY2OX6`).
20 of the 63 had been in the curated `MainnetPools` and were decoded as
classic pools; they moved to `MainnetConcentratedPools`.

On concentrated pools `trade` and `update_reserves` have the classic shape,
but `deposit_liquidity` and `withdraw_liquidity` (3 topics, 3×i128, the same
arity as a two-token classic pool) are ordered `[liquidity, amount0, amount1]`:
the leading value is position liquidity, not a fungible share. In every deposit fixture `update_reserves`
equals the running sums of `amount0` / `amount1` and `position_update`'s delta
equals `liquidity`. In 400 deposit transactions sampled from
62,341,446 – 64,577,704, `liquidity` equals the same-tx `position_update`
delta; in all 300 withdraw transactions sampled from 62,341,437 – 62,413,470
it equals minus that delta. The pools ran four builds over that history
(`8875f0c7…`, `1d728cc0…`, `12fca5a7…`, now `155a17b9…` on all 63; see the
WASM audit). Lake counts from 62,339,683: `deposit_liquidity`
32,911 events on 63 pools, `withdraw_liquidity` 19,482 on 52 pools,
`position_update` 52,393 on 63 pools, every body 3 elements.

The decoder keeps a per-pool liquidity layout in the gate. A pool is
`concentrated` when its `add_pool` names that type or it is in
`MainnetConcentratedPools`; it is shares-first when its `add_pool` names
`constant` / `stable` or it is in `MainnetPools`. Any other pool's liquidity
events are refused (`ErrUnknownLiquidityLayout`); a refusal counts as
projector `decode_error`, and the decode-failed log line carries the error.
The live indexer records each `add_pool`'s raw type in `aquarius_pools`
(migration 0237), and the boot warm restores the layout from it, so a pool
learned live keeps its layout across a restart. A recorded type that
contradicts the list naming the pool fails the warm (the indexer refuses to
start) rather than picking one. A pool with no layout from either source (a
`protocol_contracts` row in neither list, or a recorded type this binary
cannot map) has its liquidity events refused, and the boot warm logs a WARN
naming it ("NO liquidity layout").
A concentrated pool's `aquarius_liquidity` rows carry the two token amounts
and `shares` NULL: the pool mints no LP shares, and its liquidity is in the
`position_update` row of `aquarius_rewards_events`.
The two router-WASM deployments share code hash `06F4207B…`.

### ⚠️ Flagged — excluded from the gate (NOT silently dropped)

| Set | Contracts | Trades | Evidence |
|---|---:|---:|---|
| Parallel router deployment `CA7RQDMMV6E53P5EDZA5GPWBZ33AMW2ZNO42XLI2RGRIAP4QXIARUOJQ` + its 72 announced pools | 73 | 1,302 (52 pools traded; 52.90M → 62.26M) | Runs the SAME router WASM and its pools run genuine aquarius pool WASM, but **none of its 72 pools appear in the protocol's registry API**. Someone (possibly the team — staging?) operates a second full deployment. Excluded pending team confirmation; ask ③ below. |
| Look-alike router `CCPHUHQYFOJJ6WQUGUYHHPJYQGFLRQHJJTRJNWQG54MHCHPRFLWQI7SE` + its 7 announced pools | 8 | 187 (3 pools traded; 59.50M → 60.67M window) | Pools run FOREIGN WASM (`8E06DDCE…`/`435FD892…`, not any aquarius family); the router's own instance has since been evicted from live state. A short-lived fork — exactly the CS-026 injection shape. |
| Pre-genesis rehearsal pools (8 emitters) | 8 | 35 (all inside 52,702,424 → 52,717,661, BEFORE source genesis 52,728,375 and before the router's first announcement) | Never router-announced; all 8 instances gone from live state. Launch-rehearsal artifacts. |

Post-gate + re-derive, the served `trades` table keeps
**3,984,212 / 3,986,241 = 99.95%** of the raw shape-matched events; the
1,524 excluded rows are the flagged sets above (the 505 3-topic events
never decoded in the first place).

### Operator rollout (ADR-0040 §2 — deploy preconditions)

1. Deploy the gated build (the in-code seed makes `seed-protocol-contracts`
   optional for aquarius — PG `soroban_events` is capture-scoped and only
   holds recent `add_pool` rows anyway; live announcements upsert
   provenance into `protocol_contracts` from day one).
2. Re-derive: `projector-replay -source aquarius -from 52728375 -write` (under
   `run-heavy-job.sh`). Replay is upsert-only, so ALSO delete the flagged
   rows: export the flagged contracts' trade-event identities from
   ClickHouse (`SELECT ledger_seq, tx_hash, op_index, event_index FROM
   stellar.contract_events WHERE contract_id IN (<flagged 88>) AND
   topic_0_sym = 'trade'`), compute the served-tier op index as
   `canonical.FanoutOpIndex(op_index, event_index)`, and delete the
   matching `(ledger, tx_hash, op_index)` rows from `trades WHERE source =
   'aquarius'` via a staged temp table — do NOT delete by `(ledger,
   tx_hash)` alone (an aggregator tx could legitimately touch both a
   registry pool and a foreign pool). The replay's own aggregate refresh
   ran before this DELETE, and the aggregate policies never look back this
   far, so then run `stellarindex-ops trades-cagg-refresh -from <lowest
   deleted ledger> -to <highest> -write` (`cmd/stellarindex-ops/help.go`);
   without it served prices, OHLC, TWAP and volume keep the deleted trades.
3. Verdict watch: one green `compute-completeness -ch` cycle for aquarius.
   It reconciles `trades` against the lake, not the aggregates, so it does
   not show a skipped step 2 refresh.

### 2026-08-02 addendum — first full-range completeness reconcile closed

The 2026-08-01 first full-range `compute-completeness` verdict surfaced
two long-standing artifact classes; both are root-caused with lake-byte
evidence in
[docs/operations/evidence/2026-08-02-aquarius-artifact-classes.md](https://github.com/Stellar-Index/StellarIndex/blob/0023bb9aefa96fb8231d9eabd160e6133eca39e9/docs/operations/evidence/2026-08-02-aquarius-artifact-classes.md):

1. **41 blind (undecodable-but-matched) events** = 40 zero-amount dust
   swaps (`bought=0` — now a recognized decode no-op, `ErrZeroAmountTrade`)
   + 1 `set_privileged_addrs` FIVE-element body (the post-57.7M WASM
   generation — now decoded via an arity branch; every event from ledger
   57,697,794 onward is the 5-element form, so the 4-element pin from the
   2026-07-10 audit was sampling the older generation).
2. **482 projection mismatches** = 480 stranded pre-gating trade rows
   from CA7RQDMM-announced pools (the rollout step-2 cleanup above was
   never executed — scoped DELETE now staged with exact keys) + 2
   dropped rows from the 2026-07-09 P27 SEV window (tiny
   `projector-replay` restores them).

### ✅ `trade`'s sold_amount is gross-of-fee (GH-1309, settled)

`trade`'s body is `(sold_amount, bought_amount, fee)`; we serve
`sold_amount` unmodified as the trade's base amount. Whether that's
the taker's gross input or already net of `fee` was open, and it
matters: if net, every Aquarius base amount would understate the true
input by the pool's fee fraction versus the gross-base convention we
read for Comet.

Settled from real captured trades
(`internal/sources/aquarius/decode_test.go`,
`TestTradeAmounts_feeIsGrossOfSoldAmount`, over
`test/fixtures/aquarius/`): every fixture satisfies
`fee == ceil(sold_amount * pool_fee_bps / 10000)` (15 bps for
`CAB6MICC…` / `CA6GAFOJ…`, 5 bps for `CDE57N6X…`). That relationship
only holds if `sold_amount` is the gross input; the net hypothesis
(gross input = `sold_amount + fee`) does not match a single fixture.
`sold_amount` needs no fee adjustment.

Note: `aquarius_protocol_fee` (migration 0129) holds only
`set_protocol_fee` / `claim_protocol_fee` events — the pool's fee-rate
configuration and treasury sweeps, not a per-trade fee row. The
per-trade `fee` element is not served anywhere; it isn't needed since
`sold_amount` is already the correct base amount.

### Remaining asks for the Aquarius team (ratification, no longer blockers)

1. Confirm the router (`CBQDHNBF…`) is the sole official deployment and
   that `add_pool` announces every pool (our API cross-check says yes).
2. ③ What is `CA7RQDMMV6E53P5EDZA5GPWBZ33AMW2ZNO42XLI2RGRIAP4QXIARUOJQ`?
   It runs your router WASM, actively receives `config_rewards`, and has
   announced 72 pools that are not in your API. If it's yours (staging /
   legacy), we'll keep it excluded but documented; if not, it's a fork
   worth knowing about.
