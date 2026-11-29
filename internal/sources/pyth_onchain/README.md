# Pyth prices stored on Stellar by one consumer

Ingests the Pyth Lazer prices that one consumer contract stores on Stellar mainnet. The contract
is a generic multi-provider price store; its operator is not identified. This is not Pyth's feed
catalogue: it is whatever this consumer chose to push. See `docs/protocols/pyth-onchain.md`.

## What this ingests

`push_pyth_lazer(pusher, definitions, message)` verifies a signed Pyth update through Pyth's
verifier contract and stores each member, then emits `price_pushed`:

| Field | Where | Decoded as |
| --- | --- | --- |
| feed id | `prices[i].0`, `u32` | Pyth Lazer feed id; `feeds.go` maps it to a pair |
| value | `prices[i].1`, `u64` | Price integer |
| exponent | `prices[i].2`, `u32` | Decimals: price = value × 10^-exponent |
| unix timestamp | `prices[i].3`, `u64` seconds | Observation time, clamped to ledger close |
| sample admitted | `prices[i].4`, `bool` | Not stored; a TWAP-sampling flag, not a validity flag |

The field names are the contract spec's own (`contractspecv0` doc on `PricePushed`: "Stored members
in order: (feed id, value, exponent, unix timestamp, sample admitted)"). One event carries several
feeds, so `op_index` is `(operation_index × 64 + event_index) × 1024 + member position`. A zero value,
an exponent over 38 or a price over `OracleUpdate`'s bound fails the whole event as a decode error.
Only events inside a successful call are written.

The other ten spec events (`entry_configured`, `alias_bound`, `alias_removed`, `definition_removed`,
`push_skipped`, `freeze_set`, `role_set`, `twap_configured`, `twap_reset`, `twap_sampled`) are
matched, counted in `stellarindex_source_unpersisted_events_total{source="pyth-onchain"}` and not
stored. Aliases are the consumer's own names ("XLM/USD", "TWAP_XLM/USD"); identity never comes
from them.

| Contract | Address |
| --- | --- |
| Consumer store (mainnet) | `CASCOPETQOWD345ZXVCIM5MCH5KOX4COKTZQIRGMISR5DHCV5SW5SLMQ` |

Created at ledger 65527036 (the source's genesis); first event ledger 65527042; first `price_pushed`
ledger 65527662.

## Spot or EMA

A member carries a bare feed id, but the contract keys entries by `PythLazer(id)` (spot) or
`PythLazerEma(id)` (EMA). The decoder reads the push call's `definitions` argument (`events.Event.OpArgs`,
present on the dispatcher, lake and `soroban_events` paths for a top-level call into this contract):
spot members get the feed's pair, EMA members `raw:pyth-lazer-ema:<id>`. A push without call args, a
member not among the definitions, an id pushed as both variants when some member was skipped, or a
repeated (id, variant) fails the whole event as a decode error.

## Unregistered feeds

A feed id missing from `feeds.go` lands as `raw:pyth-lazer:<id>` quoted in
`raw:pyth-lazer:unknown-quote` (a third of Pyth Lazer feeds are not USD-quoted) and bumps
`stellarindex_source_unknown_symbols_total{source="pyth-onchain"}`. Add the entry and replay to
promote it.

## Sources

- https://pyth.dourolabs.app/v1/symbols (feed ids 7 = `Crypto.USDC/USD`, 23 = `Crypto.XLM/USD`, exponent −8)
- https://docs.pyth.network/price-feeds/pro/integrate-as-consumer/stellar
