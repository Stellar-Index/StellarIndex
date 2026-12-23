---
title: Lake deduplication — operator runbook
last_verified: 2026-12-23
status: runbook
---

# Lake deduplication

Driver: `deploy/clickhouse/lake-dedup-driver.sh` (its header holds the evidence trail).

## Why

The raw lake was ingested twice (partial June 2026 backfill, full 2026-07-16/17
re-backfill); on the five tables below the copies are value-identical except `ingested_at`. ReplacingMergeTree
dedups only on merge, and write-cold partitions (5-9 active parts) never merge.
Un-`FINAL`'d reads over-count 1.3-2x on four tables; dedup frees ~3 TiB
(ClickHouse-reported; ZFS-realized ~2 TiB, measure at execution). Tip partitions
still need dedup-aware reads.

## Run

One table at a time, biggest reclaim first:

```sh
/usr/local/sbin/run-heavy-job.sh lake-dedup-transactions-plan env DRY_RUN=1 /usr/local/bin/lake-dedup-driver transactions 1   # plan one; touches nothing
/usr/local/sbin/run-heavy-job.sh lake-dedup-transactions /usr/local/bin/lake-dedup-driver transactions
tail -f /var/log/lake-dedup-transactions.log
# repeat for: operations, operation_results, contract_events, ledgers
```

- Stop gracefully: `touch /tmp/lake-dedup.stop` (finishes the in-flight partition); delete the file before resuming.
- Re-running is safe: the driver counts each partition's duplicates (`count()` minus `count()` under `FINAL`, one
  partition per statement) and skips a partition where that is 0. `max_partitions` counts deduped partitions only.
- A re-run after a partial dedup therefore still `FINAL`-counts every already-clean partition before it reaches
  `max_partitions` candidates, and `DRY_RUN=1` runs those same counts. Run the plan through the heavy-job wrapper like
  the real run, and start with `DRY_RUN=1 ... <table> 1`.
- The driver refuses `ledger_entry_changes` without a named partition. See the next section.
- Scratch guard: aborts if free space < 3x the next partition (20-40 GB each) or below the heavy-job pool floor (`HEAVY_MIN_DATA_KB`).
- The wrapper holds the shared heavy-job lock and its pool watchdog. ZFS snapshots pin the rewritten parts: wait for a
  `data/clickhouse` snapshot rotation before starting the next table.
- Never run beside the pre-trim parity check, the completeness audit's `uniqExact` scans or the
  galexie trim (I/O contention). Order: verification, dedup, trim. A crash mid-merge leaves the old parts active.

## `ledger_entry_changes`, one partition at a time

Partitions 38, 39, 54 and 59-64 hold about two copies of most rows, and outside 54 the sampled copies differ in
content (an older load lacks `intra_ledger_seq` or a later correction). The merge keeps the newest `ingested_at`, so
prove that is the right survivor before running it.

No deploy installs either script. Copy both from the release checkout first, and compare the checksums:

```sh
install -m 755 deploy/clickhouse/lake-dedup-driver.sh /usr/local/bin/lake-dedup-driver
install -m 755 deploy/clickhouse/lake-slice-check.sh /usr/local/bin/lake-slice-check
sha256sum deploy/clickhouse/lake-{dedup-driver,slice-check}.sh /usr/local/bin/lake-{dedup-driver,slice-check}
```

```sh
W=/usr/local/sbin/run-heavy-job.sh
$W lake-slice-before /usr/local/bin/lake-slice-check before 54   # hours; resumable, re-run to continue
# Then as one chain. The repeated `before` is instant and refuses if the partition changed since.
$W lake-slice-before /usr/local/bin/lake-slice-check before 54 &&
  HEAVY_MIN_DATA_KB=1503238554 $W lake-slice-dedup /usr/local/bin/lake-dedup-driver ledger_entry_changes:54 &&  # stops below 1.4 TiB free
  $W lake-slice-after /usr/local/bin/lake-slice-check after 54
```

- `before` exits 0 when every repeated key is identical. Exit 3 means copies differ: read the counts. A non-zero
  `newest_lost_value` (the newest copy lacks a sequence, owner, asset, balance or entry an older copy has) or
  `ambiguous` means the newest copy is not a safe survivor; re-derive the partition instead. Zero in both is not
  proof: compare the differing columns. Once a person has judged the newest copy right, run the chain with `accept`
  in place of `before`: it exits 0 on differing copies, never when either count is non-zero, and still refuses a stale record.
- `STALE` means the partition's parts changed after the record was written. Move the record away and check again,
  unless the change was the merge itself: then the record is the prediction `after` needs, so
  keep it and run `after` alone. `NOTHING PROVED` means the record was retaken after the merge.
- `after` exits 0 only when no duplicate remains and every survivor is the row `before` predicted, chunk by chunk.
- The rewrite needs about half the partition's size free at once, and snapshots pin the old parts for about two days.
  Take a backup restore check (`runbooks/ch-lake-backup.md`) before the first partition.

## Verify

The driver logs `rows_before / rows_after / dup_removed` per partition. Per table:

```sql
SELECT count(), uniqExact(ledger_seq, tx_index) FROM stellar.transactions
-- equal, give or take tip-partition writes
```

Then re-run `/usr/local/bin/lake-completeness-audit-v2`; per-bucket deltas should shrink to the genuine ones.
