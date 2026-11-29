# Blend (Soroban lending protocol)

This package decodes events from [Blend Capital's Soroban lending
protocol](https://github.com/blend-capital/blend-contracts-v2).
See the protocol verification page:
[`docs/protocols/blend.md`](../../../docs/protocols/blend.md).

## What this is (and isn't)

Blend is **not a spot trading venue** — there's no AMM-style swap
inside Blend itself. We index Blend for:

| Signal | Why we care |
| --- | --- |
| **Liquidation auctions** (`new_auction`, `fill_auction`, `delete_auction`) | Directional price signals during stress. Auction fills expose the actual market-clearing price for collateral being liquidated, which is a *stressed* price (below fair value by design) but a real trade signal. |
| **Money-market events** (supply / withdraw / borrow / repay / flash_loan) | Supply-side metrics: total deposited / borrowed per asset per pool. Feeds the asset-detail surface (Freighter V2). |
| **Credit-risk events** (bad_debt, defaulted_debt) | Protocol-health signals; useful for downstream consumers. |
| **Admin / status** (set_admin, update_pool, set_status, set_reserve) | Operational state for degraded-source detection. |

We **do not** emit Blend events as `canonical.Trade` rows — Blend's
outputs are auctions and position changes, not spot trades. The
indexer's sink routes Blend events to per-protocol Blend storage
(auctions table, positions table, admin events) rather than the
unified trades hypertable.

## Scope of this package

The auction-event surface — the primary directional price signal:

- `new_auction` — auction announcement
- `fill_auction` — partial / full fill by an external filler
- `delete_auction` — auction admin-removed before completion

### Shipped

- ✅ Auction-event surface (this package).
- ✅ `blend_auctions` storage table + writer
  (`migrations/0009_create_blend_auctions.up.sql` plus the
  inserter in `internal/storage/timescale/`).
- ✅ Dispatcher + registry wiring (`internal/sources/external/
  registry.go` flips `blend.BackfillSafe = true` post-audit;
  the dispatcher routes Blend events through the auction
  decoder).
- ✅ WASM audit for the Pool Factory + deployed pools (Task #53,
  evidence at [`docs/operations/wasm-audits/blend.md`](../../../docs/operations/wasm-audits/blend.md);
  11 contracts, 3 unique WASMs, no mid-life upgrades observed).
- ✅ Money-market / credit-risk / admin / factory event surface
  (Task #25, per the every-event principle). Adds the 18 topics
  the auction-era decoder dropped: supply, withdraw,
  supply_collateral, withdraw_collateral, borrow, repay,
  flash_loan, gulp, claim, bad_debt, defaulted_debt,
  reserve_emission_update, gulp_emissions, set_admin,
  update_pool, queue_set_reserve, cancel_set_reserve,
  set_reserve, set_status, deploy. Storage in three per-purpose
  hypertables: `blend_positions` (the 7 position-changing
  events), `blend_emissions` (gulp / claim / emissions /
  bad_debt / defaulted_debt), `blend_admin` (admin / config /
  pool-factory). Migration `0045_create_blend_money_market`.

### Still deferred

- ~~Historical replay over `[Blend genesis, present)`~~ — done via
  `projector-replay -source blend -from 51499546`; the daily ADR-0033
  pass reports `blend` `complete=true`, substrate verified over
  [51,499,546, 64,688,438] (r1, 2026-09-30).
- Reflector cross-validation — monitor Blend's oracle price
  consumption via Reflector to cross-validate that our aggregated
  prices are consistent with what the protocol is using. Out of
  scope until a consumer needs the cross-check signal.

## Mainnet contracts

Verified on-chain 2026-04-22:

| Role | Contract |
| --- | --- |
| Pool Factory V2 | `CDSYOAVXFY7SM5S64IZPPPYB4GVGGLMQVFREPSQQEZVIWXX5R23G4QSU` |
| Backstop V2 | `CAQQR5SWBXKIGZKPBZDH3KM5GQ5GUTPKB7JAFCINLZBC5WXPJKRG3IM7` |
| Pool Factory v2.1 | `CACUXRNBUFV7BFPKUDLVJFQI6H7EHHNSJPOFJSCWJCYUUYMORM6C63AL` |
| Backstop v2.1 | `CCS4AZ5ORM6VLLPJTJUFRNXWBMHOO3L5WHHRPL2ZMILE35ZDMQFHOQMJ` |

v2.1 is the audited V2 factory, backstop and pool WASMs redeployed with their own backstop. A pool's backstop is
the one its factory fixed at creation (`PoolMeta`), so V2-factory pools keep Backstop V2 and v2.1 pools decode as V2
pools behind Backstop v2.1 (`docs/protocols/blend.md` "Blend v2.1").

Pool contracts are deployed by the Pool Factory at runtime (via
`deploy()` events). Per-pool enumeration happens via the Pool
Factory's `deploy` event timeline; we don't hard-code the pool list.

## Auction-event wire formats

Verified 2026-04-22 against `pool/src/events.rs` in
blend-contracts-v2 commit `c19abee5b9be4f49e0cda9057e87d343e5dcc095`.

### `new_auction`

```text
topics: [Symbol("new_auction"), u32(auction_type), Address(user)]
body:   (percent: u32, auction_data: AuctionData)
```

### `fill_auction`

```text
topics: [Symbol("fill_auction"), u32(auction_type), Address(user)]
body:   (filler: Address, fill_percent: i128, filled_auction_data: AuctionData)
```

### `delete_auction`

```text
topics: [Symbol("delete_auction"), u32(auction_type), Address(user)]
body:   ()
```

### `AuctionData` shape

`pool/src/auctions/auction.rs::AuctionData` is a `#[contracttype]`
struct with named fields, so soroban-sdk emits it as `ScvMap` with
sorted-by-symbol keys:

```text
{
  "bid":   Map<Address, i128>,  // assets the filler spends
  "block": u32,                 // auction-start block
  "lot":   Map<Address, i128>,  // assets the filler receives
}
```

Decoder extracts by name, not position — resilient to field
reordering (per `docs/architecture/ingest-pipeline.md#contract-schema-evolution`).

### Auction types

`pool/src/auctions/auction.rs` defines three discriminants:

| `auction_type` | Name | Bid asset | Lot asset |
| --- | --- | --- | --- |
| `0` | UserLiquidation | dTokens | bTokens |
| `1` | BadDebt | dTokens | Underlying (backstop) |
| `2` | Interest | Underlying (backstop) | Underlying |

Decoder rejects values outside this set with `ErrUnknownAuctionType`
— a contract upgrade introducing a new auction type surfaces as a
fail-loud audit signal rather than silently routing to the wrong
handler.

## i128 handling

Every amount in Blend events is `i128`. We honor the i128-never-
truncates invariant (AGENTS.md): amounts surface as `*big.Int`
inside `AuctionData.Bid[i].Amount` / `Lot[i].Amount` and as
`*big.Int` for `FillAuctionEvent.FillPercent`.

## Testing

Unit tests in `decode_test.go` cover:

- `classify()` — every auction-event topic + non-Blend topic
- `decodeNewAuction` happy path + unknown-auction-type rejection
- `decodeFillAuction` happy path
- `decodeDeleteAuction` happy path (empty body)
- `Decoder.Matches` — only auction events match (money-market /
  factory events explicitly excluded)
- `Decoder.Name()` + per-event `EventKind()` / `Source()`

Money-market, emission and admin bodies are positional tuples; their
field order is pinned by synthetic distinct-value tests in
`decode_money_market_test.go` (all position kinds, claim, emission
update, update_pool). Real-lake goldens exist only for the V1 events
in `v1_pool_factory_test.go`; a captured V2 payload per event replaces
the synthetic frame when one is available.

## Failure modes

The decoder is fail-loud per event:

1. **Topic-arity drift** — auction events all use 3 topics; missing
   or extra topics return `ErrMalformedPayload`.
2. **Body-shape drift** — `new_auction` / `fill_auction` bodies are
   tuples (Vec); `delete_auction` is `()`. A shape change errors.
3. **AuctionData field rename** — `bid` / `lot` / `block` are
   looked up by name; a rename returns `auction_data missing "bid"`.
4. **Unknown auction_type** — surfaces `ErrUnknownAuctionType`,
   prompting an audit rather than a silent skip.
5. **i128 type drift** — `scval.AsAmountFromI128` is strict; any
   type-tag change errors out.

## V1 pool-factory (`CCZD6ESM…`) 3-topic gap — HANDLED (ROADMAP #89, 2026-07-10)

A read-only ClickHouse-lake topic census scoped to the 27 gated pools
+ 2 factories found **778 real events across 3 topics** that
`classifyAny` (decode_money_market.go) did not classify — the same
bug CLASS the 2026-07-09 `blend_backstop` V1/V2 audit found in that
sibling package. Real-lake-bytes shapes (cited ledgers) confirmed and
decoded:

| Topic | Count | Emitting pools (sampled) | Real shape (ledger cited) | Lands in |
| --- | ---: | --- | --- | --- |
| `update_emissions` | 543 | e.g. `CDVQVKOY…` | 1 topic `(sym,)`; body is a **bare `i128`** (ledger 51,524,668: `447798000000`) — NOT V2's `reserve_emission_update` structured `{res_token_id, emissions_per_sec, expiration}` map. A pool-wide emissions total, a different concept from V2's per-reserve update. | `blend_emissions`, `event_kind='update_emissions'` |
| `new_liquidation_auction` | 234 | e.g. `CDVQVKOY…` | 2 topics `(sym, user: Address)` — **no `auction_type` topic**, unlike V2 `new_auction`'s 3-topic `(sym, u32, Address)`. Body (ledger 51,611,821) is `Map{bid: Map<Address,i128>, block: u32, lot: Map<Address,i128>}` — **the SAME shape** `decodeAuctionData` already parses for V2 (bid/lot ARE `Map<Address,i128>` on both, per `auction_data.go`); the actual differences are the missing `auction_type` topic and no `percent` field. | `blend_admin`, `event_kind='new_liquidation_auction'`, `target`=user, `attributes`={bid,lot,block} |
| `delete_liquidation_auction` | 1 | `CBP7NO6F…` | 2 topics `(sym, user: Address)` (ledger 54,890,906) — body is `ScvVoid`, not V2's bare `()`/no-body `delete_auction`. Body is not parsed (same convention as V2's `decodeDeleteAuction`). | `blend_admin`, `event_kind='delete_liquidation_auction'`, `target`=user |

**Why `blend_admin`, not `blend_auctions`, for the two liquidation-auction
kinds:** `blend_auctions.auction_type` is `NOT NULL` with a `CHECK
BETWEEN 0 AND 2` against V2's `UserLiquidation`/`BadDebt`/`Interest`
taxonomy. The V1 body carries no `auction_type` topic to classify
against that set, and synthesizing one (e.g. guessing
`UserLiquidation` from the topic name) would attach unverified
provenance to a table whose entire purpose is verified per-protocol
data. `blend_admin` already models heterogeneous per-kind extras via
its `attributes` jsonb column (`queue_set_reserve`'s `ReserveConfig`
does the same), so `bid`/`lot`/`block` ride there instead — no new
columns, `event_kind` CHECK-constraint-only change (migration 0097).

Decoders: `decodeUpdateEmissions` / `decodeNewLiquidationAuctionV1` /
`decodeDeleteLiquidationAuctionV1` in `decode_money_market.go`.
`decodeNewLiquidationAuctionV1` reuses `decodeAuctionData` (the same
helper V2's `new_auction`/`fill_auction` use) since the `AuctionData`
Map shape is identical. Real-lake-bytes golden tests:
`v1_pool_factory_test.go`.

The V1 pools (WASM `baf978f1…`) also emit `new_auction`,
`fill_auction` and `bad_debt` in V1 shapes. `decode_v1_pool.go` decodes
them, and dispatch picks the decoder from the topic shape. They land in
`blend_auctions` and `blend_emissions`, because the auction type is in
the topic. Shapes and evidence:
[wasm-audits/blend.md](../../../docs/operations/wasm-audits/blend.md).
Goldens: `v1_pool_auction_test.go`.

Historical replay from the source genesis (`FactoryGenesisLedger`,
51,499,546 — 369 ledgers before the V1 factory's first deploy at
51,499,915) via `projector-replay -source blend -from 51499546` has
run; the daily ADR-0033 pass reports `blend` `complete=true` with
substrate verified over [51,499,546, 64,688,438] (r1, 2026-09-30).

Full per-topic real-lake counts (all 29 gated contracts, contiguous
with the table above): every OTHER topic this census turned up
(`withdraw_collateral`, `supply_collateral`, `supply`, `withdraw`,
`claim`, `repay`, `borrow`, `reserve_emission_update`, `fill_auction`,
`new_auction`, `flash_loan`, `gulp_emissions`, `queue_set_reserve`,
`set_reserve`, `set_status`, `bad_debt`, `deploy`, `set_admin`,
`defaulted_debt`, `update_pool`, `cancel_set_reserve`, `delete_auction`)
IS handled by `classifyAny` — no other gap found.

## References

- Protocol verification page: [`docs/protocols/blend.md`](../../../docs/protocols/blend.md)
- Schema-evolution stance: [`docs/architecture/ingest-pipeline.md#contract-schema-evolution`](../../../docs/architecture/ingest-pipeline.md#contract-schema-evolution)
- Upstream contracts: <https://github.com/blend-capital/blend-contracts-v2>
- Local source-of-truth checkout: `.discovery-repos/blend-contracts/`
