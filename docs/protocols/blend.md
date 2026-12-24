---
title: Blend — contract & event verification
last_verified: 2026-12-16
status: current
---

# Blend — contract & event verification

> **For the Blend team:** this is the complete set of Blend contracts and
> events Stellar Index ingests and attributes to Blend. Please confirm the
> two pool factories and the pool list are correct and complete (especially
> any factory or pool **not** listed here).
>
> - **Enumeration method:** lake deploy-graph (decoded every `deploy`
>   event in our certified lake, ledgers 50.46M–62.99M).
> - **Last verified:** 2026-06-12 (r1 lake).
> - **Gate status:** ✅ enforced (`internal/sources/blend`, ADR-0035).

## Interest revenue: `GET /v1/lending/pools/{pool}/revenue`

Interest per reserve of a Blend V1, Blend V2 or BLNT pool, per hour or day, in the reserve token's base units, with
its value in USD beside it. It is summed from the derived hourly interest record (`lending_interest_hourly`); hours that record does not cover, or
that a pending re-derive will rewrite, are left out and named.

This endpoint prices over the window you ask for: one price walk covers the whole window, and each hour takes that walk's
price. The daily totals the rollup stores (`lending_revenue_usd_daily`) are priced day by day instead: each hour takes the
price a walk of its own UTC day gives. The two agree exactly, except for a market that trades on some days and not on
others. There, a walk over a long window finds the market's own prices and leaves the quiet days unpriced, while a walk of
one quiet day finds none and may fall back to the price derived through XLM. That day is then priced in the daily totals
and not on this endpoint. A day whose walk failed or was cut short is not stored and is retried, and the rollup's coverage
stops before the first such day it meets, so inside coverage a missing day means no interest. A reserve refused by a
current verdict (a scam issuer, a thin latest market, an operator withholding) is stored unpriced with the reason
`withheld`, never as zero, and the daily sweep re-checks it. A re-derive that only deletes an hour's superseded rows
leaves no newer `derived_at`, so the rollup sees it at the daily sweep, not within a cycle.

| Field | What it means |
|---|---|
| `interest_accrued` | Interest borrowers owe. It is booked when the reserve is next touched on chain, so it lands in the hour of that touch, not spread over the hours it built up in. |
| `supplier_share`, `backstop_take`, `protocol_fee` | How the pool splits it; the three add up to `interest_accrued`. `protocol_fee` is BLNT's fee, with its rate inferred from chain data (`fee_rate_inferred`); it is 0 on Blend. |
| `supplier_credited` | What the b-token rate actually credited suppliers. Rounding leaves a little in the pool, so it can sit just below `supplier_share`. |
| `backstop_take` | On Blend this goes to backstop depositors, not to a treasury. |
| `realised.backstop_drawn` | Backstop credit actually paid out by interest auctions. Always a lower bound (`backstop_drawn_lower_bound`): Blend V1 fills do not state their lot, and a draw inside a version nothing explains is left out. |
| `realised.fee_withdrawn` | Always null: BLNT fee withdrawals are not derived yet (`not_derivable`); Blend has no fee (`not_applicable`). |
| `default_loss`, `unexplained_supply_loss` | Losses cut from suppliers, as positive amounts: Blend V2 defaults that reproduce exactly, and what no event explains (Blend V1 and BLNT defaults among it). `unexplained_supply_gain` is the unexplained move the other way. |

Interest borrowers paid in cash is not served: a repayment does not say how much of it is interest. `lower_bound` is true
whenever `excluded` names anything left out; a reserve whose summed part is nothing has `totals: null`, never `"0"`.

**USD.** Each hour's amounts are valued at that hour's price: the newest hourly price at or before the hour, at most six
hours old (`price_max_age_hours`), never a later one and never today's. A daily bucket is the sum of its hours valued
one by one, not the day's total at one price. The sums are exact and rounded to cents once, when served; each point
and each total is rounded on its own, so rounded points need not add up to the rounded total. A reserve's
`price_basis` (or `price_basis_hours` when hours mix) says when prices were crossed through XLM or taken from a
stablecoin-quoted book, as on `/history`. In `totals_usd` the hour counts are reserve-hours. Prices come
from the same series `/history` values reserves with, under the same gates: a token with no USD market, unknown
decimals, a scam-flagged issuer or a thin market (whose price is display-only) is not valued at all (`usd_reason`).

`totals_usd` adds the reserves together in USD, the one unit in which they can be added. An hour with an amount but no
price is left out and counted (`unpriced_hours`), so the sum is a lower bound (`lower_bound`, and `totals_usd.excluded`
names the reserve with `price_missing`). A reserve with amounts but no price at all is null, never `"0.00"`, and is named and left
out of `totals_usd`. Anything the base-unit sums leave out is missing from the USD sums too, so `totals_usd` is a lower
bound whenever the response's `lower_bound` is.

## Protocol revenue: `revenue` on `GET /v1/lending/protocols`

Each protocol carries a `revenue` block: `interest_accrued_usd`, `supplier_share_usd`, `backstop_take_usd`,
`protocol_fee_usd`, `backstop_drawn_usd` and `default_loss_usd` over the windows `1d`, `7d`, `30d` and `all_time`. Each
is summed exactly from the stored daily totals above and rounded to cents once. There is no single "protocol revenue"
figure: the legs go to different parties. `blend` is one row for V1 and V2 pools together, and its `versions` splits each
window into `v1` and `v2`. The versions are summed exactly but each is rounded on its own, so `v1` plus `v2` can differ
from the window by a cent: read the total from the window, never from the versions. `backstop_drawn_lower_bound` is always true, for the reason given
for `realised.backstop_drawn` above.

**Windows.** A window is whole UTC days, never rolling hours. Every window ends on the same `through_day`: the latest day
any of the protocol's pools is valued through. `1d` is that day, `7d` and `30d` the days ending on it. `all_time` starts
at the earliest pool's first valued day (`from_day`); interest from before the derived interest record begins is in no
window. A pool valued through an earlier day, or whose first valued day falls after a window's `from_day`, is named
`days_not_valued` with the number of days it lacks. So the newest day is shown as soon as one pool reaches it, and a slow
pool makes the window a lower bound instead of holding it back.

**Lower bounds.** A window is `lower_bound` whenever `excluded` names anything. A version is `lower_bound` when anything
of its pools is named.

| `reason` | Cause | `count` |
|---|---|---|
| `not_valued` | The pool has no valued day yet. | — |
| `days_not_valued` | Window days outside the pool's valued days. | days |
| `redo_pending` | A pending re-derive will rewrite the pool's days. | — |
| `valuation_stale` | Days stored at an older valuation or derive revision. They are left out, not summed, until the rollup re-values them. | days |
| `price_missing` | Hours with an amount but no price. | hours |
| `withheld` | A read-time verdict refuses the token now, or refused the stored day. Nothing of it is summed. | days |
| `price_read_failed` | The verdict could not be read, so the reserve is left out. | days |
| `amounts_excluded` | Hour rows or versions the interest record left out of a summed day. | rows + versions |
| `pool_read_failed`, `pool_version_unknown`, `revenue_read_failed` | The pool, or the stored days, could not be read or classified. | — |
| `revenue_timed_out` | The block's reads ran past their 5 s budget; the block is null and the rest of the response is served. | — |
| `pool_list_read_failed` | The protocol's pool list could not be read (`pool` is null). | — |

A read failure or timeout sets the block's `degraded`, which makes the response degraded and uncached
(`Cache-Control: no-store`); a settled exclusion (`withheld`, `valuation_stale`, `days_not_valued`) does not.

The verdicts are applied when the block is built, not only when a day is stored, and they are the ones the revenue
endpoint applies: each token with stored days is walked once, through the same price walk, over its latest stored day
that carries an amount. A scam-flagged issuer, an operator withholding or a thin latest market refuses it (`withheld`),
and it then adds nothing to any window, whatever was stored for it. A refusal about that one day (a source exclusion
left it no price at all, or the wrapper contract's own feed was thin) is left to the stored days it covers and does not
remove the token's other days. The live reserves page's own verdict is not used.
This costs one bounded day walk per distinct token per build (the build is cached for a minute), plus the coverage read
and one `GROUP BY` over the daily table on its primary key.

**Before the rollup has run.** With no stored days, every amount is null with `usd_reason: not_valued` and every pool is
named, never `"0.00"`. When something is valued but every day carrying an amount was left out, the amounts are null with
`usd_reason: all_excluded`.

## Protocol emissions: `emissions` on `GET /v1/lending/protocols`

Each protocol (Blend and BLNT alike) carries an `emissions` block over the same windows, ending on its own `through_day`
by the revenue block's rule. It sums the stored days of `lending_emissions_usd_daily`, which the emissions rollup writes
as `/emissions/history?interval=1d` serves them. Each window has one entry per stored stream: `reserve_schedule`,
`pool_claims`, `backstop_alloc_backstop`, `backstop_alloc_pool` and `backstop_claims`. Each entry gives `amount_usd`
(the exact sum, rounded to cents once) and `amount` (exact base units of `emission_token`). The streams are layers of
the same tokens, so they are never added together and the block has no all-streams total. The per-reserve claim lines
are part of `pool_claims` and are not summed again.

Exclusions use the revenue block's pool-level reasons (`not_valued`, `days_not_valued`, `pool_list_read_failed`), plus
`emissions_read_failed` and `emissions_timed_out`. Coverage stored at an older valuation revision counts as no coverage.
Stream-level entries carry a `stream` and give:
- a stream the pool does not serve, with the reason `/emissions/history` gives;
- rows at an older revision (`valuation_stale`), left out entirely;
- a stored `usd_reason` (for example `no_price_within_bound`), which leaves the USD out but keeps the tokens;
- the stored day's own stream exclusions;
- `price_missing` hours.

Three checks are made when the block is built, not only when a day was stored:
- **The writer verdict.** Each stream's writer verdict is judged the way `/emissions/history` judges it. A stored day
  with no row is an exact zero only while that writer is verified back to its first ledger. Otherwise the stream is a
  floor, named `history_unverified`, `history_verdict_stale` or `history_verdict_unread` with `pool` null.
- **The token's identity.** The emission token must be the protocol token's verified SAC, or its stored USD is refused
  as `emission_token_unverified`.
- **The token's price.** The token's price walk can refuse it (`withheld`, `price_read_failed`), the way the revenue
  block refuses a reserve.

If the rows are not all in one named token with known decimals, every `amount` is null with `amount_reason` saying why.
`lower_bound` marks a floor for `amount_usd` and `amount_lower_bound` one for `amount`. A degraded block makes the
response degraded and uncached, as the revenue block's does. Until the rollup is enabled every stream is null
with `usd_reason: not_valued`.

## Bad debt: `GET /v1/lending/pools/{pool}/bad-debt`

When a borrower's collateral is gone but debt remains, the pool moves that debt onto its backstop's own position. From
there it is either bought out at auction, written off against suppliers, or it stays on the backstop. The endpoint shows,
per reserve, how much went each way, in d-tokens (the pool's debt units), in the underlying token and in USD.

| Part | What it means |
|---|---|
| `moved_to_backstop` | Debt moved onto the backstop (`bad_debt` events). |
| `covered_by_backstop` | Debt bidders took over in bad-debt auctions, in return for backstop tokens. A late fill can carry an empty bid (the bid decays to nothing after enough ledgers): it covered 0 and is counted in `zero_bid_fills`. Blend V1 fills do not say what they took, so on a pool with one this part is null (`bid_not_recorded`), never estimated. |
| `socialised_to_suppliers` | Debt written off (`defaulted_debt`): the d-tokens burnt. Suppliers' loss in underlying is `default_loss` on `/revenue`. |
| `repaid_by_backstop` | Repays of the backstop's own debt. |
| `outstanding` | Debt the backstop still carries now, at today's rate and price. |

The backstop is the address the pool's own storage names. On BLNT the backstop is split into loss tiers and which
address carries the debt is not verified, so `repaid_by_backstop` and `outstanding` are null there. What a BLNT bad-debt
auction bid is made of is not proven either, so `covered_by_backstop` is null there too (`leg_kind_unknown`).

Each event is valued when it happened: the d-token rate its own transaction wrote, and the last hourly price at or
before it. A value that cannot be worked out is null with a reason, never `"0"`. A `"0"` over `events: 0` is a real zero.
If any one event lacks a rate, `underlying` is null (`underlying_reason`); if any one lacks a price, `usd` is null
(`usd_reason`). Neither is ever the sum of only the events that could be valued.

`reconciled` checks that the debt moved equals the other four parts added up, in d-tokens, over the events up to the
ledger the backstop's position was last written (`position_ledger`). `residual_d_tokens` is the gap. It is null when a
part is missing; when the event tables are not yet fully written up to that ledger (`events_written_through`, the
slowest writer's cursor, is behind it), because a half-written ledger would show a false gap; or when no recorded
event is at that ledger. In `totals_usd` a
part's sum over reserves is a lower bound when `excluded` names a reserve left out.

## Incident records: `GET /v1/protocol-incidents`

Two records touch Blend: the YieldBlox pool oracle exploit of 22 February 2026 (`CCCCIQSD…`) and the Comet
pool exploit of 25 August 2026, which drained Backstop V2's BLND:USDC LP pool. They are checked-in JSON in
`internal/protocolincidents/data/`, embedded in the API and read by the explorer at build time for
`/incidents/{id}`, the pool notices and the Incidents block on this protocol's pages. Token amounts are
`proved_onchain`; every USD figure is an `estimate` that names its price basis and is never added to a proved
figure; `lower_bound` names what a figure leaves out. `/v1/incidents` is unrelated: it lists outages of this
service. A record changes only by a reviewed PR that bumps its `revision`.

## Emissions history: `GET /v1/lending/pools/{pool}/emissions/history`

A pool's emissions per hour or UTC day, in base units of the emission token (BLND for Blend), each with `usd`. Four
streams describe the same tokens at different stages, so they are separate fields and are never added together, in
tokens or in USD.

USD is valued as `/revenue` values interest: each hour's tokens at that hour's BLND price through the same walk (at most
6 h old, never a later price), summed exactly and rounded once per figure; a `1d` bucket is valued from its hours. It
is served only when the pool's emission token is the SAC of the verified BLND asset (code and issuer). V1's token is
not read, so V1 USD is null (`emission_token_unread`). A figure with unpriced hours is a lower bound; one with nothing
valued is null with `usd_reason`, never `0.00`.

| Stream | What it means |
|---|---|
| `reserves` | **Scheduled**: per reserve token id, the announced rate times time, `Σ eps × seconds / 10^7`, exact. Rebuilt from `reserve_emission_update` events; the rate in force when the window opens is each id's last update at or before `from`. For V2 the event rate equals the stored rate exactly. Holders accrue it only while the side has supply; hours with an empty side are not detected yet, so it can include tokens nobody accrued. V1: null (`v1_emission_schedule_unverified`), because V1 does not store eps the V2 way and its scale is unverified. |
| `pool_claims` | **Claimed** from the pool: claims, `amount_claimed` and distinct claimers per bucket. `by_reserve` holds only claims naming exactly one reserve id. Claims naming several (79.6% of the V2 amount, 93.2% of V1) are in the pool total but listed in `excluded` for `by_reserve` (`claim_names_several_reserves`), never split. V1 and V2. |
| `backstop_alloc` | **Allocated**: the backstop's `gulp_emissions` naming the pool, `new_backstop_emissions` and `new_pool_emissions`. V2 only; V1 is null (`v1_alloc_names_no_pool`: V1's `gulp_emissions` names no pool). |
| `backstop_claims` | Null (`backstop_claim_names_no_pool`): the backstop `claim` names no pool, and its amount is backstop LP tokens, not BLND. |

A token id with no update at or before `to` is not listed. A listed id's `points` holds only buckets with tokens
scheduled, so a missing bucket is a zero rate, not a gap. Any exclusion names itself in `excluded` and sets
`lower_bound` on its stream: the writer's projection not verified back to its first ledger, unread amounts, a window
past the lake tip (`window_past_lake_tip`) or an unread tip (`lake_tip_unknown`).

A bucket is served as complete only when both the lake and the stream's own Postgres writer have passed it. Each stream
ends at its own `served_through`: the earliest of `to`, now, the lake tip and its writer's committed ledger (the `blend`
projection for `reserves` and `pool_claims`, `blend_backstop` for `backstop_alloc`). A writer short of the lake is
`writer_behind_lake`; one whose cursor cannot be placed is `writer_cursor_unread`, and then the schedule is withheld,
because past an unknown cursor a missed update would run the old rate on. Blend records no transaction order within a
ledger, so two updates to one token id from different transactions in one ledger are ordered by transaction hash and the
line is flagged `approximate` (`same_ledger_update_order_unknown`).

## Health factor

How the pool contract values an account, read from the upstream source at two pinned revisions:

- **V2:** `blend-contracts-v2` commit `c19abee5b9be4f49e0cda9057e87d343e5dcc095` (`v2.0.0`, the source of the audited
  pool WASM, [wasm audit](../operations/wasm-audits/blend.md)). Cited below as `v2:<path>:<line>`.
- **V1:** `blend-contracts` tag `v1.0.0`, commit `1c1dabab2a6a71f6354d6d59f4307b99760ef3eb`. Cited as `v1:<path>:<line>`.

Paths are under `pool/src/`. The fixed-point helpers are `soroban-fixed-point-math` (V2 pins 1.3.0, V1 1.0.0, each
repo's `Cargo.toml:31-32`): `fixed_mul_floor(x, y, d)` is `floor(x·y/d)`, `fixed_mul_ceil` the ceiling, and
`fixed_div_floor(x, y, d)` is `floor(x·d/y)` (`src/i128.rs:6-56` in both versions). Both versions panic on overflow:
V2's `SorobanFixedPoint` retries a too-large product in I256 but panics when the result does not fit i128 (1.3.0
`src/i128.rs:78-110`, the `to_i128().unwrap_optimized()` at `:89-90`); V1's `FixedPoint` returns `None`, which the pool
unwraps into a panic; and both build with `overflow-checks = true` (`Cargo.toml:20`), so the `+=` sums panic too.
`internal/sources/blend/health.go` implements these steps in `*big.Int`.

### Per reserve, then summed (identical in V1 and V2)

`PositionData::calculate_from_positions` (`v2:pool/health_factor.rs:27-78`, `v1:pool/health_factor.rs:27-82`) walks the
pool's reserve list. A reserve where the account holds neither collateral nor liability is skipped without loading its
price (`v2:…:38-40`, `v1:…:38-40`). Only the `collateral` and `liabilities` maps are read; non-collateral `supply`
never counts. For each remaining reserve, with `price` the oracle's raw `lastprice` and `scalar = 10^decimals` of the
reserve (`v2:pool/reserve.rs:40`, `v1:pool/reserve.rs:53`):

| Step | Collateral (b-tokens) | Liability (d-tokens) | Source |
|---|---|---|---|
| 1. to underlying | `floor(b·b_rate / R)` | `ceil(d·d_rate / R)` | `v2:pool/reserve.rs:182-183, 174-175`; `v1:pool/reserve.rs:169-171, 159-161` |
| 2. factor | `floor(u·c_factor / 1e7)` | `ceil(u·1e7 / l_factor)` | `v2:pool/reserve.rs:201-203, 191-193`; `v1:pool/reserve.rs:192-195, 180-183` |
| 3. to oracle base | `floor(price·e / scalar)` | `ceil(price·e / scalar)` | `v2:pool/health_factor.rs:46-48, 58-60`; `v1:pool/health_factor.rs:46-49, 60-63` |
| 4. sum | `collateral_base = Σ` | `liability_base = Σ` | same functions |

`R` is the rate scale: `SCALAR_12 = 1e12` on V2 (`v2:constants.rs:4`), `SCALAR_9 = 1e9` on V1 (`v1:constants.rs:4`).
Factors are `SCALAR_7 = 1e7` in both (`v2:constants.rs:7`, `v1:constants.rs:7`). Each step rounds on its own, per
reserve, before summing: collateral always down, liability always up.

The health factor itself is `floor(collateral_base · oracle_scalar / liability_base)`, at the oracle's decimals
(`v2:pool/health_factor.rs:81-84`, `v1:pool/health_factor.rs:85-89`). `oracle_scalar = 10^decimals()` of the pool's
oracle, read once per call (`v2:pool/health_factor.rs:28`, `v2:pool/pool.rs:102-109`; V1 the same lines). The
liquidation gate below compares the two bases directly and never uses this rounded ratio.

Because step 3 rounds per reserve, oracle decimals cancel only away from the boundary: the same real price at a
different number of decimals can decide an account within a few base units of `collateral_base = liability_base`
differently (`TestAccountHealth_OracleDecimalsMatterAtBoundary`).

### Thresholds

| Rule | V2 | V1 |
|---|---|---|
| User liquidation allowed (health gate) | `liability_base > collateral_base`; otherwise `InvalidLiquidation` (`v2:auctions/user_liquidation_auction.rs:49-52`) | `liability_base >= collateral_base`; refuses only `liability_base < collateral_base` (`v1:auctions/user_liquidation_auction.rs:35-38`). At exactly equal bases V1 liquidates and V2 does not. |
| No collateral to auction (bad debt) | An empty lot is `InvalidLot` (`v2:auctions/user_liquidation_auction.rs:87-89`) and a lot whose raw value is 0 divides by zero in the sizing (`:108-112`); debt left with no collateral is moved to the backstop by `check_and_handle_user_bad_debt` (`v2:pool/bad_debt.rs:53-75`) | The sizing divides by `collateral_raw` (`v1:auctions/user_liquidation_auction.rs:43-46`), so zero raw collateral panics |
| Not already in auction | `AuctionInProgress` when a user-liquidation auction exists for the account (`v2:auctions/user_liquidation_auction.rs:22-24`) | Same (`v1:auctions/user_liquidation_auction.rs:17-19`) |
| Not the pool or its backstop | `InvalidLiquidation` for the pool contract or its backstop (`v2:auctions/user_liquidation_auction.rs:19-21`) | Same, in `create_liquidation` (`v1:auctions/auction.rs:101-103`) |
| Prices fresh | Every held reserve's price passes `load_price` (below); a stale one aborts the whole call | Same |
| After a borrow, withdraw or other health-checked request | Refused with `InvalidHf` when the account has liabilities and `HF < floor(oracle_scalar · 1.0000100)`; also `MinCollateralNotMet` when `collateral_base < min_collateral` (`v2:pool/submit.rs:186-194`, `is_hf_under` at `v2:pool/health_factor.rs:101-110`) | Same `InvalidHf` rule, no `min_collateral` (`v1:pool/submit.rs:41-49`, `v1:pool/health_factor.rs:106-118`) |
| Post-liquidation size bounds | A full liquidation (all positions, percent > 95; `:97`) only fails `InvalidLiqTooLarge` when `est_withdrawn < collateral_raw` and HF would end above 1.15, with no 1.03 check (`v2:auctions/user_liquidation_auction.rs:180-191`); otherwise HF must end at most 1.15 and at least 1.03 (`:193-201`) | At 100% only `InvalidLiqTooLarge` when `est_withdrawn < collateral_raw` (`v1:auctions/user_liquidation_auction.rs:95-100`); below 100%, at most 1.15 and at least 1.03 (`:109-117`) |

`health.go`'s `Classify` returns `liquidatable` only from the health gate; zero raw collateral with debt is `StatusBadDebt`. Before publishing an
account as liquidatable the caller must also exclude accounts already in a user-liquidation auction, the pool contract
and its backstop. `AccountHealth` already refuses stale prices.

An account with no liabilities passes the borrow check (`is_hf_under` returns false) and is never user-liquidatable.
Both gates refuse it when it holds collateral; V1's gate passes only when both totals are zero, and its sizing then
divides by zero (`v1:auctions/user_liquidation_auction.rs:43-51`).

### Interest since the last write can flip the answer near the boundary

The contract accrues each reserve to the current ledger when it loads it (`v2:pool/reserve.rs:35-77`; V1 the same in
`reserve.rs::load`) before converting tokens. Stored `b_rate`/`d_rate` are as of the reserve's `last_time`, and
`health.go` does not reproduce accrual. Example: a reserve last written 10 days ago at a 20% borrow APR has a stored
`d_rate` about 0.55% below the one the contract would use now, so an account with HF 1.004 on stored rates, borrowing that asset against collateral that
earns less, can already be liquidatable on-chain. Supply-side accrual raises `b_rate` too, so the error runs both ways: a false "healthy" and a false
"liquidatable" are both possible. `AccountHealth` returns `AccrualPendingSeconds`, the largest `now − last_time` over the
reserves it valued; until accrual is exact, callers must publish accounts within that margin of the boundary
separately and never as plainly liquidatable or healthy.

`/v1/lending/pools/{pool}/health` does so with `blend.AccrualCeiling`: each V2 reserve's `d_rate` raised by the
stored borrow rate (`BorrowRate` at the stored utilization and `ir_mod`) over `now − last_time`, plus a unit per
rounding step, and `b_rate` raised by at most that interest over `b_supply`. Health is classified at stored rates and
at the ceiling, pairing collateral up with debt as stored and the reverse; an account whose class differs is
`indeterminate` (`accrual_pending`). V1 has no verified `ir_mod` port, so a V1 account with pending accrual is
`accrual_unbounded`. The bracket assumes the interval is accrued at the stored `ir_mod`; PR7's behavioural check
against mainnet auctions is what confirms it.

The route values a reserve only on its applied `ResConfig` ledger entry (persistent, `v2:pool/storage.rs:337-360`),
read with its ledger. `queue_set_reserve` writes a temporary `ResInit`; `set_reserve` applies it after the unlock
time, and `require_valid_reserve_metadata_changes` refuses a change of `decimals` (and an `l_factor` set to 0), so
the queued config never values a position and an existing reserve's `decimals` is fixed. `enabled` gates only supply
and borrow (`v2:pool/reserve.rs:146-156`) and the pool status does not gate a user-liquidation auction, so neither changes the
class. Bad debt is the contract's rule (`v2:pool/bad_debt.rs` `check_and_handle_user_bad_debt`): liabilities and an
empty collateral map. Held collateral that values to zero in the oracle base is not bad debt and is published as
`indeterminate` (`collateral_value_zero`).

### Oracle price

- **Staleness.** `Pool::load_price` refuses a price whose `timestamp + 86400` is before the ledger's close time:
  `InvalidPrice` on V2, `StalePrice` on V1 (`pool/pool.rs:119-131` and the check at `:126` in both). A price exactly
  24 h old is accepted.
- **Non-positive price.** V2 also refuses `price <= 0` with `InvalidPrice` (`v2:pool/pool.rs:126`). V1 does not check.
  `health.go` refuses a non-positive price on both, so a V1 account priced at zero is excluded rather than valued.
- **Caching.** Prices and the oracle's decimals are cached for the rest of the invocation (`pool/pool.rs:120-122` and
  `:103-105` in both). Every reserve in one health check is valued at the same oracle and the same decimals.
- **Asset.** The oracle is asked for `Asset::Stellar(<reserve asset>)` (`v2:pool/pool.rs:124-125`).

### Still open

- **Accrual.** Reproducing interest accrued since `last_time` (above).
- **Behavioural check.** These rules are read from source, not yet compared with the contract's own decision on a
  sample of mainnet liquidation auctions.
- **Overflow.** An account whose results exceed i128 makes either version panic; `health.go` computes it without
  panicking. No mainnet account is known to reach that size.
- **BLNT** is closed source; see [blnt.md](blnt.md#health-factor).

## Yields

What `internal/sources/blend/yield.go` computes, read from the same pinned sources as [Health factor](#health-factor)
(`v2:`/`v1:` paths under `pool/src/`). A rate is a fraction (0.05 = 5%); a rendered rate is 4 dp, half away from zero.

### Model rate, from the stored state

| Figure | Definition | Source |
|---|---|---|
| Utilisation `U` | `ceil(liabilities·1e7 / supply)`; 0 with no debt, 1e7 when liabilities ≥ supply | `v2:pool/reserve.rs:113-124` |
| Borrow rate `cur_ir` | Piecewise in `U` around `util` and 0.95, times `ir_mod`, every step rounded up | `v2:pool/interest.rs:30-56` |
| Supply rate | `floor(floor(cur_ir·U/1e7)·(1e7 − bstop_rate)/1e7)` | `interest.go` `SupplyRate`; split at `v2:pool/reserve.rs:97-106` |

- Exact at the stored state, approximate as "now": `U` and `ir_mod` move only when the reserve is touched, so a model
  rate is served with its state's `last_time`.
- **V1 is withheld.** Its `ir_mod` is 9 dp (`v1:pool/interest.rs:41`, `:84`) and `cur_ir` enters the accrual as
  `cur_ir·100` at 9 dp (`v1:pool/interest.rs:108-112`). There is no verified port, so `Metrics` serves no V1 APR.
- **BLNT** is closed source. From chain data it appears to take a 0.2% protocol fee off gross interest before the
  backstop share (inferred, `blnt/reserves.go:23-27`), so a BLNT model supply rate is approximate (`fee_rate_inferred`).

### How interest compounds

Each load multiplies `d_rate` by `1e12 + ceil(floor(Δt·1e12 / SECONDS_PER_YEAR)·cur_ir / 1e7)`
(`v2:pool/interest.rs:93-97`), rounded up (`v2:pool/reserve.rs:72`). The new interest, less the backstop's floor share,
raises `b_rate` (`v2:pool/reserve.rs:97-106`). `SECONDS_PER_YEAR = 31536000`, a 365-day year (`constants.rs:10` in
both); `yield.go`'s `SecondsPerYear` and the emissions APR use the same year. Interest is simple within one touch and
compounds across touches, which come at irregular times. So the APR is canonical and every APY is a convention,
named by `apy_convention`. Which one the API serves for a model rate is decided there; `yield.go` implements only
`realised`. An APY is display-only: never summed, compared for a decision or fed into another figure.

| `apy_convention` | APY |
|---|---|
| `realised` | `(r1/r0)^(1/years) − 1` over a realised window |
| `daily` | `(1 + APR/365)^365 − 1` from a model rate |
| `continuous` | `e^APR − 1` from a model rate |

### Realised rate over a window: growth of the claim

`RealisedAPR = (r1/r0 − 1) · SECONDS_PER_YEAR / (t1 − t0)`, exact in `big.Rat`, where `r` is one reserve's `b_rate`
(supply) or `d_rate` (borrow). `RealisedAPY = (r1/r0)^(SECONDS_PER_YEAR / (t1 − t0)) − 1`, display only.

- **It measures what a supplier is owed, not what they can withdraw.** The claim and the withdrawable amount part
  when the reserve is 100% utilised (nothing left to withdraw), the pool is not active, or the backstop carries debt
  in the reserve: debt moved to the backstop (`v1:pool/bad_debt.rs:18-52`; V2 `v2:pool/bad_debt.rs:53-75`, until
  `default_liabilities`) keeps accruing through `d_rate` into `b_rate` though no one may repay it. A frozen,
  fully utilised reserve holding such debt shows a high realised rate nobody can collect. `ComposeNetYield` takes these
  facts and sets named `Caveats`; `Rankable` is the gate for any "earns most" list and refuses a yield with any caveat,
  or with an unknown fact.
- **It depends on the window's length** (compounding and quiet stretches both enter), so pools compared side by side
  must share one window; the API fixes the window per comparison.
- **`t0` and `t1` are the two states' `last_time`**, not the query bounds: a stored rate is as of its last touch, so
  dividing by the query window would understate a quiet reserve's rate.
- **Linear over the window**, so it includes the compounding inside it. Two halves' `APR·years` add up to the whole
  only with the cross term `(a1·y1)(a2·y2)`. A 12.11% model supply rate held over 30 days of hourly accruals realises
  12.17% (`TestRealisedAPR_MatchesModelSupplyRate`, which pins the compounded model within its derived bound, 2.4e-7).
- **What it includes.** After creation, only accrual and defaults write `b_rate` (`v2:pool/reserve.rs:102`,
  `v2:pool/user.rs:112`; `v1:pool/reserve.rs:106`). The backstop's take is already out of it. On BLNT (closed source)
  the fee is inferred to come out before `b_rate` too. A gulp of donated tokens goes to `backstop_credit`, not `b_rate` (`v2:pool/gulp.rs:33`).
- **Defaults.** A V2 default lowers `b_rate` by `ceil(default·1e12 / b_supply)`, clamped at 0
  (`v2:pool/user.rs:110-115`). The negative realised supply rate is real and is never clamped. V1 has no write that
  lowers `b_rate` (its bad debt moves to the backstop, `v1:pool/bad_debt.rs`), so V1 realised supply is never negative on paper.
  Only accrual writes `d_rate` (`v2:pool/reserve.rs:72`), so realised borrow is never negative.
- **Validity.** Both rates come from one reserve at one scale: 1e12 on V2, 1e9 on V1 (`constants.rs:4` in both), and
  1e12 on BLNT as inferred (closed source); the ratio itself is scale-free. Refused: `r0 ≤ 0` (a `b_rate` defaulted to
  0 has no ratio after it), `r1 < 0`, a window under one hour (`MinRealisedInterval`, the stored grain), and
  `ErrLowResolution` unless one unit of this `r0` annualised over this window is below half the 4th decimal
  (`r0·years > 20000`). A partial default can leave `b_rate` far below the scalar: `r0 = 1000, r1 = 1001` over an hour
  would render 8.7600, so the caller shows "insufficient resolution", never a number. With no b-tokens or no debt a load accrues nothing (`v2:pool/reserve.rs:50-60`,
  `v1:pool/reserve.rs:67-77`), so 0 over that time is true. Both rates start at the scalar when a reserve is created and
  are never reset (`config.rs:136-145` in both); a config change resets only `ir_mod` (`config.rs:125-133`).

### Emissions APR and net yield

- **Emissions APR**, as `/v1/lending/pools/{pool}/emissions` serves it: `eps·31536000 / 10^(7+d) · P ÷ USD(side)`,
  where the side is the supplied underlying for a supply stream and the borrowed one for a borrow stream, `d` and `P`
  the emission token's decimals and price; exact until 4 dp (`lending_emissions_usd.go:174-223`). A thin,
  unverified or missing price gives no APR (`:63-78`), nor does an unread, unpriced, empty or sub-$1 side (`:206-223`).
- **Tokens per 1000 USD per year** is `eps·31536000 / 10^(7+d) · 1000 ÷ USD(side)`: free of the emission token's
  price, so it stays true when that price is thin (`:225-243`).
- **Net yield** (`ComposeNetYield`), higher is better on both sides: supply = base + emissions; borrow = emissions −
  borrow rate. The base is a model or a realised rate.

| Missing | Net | Why |
|---|---|---|
| Nothing | The value | |
| Emissions | The rest, `lower_bound`, `excluded: [{kind: emissions, reason}]` | Emissions are ≥ 0, so they only add |
| Base | Null; `excluded` names it | A base can be negative or is a cost: no bound either way |

A missing component is never read as zero, and no thin-market price enters either figure.

### On `GET /v1/lending/rates`

Each row's `yield` uses the realised rate as the base, over one `window` (24h, 7d or 30d) for the whole response.

- **The two states** come from `lending_state_hourly` (`LendingRateStates`, read from the base slack before the window
  to the watermark's hour). The slack is an hour or a 24th of the window, whichever is longer (1h, 7h, 30h). The base is
  the state in force at the window's start if it accrued within the slack, else the first state inside the window. An
  older state is never the base: a reserve untouched for 59 days would otherwise average those days into a "7d" rate.
  One bounded probe per key (newest row up to the slack, no entry read) tells `base_state_before_window` from
  `no_base_state_in_window`. The span is the two states' `last_time` (`realised_span_seconds`). A span under half the
  window does not rank.
- **History lag.** `yield_history_through` is how far the history is derived. More than 2 hours behind the request, the
  response is stale and nothing ranks (`rate_history_behind`).
- **Emissions** are the side's current stream (`net_basis: realised_base_current_emissions`). `0.0000` only when the
  stream list was read whole (`reserve_list_unread` and `emission_stream_undecodable` otherwise, which `/emissions` names
  as `streams_incomplete_reason`).
- **Known limit: the net pairs a past base with today's emission rate.** The realised base covers the span; the
  emissions are the rate in force now. A rate changed inside the window is not detected: a stream's `last_time` is not
  when its rate was set, since `update_emission_data` (`pool/src/emissions/distributor.rs`) moves it to the ledger time on
  every accrual, so any user action on the reserve resets it. Every net that adds a stream carries the caveat
  `emission_rate_is_current_not_window_average`; it informs and does not block ranking.
- **Ranking** needs `Rankable`, an `obtainable` row and the gates above. On V1 the realised rate is served, emissions are
  null (`blend_v1_emission_storage_unverified`) and no V1 net ranks, because its pool status is unknown. On BLNT the
  backstop's debt-carrying address is unverified, so `backstop_liabilities_unknown` keeps every BLNT net out of a ranking.
  A net that leaves a component out (`net_lower_bound: true`) is a floor, not a figure: it never ranks, with the reason
  `net_lower_bound`, so `/rates` `rankable` and the summary agree.
- **Cost.** Each pool's inputs are cached per window and derived hour (one minute; 15 s after a failed or timed-out
  read; at most 3 entries per pool the reserves cache holds), read after the reserves in their own fan-out, and each fill
  takes at most 3 s: a slow lake nulls only the yield block, once per pool per 15 s. The history's extent is cached 30 s.

### On `GET /v1/lending/yields/summary`

The ranking table is `buildLendingRates`, the function `/rates` builds its rows with, split per side: the same rows,
caches, window and reasons, so a summary side equals its `/rates` yield field for field. Only `rankable` sides are ranked,
by the exact net yield before its 4 dp rounding, highest first; equal nets are ordered by pool id, then asset (each
table is one side). Every other side is listed in `unrankable` with its
reasons and counted per reason, never dropped and never ranked last. It adds no lake read of its own.

### On `GET /v1/lending/yields/history`

One reserve side, one point per complete UTC day (at most 1,998, default 90). The history's watermark hour is never read,
so the series ends at the start of the day holding it (`served_through`).

- **Realised.** Each day is a one-day window under the `/rates` rule: the base slack is 1 h, the base is the previous day's
  last state if it closed in that hour, else the day's first state, and the end is the day's last state. A day with no pair
  is null with the `/rates` reason. Another day's rate is never carried into it and nothing is interpolated.
- **Utilisation.** Taken from the state in force at the day's close, read only from that day or its slack hour.
- **Emissions.** Read from the rollup's stored `reserve_schedule` rows for the side. `emissions_apr` is the stored day's USD
  × 365 ÷ the side's USD at the close (`emissions_basis`), with the side valued at that day's reserve price through the
  history walk (at most 48 h old, never later). The rules match the `/protocols` emissions block:
  - A stored day with no row is `0` tokens only while the `blend` (or `blnt`) writer is verified, and a `0.0000` APR only
    over a valued side; over an empty, dust or unpriced side the APR is null with the side's reason.
  - A day the rollup has not stored is `days_not_valued`.
  - A stored refusal (for example `price_withheld` on a thin day) keeps the tokens and nulls the USD.
- **Source exclusions.** The side's price is read now, under the exclusions in force now. The stored USD was valued under
  those in force at `emissions_valued_at`; an exclusion created or lifted later re-values the days it covers on the rollup's
  next cycle (`planExclusions`), and until then the day serves its earlier valuation.
- **Known limit.** The denominator is the side at the close, not its average over the day. A day whose side changed a
  lot reads high or low.
- **Cost.** One request makes these reads, side by side and cached together for a minute (15 s when a read failed), each
  bounded by 3 s; the response waits 0.5 s past that for them. A slow read nulls only its own figures with a timed-out
  reason and the response is degraded.
  - one lake query: per day, the first and last row of one ResData key (`LendingRateDays`);
  - two Postgres reads: the coverage, and the days;
  - one daily price walk.

  Every request, cached or not, is charged one rate-limit token per 90 days of range started.

## Pool factories (trust roots)

A contract's events are attributed to Blend only if the contract is one of
these factories or a pool one of them deployed. Both emit only `deploy`
(pure factory signature), body = the new pool's `Address`.

| Factory | `deploy` count | first → last ledger | Notes |
|---|---:|---|---|
| `CCZD6ESMOGMPWH2KRO4O7RGTAPGTUPFWFQBELQSS7ZUK63V3TZWETGAG` | 17 | 51,499,915 → 55,857,910 | **Earlier factory — not in our discovery docs; found via lake verification.** |
| `CDSYOAVXFY7SM5S64IZPPPYB4GVGGLMQVFREPSQQEZVIWXX5R23G4QSU` | 12 | 56,615,475 → 64,139,127 | Pool Factory V2 (documented). |
| `CACUXRNBUFV7BFPKUDLVJFQI6H7EHHNSJPOFJSCWJCYUUYMORM6C63AL` | 1 | 64,698,892 | Pool Factory **v2.1** (see [Blend v2.1](#blend-v21)). |

Also tracked: **Backstop V2** `CAQQR5SWBXKIGZKPBZDH3KM5GQ5GUTPKB7JAFCINLZBC5WXPJKRG3IM7` and **Backstop v2.1**
`CCS4AZ5ORM6VLLPJTJUFRNXWBMHOO3L5WHHRPL2ZMILE35ZDMQFHOQMJ`.

## Blend v2.1

v2.1 is not new contract code. It is the audited v2.0.0 pool factory, backstop and pool WASMs redeployed on
2026-09-30, after the Comet pool exploit of 25 August 2026 drained the V2 backstop's BLND:USDC Comet pool
`CAS3FL6T…`. It has its own backstop, its own factory and a new Comet v1.1.0 BLND:USDC pool, and shares the Emitter.
Sources: Blend's `mainnet-deployments.md` ("v2.1 Mainnet Smart Contract Addresses") and blend-ui PR #238; every row
below was confirmed in the lake.

| Contract | Id | First ledger | WASM | Instance |
|---|---|---:|---|---|
| Comet v1.1 LP | `CASYAKK3SHDN6S2E6IUOBVRXT3KKPVQCVQO4GNBDTVE6XZQQMW4UMIHE` | 64,698,888 | `d735c339…` | BLND 0.8 / USDC 0.2, fee 0.3% |
| Pool factory | `CACUXRNBUFV7BFPKUDLVJFQI6H7EHHNSJPOFJSCWJCYUUYMORM6C63AL` | 64,698,890 | `31328050…` | `PoolMeta{backstop: CCS4AZ5O…, pool_hash: a41fc53d…}`, no `Owner` |
| Backstop | `CCS4AZ5ORM6VLLPJTJUFRNXWBMHOO3L5WHHRPL2ZMILE35ZDMQFHOQMJ` | 64,698,891 | `c1f4502a…` | `BToken = CASYAKK3…`, `PoolFact = CACUXRNB…`, Emitter `CCOQM6S7…` |
| Pool "Fixed v2.1" | `CBAKAZUEJBAFA2DCGBRS2WKJT3FNIMJBHTFL76AY7XMAVEINQNNIQWAO` | 64,698,892 | `a41fc53d…` | `Backstop = CCS4AZ5O…` |

- **A pool's backstop is the one its factory fixed at creation.** v2.0.0 sets it only in the pool's constructor from
  the factory's `PoolMeta`, so every V2-factory pool keeps Backstop V2 permanently and the v2.1 pool is backstopped by
  Backstop v2.1. The indexer reads it from the pool instance's `Backstop`; nothing maps a pool to a backstop by name
  or version. v2.1 pools are V2 pools for decoding (`PoolVersionForFactory`), protocol `blend`, lending-state
  protocol `blend_v2`.
- **The v2.1 factory is permissionless**, like the V2 factory: anyone can `deploy` a pool from it, and every child its
  `deploy` event announces is admitted exactly as a V2-factory child is. That is safe for the same reason: the factory
  deploys only its pinned pool WASM `a41fc53d…` (the audited v2.0.0 pool, `PoolMeta.pool_hash`) with its fixed backstop,
  and it has no `Owner` and no upgrade entry point, so neither can change. A child is trusted for its code and its
  backstop, never for its name.
- **Backstop V2 today:** its LP pool was drained in the exploit, its reward zone is empty (six `rw_zone_remove` on
  2026-08-26), and it is not withdraw-only on chain (deposits are blocked only in Blend's UI).
- **Emitter:** still points at Backstop V2 (`Backstop = CAQQR5SW…`, `BToken = CAS3FL6T…`); its last `distribute` was
  2026-08-26 and no backstop swap is queued. No BLND has been emitted to any backstop since.
- **Unfunded credit.** The emitter does not know Backstop v2.1, so it runs in backfill (`Backfill = true`, written at
  ledger 64,793,964): `distribute` credits 1 BLND/s, up to 10,000,000 BLND, with no BLND behind it. 2,586,297 BLND was
  credited 2026-10-06 → 2026-11-05 and the backstop holds 0 BLND. While a pool's backstop has `Backfill = true`, the API
  serves its emission streams' token rates (and `/rates`' tokens per $1,000) but never their USD, APR or net-yield
  share: each names `unfunded_credit` (`/emissions` `usd_reason` and `emissions_apr_reason`, `/rates`
  `emissions_apr_reason` with `net_lower_bound`, the emissions history and its rollup `usd_reason`). This covers the
  pool-side reserve schedule and both backstop allocation shares: they are paid from the same credit. Claims are not
  covered: a claim is BLND that moved, valued as usual. A flag that is not read is never taken as cleared: the streams
  name `backfill_unread` instead. `/lending/protocols` keeps credited schedule and allocation tokens out of each
  stream's `amount` and serves them as `credited_unfunded`, named in `excluded`.
- **A backstop the emitter's drop paid was funded.** Backstop V2 `distribute` (v2.0.0
  `backstop/src/emissions/manager.rs`) sets `Backfill = true` while the emitter has no distribution time for it and
  credits up to `MAX_BACKFILLED_EMISSIONS` (10M BLND), which "must fit within the maximum drop amount from the
  emitter"; it clears the flag on the first `distribute` after the emitter's swap. The backstop's `drop`
  (`contract.rs`) appends itself, last, with its whole backfill total to the emitter's drop list. Mainnet: the emitter
  `swap` to `CAQQR5SW…` at 57,467,277 and its `drop` at 57,467,292 paid `CBBUMX75…` 1,000,000, `CBF5LTJ5…` 1,000,000
  and, last, `CAQQR5SW…` 4,709,269 BLND; V2's flag was then cleared at 57,467,326. So a backstop whose own drop entry
  is recorded in `blend_emitter_events` (`BlendEmitterDroppedTo`, the drop's last recipient only) is funded for every
  backfill day; v2.1 (no swap, no drop; the emitter still pays V2) is not. A missing drop row proves no drop only
  while the `blend_emitter` projection is verified from its genesis (its ADR-0033 verdict; the emitter predates every
  backstop); otherwise, or with no drop reader, a set flag is `backfill_unread`, stored and re-valued by the daily sweep
  once the verdict holds. A failed drop or verdict read is `backfill_unread` and degraded: the rollup does not store
  the day and retries it. No contract id is part of the rule.
- **Each past bucket takes the flag in force then.** `lending_state_hourly` captures each Blend backstop's `Backfill`
  key; the history (each 1h or 1d bucket) and the rollup (each day) read its seed and changes: cleared throughout the
  bucket is funded, set at any hour of it is `unfunded_credit`, and an hour with no readable flag is
  `backfill_unread`. A line spanning a clearing serves the funded buckets' USD as a lower bound.
- **Backstop value:** the backstop holds 8,955.2686249 of 9,013.6276529 LP (99.35%); the LP floor is 7,338.4185711 USDC
  (`internal/cometlp/valuation_test.go`).
- **Catch-up** (the [replay decision rule](../architecture/ingest-pipeline.md#the-replay-decision-rule); every source
  here is projected):
  `projector-replay` rewinds the live cursor, waits for the projector to re-walk the range, then refreshes the price
  aggregates over it. Each of steps 1-3 re-walks ~1M ledgers, longer than the default `-wait-timeout` (30m); on a
  timeout the rewind stands but the aggregates are NOT refreshed. So pass `-wait-timeout 12h`, and if one still times
  out, do not re-run it: recover with `stellarindex-ops projector-replay -config PATH -source <source> -refresh-only
  -from <its -from> -refresh-to <the tip ledger> -write`.
  1. `stellarindex-ops projector-replay -config PATH -source comet -from 64698888 -wait-timeout 12h -write` (trades
     and liquidity of `CASYAKK3…`). This changes the served BLND price buckets from 30 Sep 2026 on, and so the stored
     USD valued against them, which the rollups' daily sweeps re-value.
  2. `stellarindex-ops projector-replay -config PATH -source blend -from 64698890 -wait-timeout 12h -write` (the v2.1
     `deploy`, then `CBAKAZUE…`'s ~20k events from 64,698,892).
  3. `stellarindex-ops projector-replay -config PATH -source blend_backstop -from 64698891 -wait-timeout 12h -write`. The WASM replay
     gate checks every backstop the decoder claims; with Backstop V1's WASM `62f61b32…` now audited
     ([wasm audit](../operations/wasm-audits/blend.md#backstop-v1-wasm-62f61b32--audited-2026-11-28)) it admits this
     range (`TestGate_BlendBackstopV1Admitted`). Until it has run, Backstop v2.1 events from before the deploy of this
     change are missing, so the `blend_backstop` projection does not reconcile and every Blend pool's
     `backstop_alloc` and `backstop_claims` history (and their rollup rows) is bounded as `history_unverified`; v2.1's
     allocation history also lacks the credit issued before the deploy. Live backstop size, Q4W and current emission
     streams come from contract storage and are not affected.
     A full replay from the backstop genesis is now legal too. The 2026-07-04 catch-up started at 55,000,000, after
     most V1 activity, so run it only if the `blend_backstop` reconcile still reports missing rows after this step. It
     adds only V1 backstop rows (account activity, backstop positions and depositor lists for V1 pools; no USD or
     emission figure reads V1 backstop events), but it is not cheap: `projector-replay` rewinds the LIVE
     `blend_backstop` cursor to 51,499,546 and the live projector re-projects ~15M ledgers to the tip, so new backstop
     rows stall until it is back. The default `-wait-timeout` (30m) is far too short; run it as
     `projector-replay -config PATH -source blend_backstop -from 51499546 -wait=false -write` (returns once the cursor is
     rewound; watch the projector's lag) or with `-wait-timeout` set past the measured catch-up time.
  4. `systemctl stop lending-state.timer`, then two scoped walks, so the Comet pool's can resume (a scoped walk resumes only when every contract in it is a Comet
     pool) and earns its walked marker, without which its LP tier serves no `lp_value`:
     `stellarindex-ops ch-entry-history -lending-only -from 64698888 -lending-contract CASYAKK3SHDN6S2E6IUOBVRXT3KKPVQCVQO4GNBDTVE6XZQQMW4UMIHE -write`
     (re-run the same command after a failure: it resumes after `lending_state_walk_progress:v1:CASYAKK3…`, and marks
     `lending_state_walked:v1:CASYAKK3…` once it reaches the watermark), then
     `stellarindex-ops ch-entry-history -lending-only -from 64698888 -lending-contract CBAKAZUEJBAFA2DCGBRS2WKJT3FNIMJBHTFL76AY7XMAVEINQNNIQWAO,CCS4AZ5ORM6VLLPJTJUFRNXWBMHOO3L5WHHRPL2ZMILE35ZDMQFHOQMJ -write`,
     then `ch-entry-history -lending-only -prove -from 64698888` (reads only). The second walk names an interest pool,
     so it arms the interest redo: `ch-entry-history -lending-only -interest-only -from 64698888 -write` through the tip.
     On r1, the three earlier Comet pools have no walked marker yet: after this release, walk each once from its
     creation ledger, alone so it resumes: `-from 51499546 -lending-contract CAS3FL6T… -write`, `-from 65134030
     -lending-contract CDQMIKIH… -write` and `-from 65134032 -lending-contract CA5HX3D4… -write`.
  5. Walk the Blend backstops' `Backfill` history (a key this change starts capturing):
     `stellarindex-ops ch-entry-history -lending-only -from 51499546 -lending-contract
     CAQQR5SWBXKIGZKPBZDH3KM5GQ5GUTPKB7JAFCINLZBC5WXPJKRG3IM7 -write` with the timer still stopped (v2.1's backstop is
     already in step 4's list), then `ch-entry-history -lending-only -prove -from 51499546` (reads only; `-prove`
     takes no `-lending-contract` and checks every registered contract over the range), then
     `systemctl start lending-state.timer`. Until the walk has run, a V2 day the rollup re-values is stored as
     `backfill_unread`.
  6. The emissions and revenue rollups need no command: their daily sweeps value the new pool's days once its writers
     and the lake have passed them, and re-value the refused `backfill_unread` days after step 5. The stored valuation
     revision is bumped (`lendingEmissionsValuationRev` 2): the rollup re-values every row of the old revision under the
     rules above, so v2.1's credited days do not keep the full USD stored before this change.
- **Seen and excluded:** a trial stack seven days earlier with the same WASMs — Comet factory `CCCBCZXK…`, LP
  `CCNDNFA7…`, factory `CB3JTV6G…`, backstop `CDLMDZH2…`, pool `CDW2364C…` (also named "Fixed v2.1"). No public
  source calls it Blend and it holds a few dollars; it is gated out by contract id, never by name. Also excluded: the
  Comet v1.1 pools `CBGQHIZU…` and `CBFKHCZD…`, whose "BLNT" is `BLNT:GBRDT5KN…`, not the real BLNT
  (`BLNT:GAP2ACGH…`).

## Pools (30 — every contract the factories deployed)

The 9 pools that have emitted liquidation auctions (`new_auction` /
`fill_auction`) are marked **active**; the rest were deployed but have no
auction activity in the lake (they may still have supply/borrow flow).

### Deployed by `CCZD6ESM…` (17)

```
CADP6E57HEJOAWHBSTEDJYFJSRU5C5D7YBHFEET23CAHD2KGD4XKCFMS
CAQF5KNOFIGRI24NQRRGUPD46Q45MGMXZMRTQFXS25Y4NZVNPT34GM6S   active
CB22FIF722FWWHKDX6URY2LHTOS6TWLPXL2IOGY5QS6YNQXTRBDCNPD3
CB7V7T52OLKMBC5QPL7GH2OKR4XV6YWDURUXSAAAFCPSNX7EPBYF5DJE
CBP7NO6F7FRDHSOFQBT2L2UWYIZ2PU76JKVRYAQTG3KZSQLYAOKIF2WB   active
CBQPFUWOMGTGC5X65J52Z2OHFWYWFCA3TMYCVY6G2T2SB326WW45HF2G
CBVOPI6QC6OWVCOEZDCFELAGQNAOHUS4CWOKAVADKQZXVSWR2R5IAKO7
CCTZXMW3DJIKDI3UVDUJR6PM4WFFEB5RIWDXJBGIEFBD5XFHI26LZ5BU
CDAKUFO3WOUG2DLY6XTNRKBSK53VJTJXMTOUEMPKOWN4R756OFICXWID
CDE65QK2ROZ32V2LVLBOKYPX47TYMYO37Z6ASQTBRTBNK53C7C6QF4Y7   active
CDIUMS2ZNGNGHDRBKFXS4QU23ATPYCTDBUHGZ6FS2MPAEY37FAC4JD3R
CDJ6Q3A2NUK3ANWFGXCHUBPQJXKAXBHNUVILGTEOTSEH2NDZC4FI632B
CDJD2PFCHD2R4SHP3WJ4C6JEF445ODSO74WOCKNFS25I4XI7HMLK3VYO
CDK4KXOYG332TO7VDARUJ66RMQTEADFSZY3RDJZQBS7ZFCD25RV52NXP
CDL3EQ4P3DQH5Q6BT3AINZCCJKUHSXPJAOF7YP3JE7MFJX7FGXHPT27B
CDU4RTOYFZERUD727WW6VRXH5IK35GLCXCPK5ILUYRLLYYMTYSCJXUEA
CDVQVKOY2YSXS2IC7KN6MNASSHPAO7UN2UR2ON4OI2SKMFJNVAMDX6DP   active
```

### Deployed by `CDSYOAVX…` (12)

`CC4HHXPK…` (2026-07-28) and `CAIYBZSB…` (2026-08-26) are genuine V2-factory pools; `CAIYBZSB…` was never configured
or used after its deploy.

```
CAIYBZSBI6XXI3W7EDXDRWLUBK3RCAPHTK4DNX74DZGWE53KYWBHE236   never configured
CC4HHXPKR3FIXUQEC53MAK2IVWD6APAEBBXP5XCIW5FISN6PQOAC6UXG
CADR6Q2UOCDJAGXMAB2E6SRT35STLZ2IGLZUCXJQG7TC2LNKCU5RTQVY
CAE7QVOMBLZ53CDRGK3UNRRHG5EZ5NQA7HHTFASEMYBWHG6MDFZTYHXC   active
CAJJZSGMMM3PD7N33TAPHGBUGTB43OC73HVIK2L2G6BNGGGYOSSYBXBD   active
CALRF5I2OCJCU577R6MZBCY5IIXNMAAG6PNMN7GUKEYIXBJCJN2FJRVI
CB4OFHAY2TAEYUVPOJS36S657C6NYMSIFUNCCA5AHYT46Y5XUID3O2ED
CBNR7PYFY775UG7W37B4OJG2OBBUKLFW6VIBHFDKKLR2HECPRMRZMDK3
CBYOBT7ZCCLQCBUYYIABZLSEGDPEUWXCUXQTZYOG3YBDR7U357D5ZIRF   active
CCCCIQSDILITHMM7PBSLVDT5MISSY7R26MNZXCX4H7J5JQ5FPIYOGYFS   active
CDMAVJPFXPADND3YRL4BSM3AKZWCTFMX27GLLXCML3PD62HEQS5FPVAI   active
CDZVHCO7LDUJZSME3PJPJXAKT7F6W5IXSOXTJ2QEK3Y2X2CDUREBUMUY
```

`CCCCIQSD…` is the YieldBlox pool: its instance `Name` is `"YieldBlox"`, and Script3's incident
remediation repository names the same id `YBX_POOL`
([`src/config.js`](https://github.com/script3/yieldblox-incident-remediation/blob/main/src/config.js)).
The explorer's curated name for it rests on that second, independent source.

### Deployed by `CACUXRNB…` (1, v2.1)

```
CBAKAZUEJBAFA2DCGBRS2WKJT3FNIMJBHTFL76AY7XMAVEINQNNIQWAO   Fixed v2.1; backstop CCS4AZ5O…
```

## Events decoded (from pool contracts)

Verified against `blend-contracts-v2` `pool/src/events.rs` /
`pool-factory/src/events.rs`.

| Event topic[0] | Where it lands |
|---|---|
| `deploy` (factory) | registers the new pool (pool registry) |
| `new_auction`, `fill_auction`, `delete_auction` | `blend_auctions` |
| `supply`, `withdraw`, `supply_collateral`, `withdraw_collateral`, `borrow`, `repay`, `flash_loan` | `blend_positions` |
| `gulp`, `claim`, `reserve_emission_update`, `gulp_emissions`, `bad_debt`, `defaulted_debt`, `update_emissions` (V1) | `blend_emissions` |
| `set_admin`, `update_pool`, `queue_set_reserve`, `cancel_set_reserve`, `set_reserve`, `set_status`, `new_liquidation_auction` (V1), `delete_liquidation_auction` (V1) | `blend_admin` |

## V1 pool-factory's 3 extra topics — HANDLED (ROADMAP #89, 2026-07-10)

A read-only topic census against the 27 gated pools + 2 factories
found 778 real events (0.14% of this source's lake volume) across
3 topics `classifyAny` didn't recognize, all specific to the V1
pool-factory (`CCZD6ESM…`)'s simpler/different vocabulary — real-lake-
bytes verified at ledgers 51,524,668 / 51,611,821 / 54,890,906:

- `update_emissions` (543 events) — 1 topic, bare-i128 body (a
  pool-wide emissions total, not V2's per-reserve
  `reserve_emission_update` map) → `blend_emissions`.
- `new_liquidation_auction` (234 events) — 2 topics (no
  `auction_type`), body `Map{bid, lot, block}` — the SAME
  `AuctionData` shape `decodeAuctionData` already parses for V2's
  `new_auction`, just missing the `auction_type` topic + `percent`
  field. Lands in `blend_admin` (not `blend_auctions`, which requires
  a non-null `auction_type`) — `Target`=user, `attributes`={bid, lot,
  block}.
- `delete_liquidation_auction` (1 event) — 2 topics, `ScvVoid` body →
  `blend_admin`.

Migration 0097 widened `blend_emissions.event_kind` /
`blend_admin.event_kind`. Full evidence trail + golden tests:
`internal/sources/blend/README.md` + `v1_pool_factory_test.go`.
Historical replay from the source genesis (`blend.FactoryGenesisLedger`,
51,499,546 — 369 ledgers before the V1 factory's first deploy at
51,499,915, so no V1 pool's events are skipped) has run
(`projector-replay -source blend -from 51499546`): the daily ADR-0033
pass reports `blend` `complete=true` with substrate verified over
[51,499,546, 64,688,438] (r1, 2026-09-30).

## Backstops (3 — decoded by the `blend_backstop` source)

Like the pool factories, the Backstop was redeployed — V1, V2 and v2.1 all have
on-chain activity. Their event surface (different from the pools) is
decoded by the dedicated **`blend_backstop`** source (migration 0063 +
0095; 12 event kinds), gated on the contract addresses below
(`blend_backstop.MainnetBackstops`). They
now fold into this protocol page (roster **module** rows +
the lake event breakdown + `events_24h`) and back the "Backstop volume
/ events" KPIs in the lending analytics block. Lake-verified
2026-06-12; independently corroborated by the community Dune dashboards
(mootz12/blend-v2-events shows the V2 backstop's ~92k event rows).

| Backstop | Address | Lake events (top kinds) |
|---|---|---|
| V1 (**previously undocumented**) | `CAO3AGAMZVRMHITL36EJ2VZQWKYRPWMQAPDQD5YEOF3GIF7T44U4JAL3` | queue_withdrawal ×1,374 · gulp_emissions ×209 · dequeue_withdrawal ×143 · claim ×6 · rw_zone ×5 (51.49M→62.08M) |
| v2.1 | `CCS4AZ5ORM6VLLPJTJUFRNXWBMHOO3L5WHHRPL2ZMILE35ZDMQFHOQMJ` | distribute ×357 · deposit ×77 · gulp_emissions ×25 · queue_withdrawal ×21 · withdraw ×9 · dequeue_withdrawal ×7 (from 2026-10-06; lake census 2026-11-28) |
| V2 (documented) | `CAQQR5SWBXKIGZKPBZDH3KM5GQ5GUTPKB7JAFCINLZBC5WXPJKRG3IM7` | queue_withdrawal ×1,312 · deposit ×634 · claim ×570 · distribute ×247 · dequeue_withdrawal ×163 · donate ×132 · withdraw ×30 · gulp_emissions ×11 · rw_zone_add ×5 |

> **Why they're a separate source, not the pool gate:** backstop event
> bodies differ from the pool events sharing the same topic names
> (`claim`, `withdraw`, `gulp_emissions`) — routing them through the pool
> decoder would mis-decode. So the contract-id gate (not the topic
> symbol) disambiguates a backstop event from a pool event, and the
> backstop lands in its own `blend_backstop_events` table via the
> `blend_backstop` source.
>
> **Provenance:** the event schemas were originally reverse-engineered
> from mainnet lake samples (2026-06-15). On **2026-07-09** a read-only
> lake audit cross-checked the V2 shapes directly against the Blend
> team's published source (`blend-contracts-v2`
> `backstop/src/events.rs`) and found + fixed six decode bugs: V1
> `gulp_emissions` was 100% mis-decoded (wrong topic arity + body
> shape); the V1 reward-zone topic (`rw_zone`, distinct from V2's
> `rw_zone_add`) was never classified at all, silently dropping 5 real
> events; `rw_zone_add`'s second body element is `Option<Address>`, not
> a `u32` index; `gulp_emissions`' topic[1] is the pool address, not a
> "token"; and `withdraw`'s body order (`shares, tokens`) is opposite
> `deposit`'s (`tokens, shares`), which was being promoted
> positionally. `rw_zone_remove` was added (zero lake occurrences ever)
> per the EVERY-event principle but remains unverified against real
> bytes. See `internal/sources/blend_backstop/decode.go` +
> `CHANGELOG.md` for the full detail. The source remains
> **live-capture only** (no historical backfill / `BackfillSafe`-style
> flip) until the required historical replay
> (`projector-replay -source blend_backstop -from 51499923`) lands —
> that replay both backfills V1 genesis→now and corrects previously
> mis-mapped `withdraw` / `gulp_emissions` / `rw_zone_add` rows written
> under the pre-fix decoder. **Blend team:** please confirm the V1
> backstop address and the event schemas.
>
> **Update 2026-07-09:** an Emitter-contract event surface DOES exist —
> the Emitter contract
> (`CCOQM6S7ICIUWA225O5PSJWUBEMXGFSSW2PQFO6FP4DQEKMS5DASRGRR`) is now
> covered by the dedicated `blend_emitter` source (`distribute` /
> `drop` / `q_swap` / `swap`, gated on contract identity — its
> `distribute` topic collides with this Backstop's own `distribute`
> event above). See [`docs/protocols/blend_emitter.md`](blend_emitter.md).

## Backstop LP value: `lp_value` on `GET /v1/lending/pools/{pool}/backstop`

The Blend V2 backstop holds shares of the Comet BLND:USDC pool `CAS3FL6T…`, and the BLNT backstop's LP tiers hold
shares of `CDQMIKIH…` (BLNT/USDC) and `CA5HX3D4…` (BLNT/XLM). The tier's token is read from the backstop's storage,
and a tier whose token is one of these three curated pools carries `lp_value`, computed by `internal/cometlp` (formulas and the contract's rounding:
[`docs/operations/wasm-audits/comet.md`](../operations/wasm-audits/comet.md#storage-layout-lp-valuation)) from the
pool's `AllRecordData`, `TotalShares` and instance at the close of the newest UTC hour `lending_state_hourly` has
closed (`lp_value.hour`). The tier's tokens are today's `PoolBalance`; the pool state is that hour's.

- `floor` counts only the quote leg (USDC or XLM). It is what `exit_pool` pays at that state, never more. In USD it
  uses `min(1, P)` for USDC, a lower bound of the price, and the market price for XLM, so an XLM floor is a floor
  at the XLM price. `implied` divides it by the quote weight (×5 at 80/20); it assumes the pool is at arbitrage
  equilibrium, is always approximate, and is display only.
- `marked` prices both legs and needs a price of BLND or BLNT that excludes these pools' trades. The `comet` source
  is an exchange included in the VWAP (`internal/sources/external/registry.go`), so the BLND and BLNT prices include
  these pools' own trades, and a divergence check against them passes by construction. `marked` is therefore null
  (`no_independent_price`).
- The headline is always the floor: `tokens_usd`, `total_usd` and auction legs use it, truncated to cents, and
  `implied` feeds no total, because one hour-close sample is movable by a single-sided swap and `implied` scales that
  move by `1/w_q`. A USDC floor is a lower bound (`lower_bound`); an XLM floor is a floor at the XLM market price
  (`floor_at_quote_market_price`). A total that sums an LP floor is a `lower_bound` and `excluded` names the other
  leg it leaves out (`floor_counts_quote_leg_only`), as it names each unvalued tier.
- A frozen pool serves `floor` only (`pool_frozen`).
- The response is `stale` when the lending state history ends more than 2 h ago, since the tier's tokens are
  current and the pool state is the history's newest closed hour.
- Not manipulation-proof: one swap held across an hour boundary moves that hour's state at a cost of about
  `2·fee·Δ`. The daily lower median of the 24 hour-close values, which raises that cost, belongs to the later
  backstop rollup; this route serves one hour.
- Nothing unknown is served as zero. Each null carries a reason: `lp_history_not_walked` (the pool's keys were
  never walked on this host), `lp_history_not_covered` (the hour is past the watermark), `lp_history_not_derived`,
  `lp_state_unavailable`, `lp_state_invalid`, `lp_history_timed_out` or `lp_history_read_failed` (both also
  degrade the response), or the quote price's reason. A pool read waits at most 3 s, so a slow lake leaves every
  other field served.
- A positive value below 1e-7 USD is `"0"` with `lp_value_below_precision`. `pool_depleted` is true when the pool's
  quote-leg balance is below one whole quote token while its LP supply is positive, and `pool_quote_balance` and
  `pool_total_shares` give the pool's own figures. At the lake tip the Blend pool holds 0.4351707 USDC and
  427.4375264 BLND against 186,208,326,131,163,363,413.5993981 LP, so the V2 backstop's ~3.9e11 LP floor is about
  9.2e-10 USDC and is served as `0`. That state follows the Comet pool exploit of 25 August 2026 (the pool's
  v1.0.0 same-asset swap fault, fixed upstream in Comet v1.1.0).
- The v1.0 Blend pool can hold tokens beyond its records until someone calls `gulp`; the records are what an exit
  pays, so that upside is not counted.
- Auction backstop-token legs on `/auctions` are valued by the same function (`*_partial` names each LP floor leg). The Blend V1
  backstop stays excluded (`blend_v1_unsupported`), and `/v1/lending/protocols` backstop totals still leave LP
  tiers out (`lp_share_unvalued`).

## Emission data inventory

What the repo can establish about BLND emission data without the lake, read
2026-11-27 from the decoders, goldens and audits cited in each row. Nothing
here is served as a historical emission figure yet. BLNT's equivalent is in
[`blnt.md`](blnt.md#emission-data-inventory).

### Events

| Contract | Event | Topics | Body | Identifies | Does not identify |
|---|---|---|---|---|---|
| V2 pool | `reserve_emission_update` | `[sym]` | `(res_token_id u32, eps u64, expiration u64)` (`internal/sources/blend/decode_money_market.go:260`) | pool (emitter); reserve and side through `res_token_id`: `2·i` is reserve `i`'s dToken (borrow), `2·i+1` its bToken (supply), resolved against the pool's `ResList` (`internal/storage/clickhouse/lending_emissions_reader.go:249`) | the stream's start time other than the event's ledger; whether any supply/borrow exists to receive it |
| V2 pool | `gulp_emissions` | `[sym]` | `i128 emissions` (`decode_money_market.go:299`) | pool; the allocation it received | the split across reserves |
| V2 pool | `claim` | `[sym, from]` | `(reserve_token_ids Vec<u32>, amount_claimed i128)` (`decode_money_market.go:213`) | pool, claimer, the set of reserve token ids | the amount per reserve when the set has more than one id |
| V1 pool | `reserve_emission_update` | `[sym]` | the V2 shape (`res_token_id u32, eps u64, expiration u64`); lake body-shape census 2026-11-27 | as V2 | as V2; the eps scale (see Still open) |
| V1 pool | `claim` | `[sym, from]` | the V2 shape (`reserve_token_ids Vec<u32>, amount_claimed i128`); lake body-shape census 2026-11-27 | as V2 | as V2 |
| V1 pool | `update_emissions` | `[sym]` | bare `i128` (`decode_money_market.go:646`; lake-verified at ledger 51,524,668, `internal/sources/blend/README.md:200`) | pool; one pool-wide total | reserve, side, rate, duration |
| V2 backstop | `gulp_emissions` | `[sym, pool]` | `(new_backstop_emissions i128, new_pool_emissions i128)` (`internal/sources/blend_backstop/README.md:34`) | pool; the backstop's and the pool's share of the cycle | — |
| V1 backstop | `gulp_emissions` | `[sym]` | bare `i128` (`README.md:35`) | an amount | the pool (stored NULL, never guessed) |
| V2 backstop | `distribute` | `[sym]` | `i128` (`README.md:33`) | an amount | the pool |
| V1, V2 backstop | `claim` | `[sym, user]` | `i128` (`internal/sources/blend_backstop/decode.go:164`) | the claimer; on V2 the amount is LP tokens, with the per-pool split in same-tx `deposit` events | the pool; the V1 unit |
| Emitter | `distribute` | `[sym]` | `(backstop_id, amount)` ([`blend_emitter.md`](blend_emitter.md)) | which backstop received BLND | anything below the backstop |
| Emitter | `drop` | `[sym]` | list of `(recipient, amount)` | recipients of the one-off drops | — |

Storage: each pool holds `EmisData(res_token_id)` with `eps`, `expiration`
and `last_time` (`lending_emissions_reader.go:262`), and the backstop holds
`BEmisData(pool)`. The API reads only their current values. Their history is
not in `lending_state_hourly` (`deploy/clickhouse/lending_state.sql:8`), but
every write is a raw `stellar.ledger_entry_changes` row.

### Known holes

- A pool `claim` naming several reserve token ids is one total; it cannot be
  attributed per reserve and must be excluded, never split.
- A backstop `claim` names no pool, so backstop emissions claimed cannot be
  attributed per pool. `/emissions` refuses it as
  `blend_backstop_claim_names_no_pool` (`internal/api/v1/lending_emissions.go:132`).
  On V2 the per-pool LP is in the same transaction's backstop `deposit`
  events (their sum may be 1 below the claim); BLND appears only as the
  claim's total transfer to the Comet pool `CAS3FL6T…`.
- V1 backstop `gulp_emissions` names no pool, so V1's allocation cannot be split per pool (the stream's reason keeps
  `v1_alloc_names_no_pool`; `v1_backstop_unaudited` is deprecated). The V1 backstop WASM `62f61b32…` is audited
  ([wasm audit](../operations/wasm-audits/blend.md#backstop-v1-wasm-62f61b32--audited-2026-11-28)).
- V1 pools emit `reserve_emission_update` (5 pools, 2,804 events) beside
  the pool-wide `update_emissions`, but V1 eps is absent from `EmisData` (24 of 24 sampled keys) and its
  scale is unverified. V1 emission storage is refused as
  `blend_v1_emission_storage_unverified` (`lending_emissions.go:129`).
- The pool decoders dispatch on topic and arity within the gated pool set, not
  on WASM hash. A `claim` or `reserve_emission_update` in any other body shape
  fails decode and is never written (`decode_money_market.go:213`, `:260`).

### Settled by the lake census (2026-11-27)

A production census of the ClickHouse lake and Postgres answered the
questions this section used to list as open.

- **A. Unit of the V2 backstop `claim` amount: LP tokens.** Of 26,313 V2
  backstop claims, all a bare `i128`, 26,295 have a same-transaction backstop
  `deposit` by the claimer: 25,742 equal the deposit's `tokens_in`, 553 are
  exactly 1 above the sum of the deposits, and the 18 without a deposit are
  zero-amount claims. Five traced transactions show BLND moving from the
  backstop to the Comet pool `CAS3FL6T…`, a Comet join, and a `deposit` whose
  `tokens_in` equals the claim. So the claimed emissions arrive as a deposit:
  the account earnings route counts them in `net_flow`, not `accrued`.
- **B. WASM lineage and V1 topics.** In the lake's contract lineage every V1
  pool with events (16 of the 17 V1-factory pools; the 17th has none in the
  census) runs `baf978f1…`, and all 10 V2 pools, including `CDZVHCO7…`, run
  `a41fc53d…`. V1 pools emit `reserve_emission_update` (5 pools, 2,804
  events) and `claim` (4 pools, 16,626 events), both in the V2 body shape;
  `update_emissions` (5 pools, 561 events) is the V1 counterpart of
  `gulp_emissions`. Lake and Postgres counts agree, except V2 pool claims
  (15,752 in the lake, 15,754 in Postgres). The V1 backstop never emits
  `distribute`.
- **C. Event eps against storage, V2: equal.** In 31 sampled V2 and BLNT
  transactions the event's eps and expiration equal the `EmisData` written in
  the same transaction; every sampled eps change had the event; 20 of 20
  current V2 keys equal their last event. V2 eps is at the 10^7 scale the
  reader assumes. Events rebuild the V2 schedule exactly. V1 eps is absent
  from `EmisData` in 24 of 24 sampled keys, though `last_time` decodes.
- **D. Pool claims by reserve-id count** (share of claims / share of amount):

  | | one id | two or more ids | none |
  |---|---|---|---|
  | V1 | 28.1% / 6.8% | 71.9% / 93.2% | 4 claims |
  | V2 | 48.3% / 20.4% | 51.4% / 79.6% | 45 claims |

  Single-reserve claims, the only ones attributable per reserve, carry 7–20%
  of the claimed amount.

### Still open

- **V1 eps scale.** V1 keeps eps outside `EmisData`, and dividing V1 event
  eps by 10^7 gives implausible rates, so the scale differs by version.
- **V1 backstop.** Its WASM `62f61b32…` is audited; its `claim` amount is BLND claimed, not LP (checked against the
  same transaction's BLND transfer), and nothing served sums claim amounts.
- **The +1.** Why 553 claims exceed their same-transaction deposits by
  exactly 1. Likely each pool's floor of one LP total, which would make all
  553 multi-pool claims; not checked.
- **Unprovable from events:** the per-pool BLND of a backstop claim (only the
  total transfer is observable; a per-pool figure is a pro-rata derivation),
  and the per-reserve amount of a multi-reserve pool claim.
