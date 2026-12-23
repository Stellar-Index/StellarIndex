# Redstone connector

Ingests on-chain oracle updates from
[RedStone](https://app.redstone.finance) — one Soroban Adapter
contract owns price storage for every feed; thin per-feed proxies
delegate reads to the Adapter.

## What this ingests

RedStone publishes a single `("REDSTONE",)` event each time the
relayer pushes a batch update. Topic-0 is `Symbol("REDSTONE")`;
the body carries the new prices for every feed in that batch.

| Field | Where it appears | Decoded as |
| --- | --- | --- |
| `updater` | Body Map | `Address` (relayer identity, ignored for VWAP — kept for audit) |
| `updated_feeds` | Body Map → `Vec<PriceData>` | One row per feed updated this batch |
| `price` (per feed) | `PriceData.price` | `U256` at fixed `DECIMALS = 8` |
| `package_timestamp` / `write_timestamp` | `PriceData` | `u64` Unix **milliseconds** (decoded via `time.UnixMilli`) |
| **`feed_ids`** | **InvokeContract op args** (NOT the event body) | `Vec<String>` — see Q1 below |

The decoder emits one `canonical.OracleUpdate` per `(feed_id, price)`
pair in the batch, with synthetic `op_index` values spaced by 1024
so each feed in a batch keeps a unique identity in the
`oracle_updates` table.

Mainnet address (verified on-chain):

| Contract | Address |
| --- | --- |
| Adapter | `CA526Y2NQWGWVVQ7RFFPGAZMU66PSYJ3UC2MTVAV4ZU7OM5BOPHDXUSG` |

19 thin per-feed proxy contracts exist but are not subscribed to
— they emit no events and only serve `price()` reads. Confirmed
2026-04-23 via stellar.expert's contract API.

## Quirks

### Q1 — `feed_ids` aren't in the event body

The relayer calls
`adapter.write_prices(updater, feed_ids: Vec<String>, payload)`
on-chain. The contract emits its event WITHOUT the `feed_ids`
list — the body has prices + timestamps but no asset
identifiers. The decoder reads `feed_ids` from
`events.Event.OpArgs` (populated by `internal/dispatcher` from
the InvokeContract op envelope) and zips one-to-one against
`updated_feeds`.

**A shorter `updated_feeds` is resolved, not skipped.** When the
adapter's freshness verifier rejects a feed, the entry drops from
`updated_feeds` without dropping from `feed_ids`, breaking the
positional zip. `resolveFeedAttribution` (decode.go) resolves the
accepted subset in preference order: (1) an exact match against the
operation's changed contract-data write keys (`subsetFromStateWrites`),
then (2) a payload-median fallback (`attributeSubset`) for events
whose reader did not plumb state-write keys. `ErrFeedIDCountMismatch`
fires — and the whole event is skipped — only when BOTH resolution
layers fail to produce a unique attribution. Equal-arity zips get an
additional corroboration check against the state writes
(`ErrStateWriteFeedMismatch`), falling back the same way on a
mismatch. Logged + counted under
`stellarindex_source_decode_errors_total{source="redstone"}`.

### Q2 — Event body is wrapped in `ScVal::Bytes`

The Rust adapter does
`self.to_xdr(env).to_val()`, which produces an `ScVal::Bytes`
holding XDR-serialised body bytes — NOT the `ScVal::Map` you'd
expect a structured event body to be. The decoder type-tests +
unwraps the inner XDR before destructuring into the Map shape.
Confirmed against real mainnet event
`349bd590c679a9d69ac0ff3eb49a673f95cf9d77016fc3d019eb654c772c7a8b`
in the regression fixture.

### Q3 — Feed-ID modelling: the feed registry (ADR-0028, #53)

Every feed publishes at `DECIMALS = 8`, so price-scale handling
is uniform. The asset modelling is an explicit registry.

`feeds.go` holds `feedRegistry` — all 35 mainnet feeds keyed on the
**exact** on-chain `feed_id()` string, each mapped to a canonical
`(base, quote)` pair (19 captured on-chain 2026-05-22 + 11 from
the 2026-07-24 relayer expansion at ledger 63624934, + `USDT0`
(2026-08-31, #439) and `earnUSDC_FUNDAMENTAL` (2026-09-08) and later `/USD` siblings since
— see `docs/protocols/redstone.md` for the per-feed evidence). The
feed_ids are NOT always the display name —
`EUROC` is `EUROC/EUR`, `BENJI` is `BENJI_ETHEREUM_FUNDAMENTAL`,
the SolvBTC variants carry `_FUNDAMENTAL` suffixes.

Pre-ecc289c6b the decoder matched `canonical.IsKnownCrypto(feedID)`.
Because the EUROC feed_id is `EUROC/EUR` — not the allow-list
entry `EUROC` — **EUROC silently never decoded**, and all 11
RWA / tokenized-BTC feeds were dropped. The registry fixes both.

RWA feeds (BENJI, GILTS, TESOURO, CETES, KTB, USTRY, SPXU, iBENJI,
USDY, USST, XAUm, deJAAA, deJTRSY)
decode as the `canonical.AssetRWA` variant (ADR-0028) — deliberately
NOT `crypto`, so a tokenized T-bill never lands in a crypto-scoped
surface. They remain `ClassOracle` / `IncludeInVWAP=false`, so a
NAV-quoted RWA reference never feeds market VWAP. A feed_id outside
the registry is RECORDED verbatim as a `raw:<feed_id>` row at its own
vector slot (oracle capture-totality, PR-2) and counted
on `stellarindex_source_unknown_symbols_total{source="redstone"}`
(each new stream tickets once as `stellarindex_oracle_stream_unmapped`) — the 2026-07-24 relayer
expansion hit exactly this path (then a per-entry SKIP, plus
`ErrEmptyUpdates` for all-new batches) for ~5,600 events until the
registry caught up.

The one feed_id that still cannot be recorded is one the `raw:`
validator itself refuses — empty, > 64 bytes, or a byte outside
printable ASCII `0x21-0x7E`. RedStone feed_ids are `ScString`
(arbitrary bytes, unbounded length), unlike the `ScSymbol` symbols
Reflector/Band publish, so that is reachable here. Such a slot is
dropped ALONE — counted on
`stellarindex_source_unrepresentable_symbols_total{source="redstone"}`
with a WARN naming the slot — and every sibling feed in the same
`write_prices` batch still lands. Refusing the whole event instead
(the pre-#291 behaviour) took every feed dark on one bad feed_id.

### Q4 — Quote asset is per-feed (ADR-0028)

RedStone publishes USD-denominated **market** prices unless the
feed_id carries an explicit `/<QUOTE>` suffix (`EUROC/EUR`; the
2026-07-24 `/USD` suffixes restate the default). The `feedRegistry`
carries the quote per feed; the decoder stamps `OracleUpdate.Quote`
from it. Pre-#53 the decoder hardcoded USD for every feed,
mislabelling EUROC. Note the bare `EUROC` feed (2026-07-24) IS
USD-quoted (~1.14 ≈ EUR/USD) — a separate series from `EUROC/EUR`
(~1.00).

A bare `_FUNDAMENTAL` feed is the other exception: it publishes NAV
in the token's **reserve asset**, so `SolvBTC_FUNDAMENTAL` is quoted
`crypto:BTC` (1.00295305 BTC per SolvBTC) and
`SolvBTC.BBN_FUNDAMENTAL` `crypto:SolvBTC` (1.00000000). Both read
`fiat:USD` until 2026-08-29 — D8, which put "$1.00" on the public
`/v1/oracle/streams` row for a token its own
`SolvBTC_FUNDAMENTAL/USD` sibling priced at `$78,313.02974310`. The
`_FUNDAMENTAL` feeds whose reserve genuinely is dollars (`BENJI`,
`iBENJI`, `USST`) keep `fiat:USD`, each attested with
evidence in `decode_test.go`;
`TestFeedRegistry_NAVFeedsQuoteTheirReserveAsset` fails CI for any
new bare `_FUNDAMENTAL` feed given a fiat quote without it. See
`docs/protocols/redstone.md` §NAV feeds and ADR-0028 §Decision.

### Q5 — Update cadence: 0.2% deviation OR 24h heartbeat

A feed may go quiet for up to 24 hours if the underlying price
hasn't moved more than 0.2% in either direction. The decoder
publishes
`DefaultResolutionSeconds = 24 * 60 * 60` as the
`stellarindex_oracle_resolution_seconds` gauge so the
`oracle-stale` alert (whose RedStone budget is the 26 h heartbeat, via
`obs.DeclareOracleHeartbeat`) has the
correct threshold for a quiet feed.

### Q6 — `i128` everywhere — but the price is `U256`

Most amount fields across our Soroban event surface are `i128`.
RedStone's price is `U256`. We use `*big.Int` regardless via
`internal/scval` decoding, so the canonical wire form
(`canonical.Amount` → `NUMERIC` in Postgres) handles both
without truncation.

## Files

| File | Role |
| --- | --- |
| [`events.go`](events.go) | Topic / function-name constants, error sentinels |
| [`decode.go`](decode.go) | Pure decode-from-event → `[]canonical.OracleUpdate`; OpArgs zip, state-write corroboration |
| [`feeds.go`](feeds.go) | `feedRegistry`: `feed_id` → canonical `(base, quote)` pair, inverse-orientation flag |
| [`payload.go`](payload.go) | Signed-payload parser; attributes subset-filtered batches by per-feed signer medians |
| [`consumer.go`](consumer.go) | `UpdateEvent`, the `consumer.Event` the decoder emits |
| [`dispatcher_adapter.go`](dispatcher_adapter.go) | `Decoder`: contract-ID + topic match, state-write contract declaration |
| `*_test.go` | Unit, fuzz, fixture-regression and README/doc parity tests |

## Operational notes

- **Class**: Oracle (per `external.Registry`) — `IncludeInVWAP=false`
  by default. Visible on `/v1/sources` for transparency, excluded
  from VWAP because RedStone publishes already-aggregated
  derived prices with its own governance and methodology.
- **Backfill**: supported. The Adapter's events are durable
  Soroban events so backfill from a galexie archive works the
  same way live ingest does (subject to the OpArgs availability
  noted under Q1 — `events.Event.OpArgs` is populated for
  backfill ledgers via `internal/dispatcher` PR 166).
- **Decode-error budget**: `ErrFeedIDCountMismatch` should be
  rare. A sustained increase in
  `stellarindex_source_decode_errors_total{source="redstone"}`
  warrants checking the Adapter's freshness verifier behaviour
  — possibly a contract upgrade widening rejection criteria.

## Verdict

Adopting RedStone gives us a second oracle alongside Reflector at
near-zero ongoing cost — one event subscription, one
`(feed_id, price)` zip per batch, fail-closed on mismatch. The
allow-list discipline keeps non-market feeds out until they have
proper asset modelling.

## References

- Adapter source: <https://github.com/redstone-finance/redstone-public-contracts>
  (path: `packages/stellar-connector/deployments/stellarMultiFeed/contracts/redstone-adapter/src/event.rs`)
- ADR-0014 — crypto-ticker representation
- Related sources: [`reflector`](../reflector/README.md) (the other
  Soroban-native oracle on pubnet)
