---
title: Pyth on Stellar consumer store WASM-history audit
last_verified: 2026-11-29
status: ratified — one WASM hash, one price_pushed shape
source: pyth-onchain
backfill_safe: true
---

# Pyth on Stellar consumer store WASM audit

Audit log for the `pyth-onchain` source's `BackfillPerWASM` policy. See `README.md` for the
procedure.

## Contracts under audit

| role | mainnet contract |
| --- | --- |
| Pyth Lazer consumer store | `CASCOPETQOWD345ZXVCIM5MCH5KOX4COKTZQIRGMISR5DHCV5SW5SLMQ` |

Pinned in code (`pyth_onchain.MainnetContracts`); no config key.

## WASM timeline

From `stellar.contract_instance_changes` (r1 lake, 2026-11-29):

| WASM hash | from ledger | how |
| --- | --- | --- |
| `54eabcc15174841d9174bd995463690f906d53a4a148c6b9090dd99803693a44` | 65,527,036 | deploy |

## Decoder review

The decoder writes only `price_pushed`: topics `[Symbol("price_pushed")]`, body map
`{prices: Vec<(u32, u64, u32, u64, bool)>}` with `prices` read by field name and each tuple
required to have exactly five fields. The contract's `contractspecv0` (fetched from mainnet with
`stellar contract info interface`; committed verbatim with its provenance as
`internal/sources/pyth_onchain/testdata/contractspecv0-54eabcc1…3a44.json`) declares
`PricePushed { prices: Vec<(u32, u64, u32, u64, bool)> }` and documents it as "Stored members in order: (feed id, value, exponent, unix timestamp, sample
admitted)". `DatedPrice { exp: u32, unix_timestamp: u64, value: u64 }` confirms the exponent is an
unsigned decimal count. `PriceDefinition` has both `PythLazer(u32)` and `PythLazerEma(u32)`, and the
member tuple does not say which, so the decoder takes the variant from the `push_pyth_lazer(pusher,
definitions, message)` call args and refuses an event it cannot attribute.

The spec declares ten more events (`entry_configured`, `alias_bound`, `alias_removed`,
`definition_removed`, `push_skipped`, `freeze_set`, `role_set`, `twap_configured`, `twap_reset`,
`twap_sampled`); the decoder matches and counts them and writes nothing.

`decode_test.go` decodes the contract's first 12 events and 6 `price_pushed` events from
2026-11-29 (`test/fixtures/pyth_onchain/54eabcc1…3a44/events.json`). Every observed member has
exponent 8 and `sample admitted = false`.
