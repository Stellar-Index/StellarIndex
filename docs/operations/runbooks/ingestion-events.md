---
title: Runbook — ingestion-events
last_verified: 2026-10-06
status: living
severity: P3
---

# Runbook — ingestion-events alerts

Ingestion event-quality alerts: orphan events, oracle streams and symbols, uncorroborated calls. Rules: `configs/prometheus/rules.r1/ingestion.yml` (group `stellarindex.ingestion`; twin `deploy/monitoring/rules/ingestion.yml`); the oracle stream alerts are in `pricing-coverage.yml` (group `stellarindex.oracle_streams`) in the same two trees. Indexer metrics port on r1 is `:9464` (`:9100` is node_exporter).

## At a glance

- [`stellarindex_ingestion_orphan_events`](#stellarindex_ingestion_orphan_events)
- [`stellarindex_oracle_stream_unmapped`](#stellarindex_oracle_stream_unmapped)
- [`stellarindex_oracle_stream_new_mapped`](#stellarindex_oracle_stream_new_mapped)
- [`stellarindex_oracle_stream_registry_stale`](#stellarindex_oracle_stream_registry_stale)
- [`stellarindex_ingestion_oracle_unrepresentable_symbols`](#stellarindex_ingestion_oracle_unrepresentable_symbols)
- [`stellarindex_ingestion_uncorroborated_calls`](#stellarindex_ingestion_uncorroborated_calls)

## stellarindex_ingestion_orphan_events

P3 ticket (`for: 15m`), MTTR hours-to-days. Symptom: `sum by (source) (rate(stellarindex_source_orphan_events_total[10m])) > 10/60` sustained 15 min; the label names the source. Individual swap / oracle updates are being lost; not urgent unless the rate reaches double-digit events/sec.

An orphan is, for **soroswap**, a `swap` without its matching `sync` (or vice versa) by `(ledger, tx_hash, op_index)`; for **phoenix**, an incomplete N-of-8 field set that aged past `defaultOrphanMaxAge` (5 min). aquarius and reflector cannot orphan. Swap and sync arrive adjacent in the in-order per-ledger stream, so an orphan means a decoder rejected one half or the contract's event shape shifted, not transport reordering.

Check:

```sh
# Which source is orphaning?
ssh root@136.243.90.96 'curl -s localhost:9464/metrics | grep stellarindex_source_orphan_events_total'

# Orphans are logged at debug level with the group key.
ssh root@136.243.90.96 "journalctl -u stellarindex-indexer -n 1000 --no-pager" \
  | grep -E "orphan|evicted" | tail -20

# Compare over the same window:
#   rate(stellarindex_source_events_total[10m])
#   rate(stellarindex_source_decode_errors_total[10m])
#   rate(stellarindex_source_orphan_events_total[10m])
```

Likely causes:

- Orphan rate rising, event rate flat: a decoder rejects one half of the pair (check decode_errors) or the contract upgraded in place.
- Both rising: a volume spike that falls outside the buffer window (phoenix's 8-event emission can span transactions; `defaultOrphanMaxAge` may be too short).

Fix (no live fix; do not restart or roll back on orphans alone):

1. Sample orphan group keys from the logs and look the tx up on a public RPC (r1 runs none; see [r1-deployment-state.md](../r1-deployment-state.md)); a NOT_FOUND means it left the retention window:

   ```sh
   curl -X POST https://mainnet.sorobanrpc.com \
     -H 'Content-Type: application/json' \
     -d '{"jsonrpc":"2.0","id":1,"method":"getTransaction","params":{"hash":"<tx>"}}'
   ```

2. Check the contract's event stream (stellar.expert or `getEvents`). A changed event shape shows as phoenix decode_errors AND soroswap orphans together.

Escalate: > 100/s sustained (treat as `source-stopped`), or orphan rate equal to event rate (correlation broken; revert the latest source-package change).

## stellarindex_oracle_stream_unmapped

Ticket, one per source, MTTR one business day. The aggregator's oracle stream registry job (`internal/aggregate/oraclestreams`, every 5 min) found a stream (source, contract, asset, quote) that `oracle_updates` never held before, and its asset or quote is a `raw:<symbol>` id: an oracle prices something we cannot name yet. Nothing is lost (the decoders write every slot, `raw:` included), but nothing prices the asset either, and the owner's rule is that anything an oracle prices we price too. The raw row is record-layer only (not a pair leg, not a VWAP input).

Symptom: `max by (source) (stellarindex_oracle_unmapped_streams) > 0`. The value is the number of the source's unacknowledged unmapped streams, so a provider adding 11 feeds is one ticket reading 11. It stays open until every one is acknowledged, survives restarts (the gauge is re-read from `oracle_stream_registry` each run, and `keep_firing_for: 15m` bridges the gap before the new process's first run) and never lapses on its own; after the acknowledge it resolves within about 20 min. When the registry is first seeded (empty table), streams first seen more than 6 h earlier are pre-acknowledged; newer ones are reported as new.

Issuer NAV series (`spiko`, `etherfuse`: `raw:<symbol>` in the currency an `internal/rwa` issuer NAV binding names) are not oracle streams: the job never registers one and deletes any it finds, so they never reach this alert. A `raw:` row from those sources that no binding names is still reported.

Mainnet only today: the test networks do not run the aggregator, so there this registry and its alerts are silent, and since the old per-decode `stellarindex_ingestion_oracle_unknown_symbols` rule is removed, an unmapped symbol on a test network shows only on `stellarindex_source_unknown_symbols_total`.

Do not drop, truncate or re-create `oracle_stream_registry` to clear a ticket: the next run re-seeds it, pre-acknowledges every stream older than 6 h and so silently closes every open ticket, including real ones. A co-firing decode-error alert is a different cause: [decode-errors](ingestion.md#stellarindex_ingestion_decode_error).

Steps, in order. Acknowledge last: mapping creates a new, mapped registry row and leaves the raw one in place as history.

1. Find the symbol. The aggregator logs each first sighting with every key field:

   ```sh
   journalctl -u stellarindex-aggregator --since -2d --no-pager \
     | grep 'oracle stream first seen' | grep 'mapped=false'
   ```

   The registry is authoritative:

   ```sql
   SELECT source, contract_id, asset, quote, first_seen_ledger, first_seen_ts, last_seen_ts
     FROM oracle_stream_registry
    WHERE NOT mapped AND acknowledged_at IS NULL
    ORDER BY source, first_seen_ts;
   ```

   `contract_id` is `''` for an off-chain source. Size the gap (rows to re-derive) from the stream's own rows:

   ```sql
   SELECT count(*), min(ledger), max(ledger)
     FROM oracle_updates
    WHERE source = '<source>' AND asset = '<asset>' AND quote = '<quote>'
      AND ts >= '<first_seen_ts>'::timestamptz - interval '1 hour';
   ```

2. Identify the asset from the provider's public feed list, never from the ticker alone: a scam token can claim any code, and one ticker can name two instruments (RedStone's `SPXU` is an ETF, not our SPXU token). RedStone: its feed-id list and [redstone.md](../../protocols/redstone.md). Reflector: the contract's `assets()` (symbols are `ScSymbol` tickers). Band: its symbol list. Chainlink: the feed id in [data.chain.link](https://data.chain.link) (the hex is the feed id). RedStone feed_ids are `ScString` and may carry suffixes (`_FUNDAMENTAL`, `/USD`) kept verbatim. Pick the variant: fiat (ADR-0010), crypto (ADR-0014), RWA (ADR-0028). Many different symbols on one event means a schema change: a decoder regression.

3. Map it in the registry file for its source, then ship the indexer:

   | Source | File |
   | --- | --- |
   | `reflector*`, `band` | `internal/canonical/asset_fiat.go` / `asset_crypto.go` / `asset_rwa.go` (read by `canonical.MapOracleSymbol`), with a one-line ADR amendment |
   | `redstone` | the feed_id map in `internal/sources/redstone/feeds.go` |
   | `chainlink-stellar` | the feed map in `internal/sources/chainlink_stellar/feeds.go` |

   No honest mapping (no Stellar asset, as for `raw:USPC`, or a feed that would share a `(base, quote)` pair because `oracle_updates` has no feed dimension): leave it raw. For RedStone add the exact feed_id with a one-line reason to `keptRawFeeds` in `internal/sources/redstone/feeds.go` ([redstone.md](../../protocols/redstone.md#earnusdc_pps_fundamentalusd-kept-raw)); for any source write the reason on the ticket. Skip to step 5.

4. Re-derive the recorded history so it moves to the mapped identity: the oracle writer's `ON CONFLICT ... DO UPDATE ... WHERE oracle_updates.derive_generation <= EXCLUDED.derive_generation` (`internal/storage/timescale/oracle.go`) lets a re-derive rewrite `raw:X` to `crypto:X` on the same PK. All oracle sources are PROJECTED except `band` (see the [replay decision rule](../../architecture/ingest-pipeline.md#the-replay-decision-rule)). Run bulk forms under `run-heavy-job.sh` on r1:

   ```sh
   # rewind under ~1M ledgers. -config, -source, -from are required; without
   # -write it is a dry run that rewinds nothing and exits 0.
   stellarindex-ops projector-replay \
     -config /etc/stellarindex.toml -source <src> -from <first raw ledger> -write

   # bulk catch-up beyond that; defaults to dry-run, -write persists
   stellarindex-ops projected-rebuild \
     -config /etc/stellarindex.toml -source <src> \
     -from <first raw ledger> -write

   # band only — ContractCall-derived, NOT projected. Dry-run by default.
   stellarindex-ops ch-rebuild \
     -config /etc/stellarindex.toml -from <first> -to <last> \
     -contract-calls -sources band -write
   ```

   `projector-replay` rewinds the LIVE projector (`derive_generation` 0): it will not overwrite a row an earlier re-derive stamped with a positive generation; use `projected-rebuild` then.

   Verify: `increase(stellarindex_source_unknown_symbols_total{source="<src>"}[1h]) == 0`, no `oracle_updates` row of that source still has `asset = '<raw id>'`, and the registry holds a new mapped row for the stream (which raises the informational `stellarindex_oracle_stream_new_mapped`, as expected).

5. Acknowledge the raw stream, as the `stellarindex` role (the DSN in `STELLARINDEX_POSTGRES_DSN`). There is no ops subcommand for this; the statement is the mechanism:

   ```sql
   UPDATE oracle_stream_registry
      SET acknowledged_at = now()
    WHERE source = '<source>' AND contract_id = '<contract_id or empty>'
      AND asset = '<asset>' AND quote = '<quote>'
      AND acknowledged_at IS NULL;
   ```

   It must report `UPDATE 1` per stream. The gauge drops on the job's next run (at most 5 min) and the ticket resolves once every stream of the source is acknowledged.

False positives: a stream that published nothing in the 7 days before the registry was first seeded is not in the seed, so its next publication reads as new. Acknowledge it with step 5 and note it on the ticket.

Blind spot: each run re-reads only 6 h behind its last window (`oracle_updates.ts` is publication time). A stream that appears and stops entirely inside an indexer outage longer than that is never registered; one that keeps publishing is registered on its next row, with a `first_seen_*` later than its true first publication.

## stellarindex_oracle_stream_new_mapped

Informational. An oracle started publishing a stream whose asset and quote we already map: a new contract for a known pair, a new quote, or an allow-listed asset appearing for the first time. Nothing is broken. It lapses 25 h after the sighting; there is nothing to acknowledge (only unmapped rows count towards the ticket).

Check that we serve our own price for it: find the stream in the aggregator's `oracle stream first seen` log line (`mapped=true`), then ask `/v1/price?asset=<asset>&quote=<quote>`. A withheld price or no market is expected for an asset without a Stellar or CEX market; an oracle's number is never served as ours.

## stellarindex_oracle_stream_registry_stale

Ticket. `time() - stellarindex_oracle_stream_registry_last_success_unix > 1200` for 10 min: the registry job has not completed a run in 30 min, so a new oracle stream, mapped or not, goes unreported. A failed run never stamps the gauge, so this covers a failing job and a wedged one.

Check:

```sh
journalctl -u stellarindex-aggregator --since -1h --no-pager | grep 'oracle stream registry'
curl -s localhost:<aggregator metrics port>/metrics | grep oracle_stream_registry_runs_total
```

Likely causes: Postgres unreachable or slow (each run has 2 min; the read is one bounded `oracle_updates` scan), `oracle_stream_registry` missing (migration 0242 not applied: `stellarindex-migrate` status), or the aggregator not running (`oracle stream registry: wired` absent from its startup log). Nothing is lost while it is down: the next good run reads from six hours before the later of its last window and the registry's newest `last_seen_ts`, up to 7 days back.

## stellarindex_ingestion_oracle_unrepresentable_symbols

Ticket. The slot was **dropped with no row**: the symbol/feed_id fails `canonical.NewOracleRawAsset` (empty, > 64 bytes, or a byte outside printable ASCII `0x21-0x7E`). Realistically only RedStone (`ScString` feed_ids). The refusal is per slot, not per event. Unlike an unmapped stream, no `raw:` row exists, so the oracle stream registry never sees it. This path does log, and the WARN line is the only place the identity exists:

```sh
curl -s http://localhost:9464/metrics | grep source_unrepresentable_symbols_total
journalctl -u stellarindex-indexer --since -1d | grep 'unrepresentable feed_id' | tail
```

Fix is steps 2-4 of [the unmapped-stream checklist](#stellarindex_oracle_stream_unmapped) with two differences: the `raw:%` query finds nothing (size the gap from the WARN line's ledger range), and the replay is mandatory since no row exists to promote. If the feed_id is relayer garbage, leave the counter rising and record that decision on the ticket; do not widen `canonical.validateRawSymbol`.

## stellarindex_ingestion_uncorroborated_calls

P3 ticket (`for: 0m`), MTTR 15-60 min. Symptom: `stellarindex_source_uncorroborated_calls_total` moved. An oracle-class `ContractCall` was declared in a transaction's auth tree but never executed, so the dispatcher (`internal/dispatcher/dispatcher.go`, `bumpUncorroborated`) refused it before `Decode`. Either a forged auth entry was rejected, or a legitimate routing shape changed and real calls are being refused. Steady state is zero.

Check:

```sh
# Which source(s) moved, and by how much?
ssh root@136.243.90.96 'curl -s localhost:9464/metrics | grep stellarindex_source_uncorroborated_calls_total'

# The exact tx is in the indexer's logs (statsflush WARN, every 5-minute flush window).
journalctl -u stellarindex-indexer --since -2h | grep "dispatcher: uncorroborated oracle calls"
```

Likely causes:

- One isolated increment on `band` (the only oracle-class source) with no deploy or routing change: a rejected forgery attempt; no data was corrupted.
- A sustained climb after an oracle contract upgrade: the corroboration check now misclassifies real calls (ADR-0035: a WASM upgrade can change the expected shape).

Fix:

1. Pull the WARN-logged tx hashes and inspect each auth tree: attacker-shaped or normal traffic?
2. Forgery: nothing to do; file it in the security log.
3. Routing change: a code fix to the corroboration check, shipped as a dispatcher release.

## Related

- [ingestion.md#stellarindex_ingestion_source_stopped](ingestion.md#stellarindex_ingestion_source_stopped), [ingestion.md#stellarindex_ingestion_decode_error](ingestion.md#stellarindex_ingestion_decode_error), [ingestion.md#stellarindex_ingestion_dispatcher_tx_skips](ingestion.md#stellarindex_ingestion_dispatcher_tx_skips).
- [oracle-stream-rows-unparsed](divergence.md#stellarindex_oracle_stream_rows_unparsed): a stored row whose asset text will not parse on read.
- Code: `internal/sources/soroswap/consumer.go`, `internal/sources/phoenix/consumer.go`, `internal/obs/metrics.go` (`SourceUnknownSymbolsTotal`, `SourceUnrepresentableSymbolsTotal`), `internal/canonical/asset_raw.go`; design `docs/design/oracle-capture-totality-design.md`.
