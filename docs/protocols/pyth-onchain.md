---
title: Pyth on Stellar (one consumer's stored prices) — contract & event verification
last_verified: 2026-11-29
status: current
---

# Pyth on Stellar (one consumer's stored prices) — contract & event verification

> - **Enumeration method:** one consumer store contract pinned by contract ID. It is not a Pyth
>   contract; it verifies signed Pyth Lazer updates through Pyth's verifier and stores them.
> - **Last verified:** 2026-11-29 (source: `internal/sources/pyth_onchain`; WASM audit
>   `docs/operations/wasm-audits/pyth-onchain.md`).
> - **Gate status:** ✅ Gated (ADR-0035): matches only the pinned contract ID and its own
>   `contractspecv0` event topics.
> - **Served:** ❌ held back. The registry sets `RedistributionBarred` because Pyth's
>   redistribution terms for these values are unchecked.

## What it is

A consumer contract on Stellar mainnet, created at ledger 65,527,036 (2026-11-17), that keeps a
multi-provider price store. Its pusher calls `push_pyth_lazer(pusher, definitions, message)`; the
contract passes the signed Pyth Lazer message to Pyth's verifier (`verify_update`) and, in the same
successful transaction, stores each member and emits `price_pushed`. The source name is
`pyth-onchain`.

The operator is not identified. Nothing here names or implies one.

| Contract | Address |
| --- | --- |
| Consumer store | `CASCOPETQOWD345ZXVCIM5MCH5KOX4COKTZQIRGMISR5DHCV5SW5SLMQ` |

## Trust model

- A row is whatever this one consumer pushed and Pyth's verifier accepted in the same successful
  transaction. It is not Pyth's own publication, and Stellar Index does not re-check the signature.
- It is sparse and selection-biased: the consumer chooses which feeds to push and when. About 775
  pushes a day since creation (8,873 by 2026-11-29), all in successful calls.
- It is not Pyth's full catalogue: two feeds today.

## Event decoded

`price_pushed`: topics `[Symbol("price_pushed")]`, body `{prices: Vec<(u32, u64, u32, u64, bool)>}`.
The WASM's `contractspecv0` documents the tuple as "(feed id, value, exponent, unix timestamp,
sample admitted)".

- One `oracle_updates` row per member: price = value × 10^-exponent, stored as the integer with
  `decimals = exponent` (8 for both feeds; the spec types it `u32`, so it is never negative).
- `unix timestamp` is seconds; it is clamped to the ledger close time.
- `sample admitted` is a TWAP-sampling flag and does not gate the stored price; it is not stored.
- A zero value, an exponent over 38 or a price over the `oracle_updates` bound fails the whole
  event as a decode error.
- `op_index` is `(operation_index × 64 + event_index) × 1024 + member position`.
- **Spot versus EMA.** The contract keys entries by a typed definition, `PythLazer(id)` (spot) or
  `PythLazerEma(id)` (EMA), but a member carries only the bare id. The decoder takes the variant from
  the push call's `definitions` argument (`push_pyth_lazer(pusher, definitions, message)`), which the
  dispatcher, the lake and `soroban_events` all carry for a top-level call into this contract. Spot
  members are stored under the feed's pair; EMA members as `raw:pyth-lazer-ema:<id>`, so an EMA never
  joins the spot series and never reaches VWAP, divergence or MEV. What is provable: which variants
  the call named. What is assumed: that stored members keep the definitions' order (the spec says
  "in order"), used only when one id is named as both variants and nothing was skipped. Everything
  else fails the whole event as a decode error: no call args (a push made through another contract),
  a member not among the definitions, an id named as both variants with a member skipped, or a
  repeated (id, variant).
- `entry_configured`, `alias_bound`, `alias_removed`, `definition_removed`, `push_skipped`,
  `freeze_set`, `role_set`, `twap_configured`, `twap_reset` and `twap_sampled` are matched, counted in
  `stellarindex_source_unpersisted_events_total{source="pyth-onchain"}` and not stored. No table
  holds them yet; storing the entry configuration and alias bindings is a follow-up.

## Feeds

Pyth Lazer feed id → pair, from Pyth's public symbols list
(<https://pyth.dourolabs.app/v1/symbols>, checked 2026-11-29):

| Feed id | Pyth symbol | Stored as |
| --- | --- | --- |
| 7 | `Crypto.USDC/USD` (exponent −8) | `crypto:USDC` / `fiat:USD` (never normalised; a depeg stays visible) |
| 23 | `Crypto.XLM/USD` (exponent −8) | `crypto:XLM` / `fiat:USD` |

Identity comes from the feed id only. The consumer's alias names ("XLM/USD", "TWAP_XLM/USD",
"USDC/USD", "TWAP_USDC/USD") are its own labels and are not used. An unregistered feed id lands as
`raw:pyth-lazer:<id>` quoted in `raw:pyth-lazer:unknown-quote` (about a third of Pyth Lazer feeds
are not USD-quoted) and bumps `stellarindex_source_unknown_symbols_total{source="pyth-onchain"}`.

## Aggregator treatment — recorded, not served

Class `Oracle` / `IncludeInVWAP=false`, so it never reaches VWAP or `/v1/price`. With
`RedistributionBarred` set, `/v1/oracle/latest`, `/v1/oracle/streams` and the RWA reference
surfaces drop its rows. It has no `/v1/protocols` entry and is not a divergence reference. The hold
is silent today: `/v1/sources` lists the source with nothing saying its values are withheld, and
`/v1/oracle/latest?source=pyth-onchain` returns an empty list, as for a source with no data. Marking
it needs an API field (follow-up). The registry also sets `ConsumerCopy`: no Blend pool reads this
contract, so its rows are never liquidation-cascade evidence.
Staleness uses a 2-minute resolution (the observed cadence), so `stellarindex_oracle_stale` fires
after 20 minutes without a push for a feed.

## Backfill safety

`BackfillPerWASM`: the one WASM the contract has run (`54eabcc1…3a44`) is audited. A contract
upgrade does not stop live decoding: events keep decoding (or failing as decode errors) until the
daily `wasm-drift` run raises `stellarindex_wasm_drift` (ticket) for the unaudited hash, and
replays over a range with that hash are refused.

A new projected source with no cursor starts at its genesis, the creation ledger 65,527,036, so no
replay is needed on first deploy. Replay only if the cursor was created past it:
`stellarindex-ops projector-replay -config /etc/stellarindex.toml -source pyth-onchain -from 65527036 -write`.

## References

- <https://pyth.dourolabs.app/v1/symbols>
- <https://docs.pyth.network/price-feeds/pro/integrate-as-consumer/stellar>
