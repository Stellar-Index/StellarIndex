#!/usr/bin/env bash
# lake-slice-check.sh: whole-partition content check of stellar.ledger_entry_changes
# around lake-dedup-driver.sh. Read-only. Runbook: docs/operations/lake-dedup.md.
#
#   lake-slice-check.sh before <partition>   # what would OPTIMIZE FINAL drop, and is it safe
#   lake-slice-check.sh after  <partition>   # do exactly the predicted survivors remain
#
# `before` exits 0 only when every ledger change any copy holds is still held by the newest copies, else 3.
# `after` compares each chunk with the `before` record and exits 0 only when all match.
# Chunks append to OUT, so an interrupted run resumes at the next chunk. The record is tied to the
# partition's active parts: when those change, `before` refuses the old record and `after` restarts.
set -euo pipefail

MODE="${1:-}"; P="${2:-}"
case "$MODE" in before|after) ;; *) echo "usage: lake-slice-check.sh before|after <partition>" >&2; exit 2 ;; esac
case "$P" in ''|0?*|*[!0-9]*) echo "lake-slice-check: partition '$P' is not a plain number" >&2; exit 2 ;; esac
STEP="${STEP:-2000}"
case "$STEP" in ''|0*|*[!0-9]*) echo "lake-slice-check: STEP '$STEP' is not a positive number" >&2; exit 2 ;; esac
[ $((1000000 % STEP)) -eq 0 ] || { echo "lake-slice-check: STEP must divide 1000000" >&2; exit 2; }
CH="${CH:-clickhouse-client --port 9300}"
DIR="${DIR:-/var/lib/stellarindex/lake-slice-check}"
BEFORE="$DIR/p$P.before.$STEP.tsv"
OUT="$BEFORE"; [ "$MODE" != after ] || OUT="$DIR/p$P.after.$STEP.tsv"
want=$((1000000 / STEP))
complete() { [ "$(cut -f1 "$1" | sort -u | wc -l)" -eq "$want" ] && [ "$(wc -l < "$1")" -eq "$want" ]; }
has_copies() { [ "$(awk -F'\t' '{d+=$2-$3} END {printf "%.0f", d}' "$1")" -gt 0 ]; }
mkdir -p "$DIR"
if [ "$MODE" = after ]; then
  { [ -s "$BEFORE" ] && complete "$BEFORE"; } || { echo "lake-slice-check: no complete before record at $BEFORE" >&2; exit 1; }
  # A record without copies was taken after the merge, or there was nothing to merge: it predicts nothing.
  has_copies "$BEFORE" || { echo "NOTHING PROVED: $BEFORE was taken when partition $P held no duplicates" >&2; exit 1; }
fi
touch "$OUT"

parts() {
  $CH --query "SELECT count(), sum(rows), groupBitXor(cityHash64(name, hash_of_all_files)) FROM system.parts
    WHERE database = 'stellar' AND table = 'ledger_entry_changes' AND active AND partition = '$P' FORMAT TSV" < /dev/null
}
state="$(parts)"
[[ "$state" =~ ^[0-9]+[[:space:]][0-9]+[[:space:]][0-9]+$ ]] || { echo "lake-slice-check: could not read the parts of partition $P" >&2; exit 1; }
if [ -s "$OUT" ] && [ "$(cat "$OUT.parts" 2>/dev/null)" != "$state" ]; then
  # A `before` record is the only prediction `after` can be held to, so it is never dropped here.
  [ "$MODE" = after ] || { echo "STALE: partition $P changed since $OUT was written. If it was merged, keep that file and run: after $P. Otherwise move it away and check again" >&2; exit 1; }
  : > "$OUT"
fi
printf '%s\n' "$state" > "$OUT.parts"

# Every column except the RMT version. A tuple hash, so no column can shift into its neighbour.
H="cityHash64(tuple(ledger_seq, close_time, tx_hash, op_index, change_index, change_type, entry_type, key_xdr, entry_xdr, account_id, asset, balance, intra_ledger_seq))"
# A ledger change without its position: a re-extract may number a ledger's changes differently, so two copies
# at one key can be two different changes, and what must survive is the change, wherever it now sits.
C="cityHash64(tuple(close_time, tx_hash, op_index, change_type, entry_type, key_xdr, entry_xdr, account_id, asset, balance))"

# <lo> <hi exclusive>: rows, keys, keys with one copy, keys whose copies differ, keys with two contents at
# the newest ingested_at (winner unpredictable), survivor hash sum, survivor hash xor.
keys() {
  $CH --max_threads "${THREADS:-4}" --max_memory_usage 12000000000 --max_bytes_before_external_group_by 4000000000 --query "
    SELECT sum(n), count(), countIf(n = 1), countIf(lo_h != hi_h), countIf(new_lo != new_hi),
           sum(new_lo), groupBitXor(new_lo)
    FROM (
      SELECT sum(c) AS n, min(l) AS lo_h, max(g) AS hi_h,
             argMax(l, ingested_at) AS new_lo, argMax(g, ingested_at) AS new_hi
      FROM (
        SELECT ledger_seq, tx_hash, op_index, change_index, ingested_at,
               count() AS c, min(h) AS l, max(h) AS g
        FROM (SELECT ledger_seq, tx_hash, op_index, change_index, ingested_at, $H AS h
              FROM stellar.ledger_entry_changes WHERE ledger_seq >= $1 AND ledger_seq < $2)
        GROUP BY ledger_seq, tx_hash, op_index, change_index, ingested_at
      )
      GROUP BY ledger_seq, tx_hash, op_index, change_index
    )
    FORMAT TSV" < /dev/null
}
# <lo> <hi exclusive>: changes that survive fewer times than some load wrote them, plus ledgers whose survivors
# carry no intra_ledger_seq although a copy did; changes that survive more often than any load wrote them.
changes() {
  $CH --max_threads "${THREADS:-4}" --max_memory_usage 12000000000 --max_bytes_before_external_group_by 4000000000 --query "
    SELECT sum(short) + countIf(had_order > 0 AND has_order = 0), sum(over)
    FROM (
      SELECT ledger_seq, countIf(kept < wrote) AS short, countIf(kept > wrote) AS over,
             max(q_any) AS had_order, max(q_kept) AS has_order
      FROM (
        SELECT ledger_seq, h, max(n) AS wrote, sum(k) AS kept, max(qa) AS q_any, max(qk) AS q_kept
        FROM (
          SELECT ledger_seq, c.2 AS h, c.1 AS at, count() AS n, countIf(at = newest) AS k,
                 max(c.3) AS qa, maxIf(c.3, at = newest) AS qk
          FROM (
            SELECT ledger_seq, max(ingested_at) AS newest, arrayJoin(groupUniqArray((ingested_at, $C, intra_ledger_seq))) AS c
            FROM stellar.ledger_entry_changes WHERE ledger_seq >= $1 AND ledger_seq < $2
            GROUP BY ledger_seq, tx_hash, op_index, change_index
          )
          GROUP BY ledger_seq, h, at
        )
        GROUP BY ledger_seq, h
      )
      GROUP BY ledger_seq
    )
    FORMAT TSV" < /dev/null
}

# A line cut off by a full disk or a crash is dropped, so its chunk is read again.
grep -E "^[0-9]+(	[0-9]+){9}$" "$OUT" > "$OUT.tmp" || true
mv "$OUT.tmp" "$OUT"

for ((lo = P * 1000000; lo < (P + 1) * 1000000; lo += STEP)); do
  grep -q "^$lo	" "$OUT" && continue
  row="$(keys "$lo" $((lo + STEP)))"; moved="0	0"
  [[ "$row" =~ ^[0-9]+(	[0-9]+){6}$ ]] || { echo "lake-slice-check: chunk $lo returned an unreadable row" >&2; exit 1; }
  [ "$(cut -f4 <<< "$row")" = 0 ] || moved="$(changes "$lo" $((lo + STEP)))"
  [[ "$moved" =~ ^[0-9]+(	[0-9]+){1}$ ]] || { echo "lake-slice-check: chunk $lo returned an unreadable change count" >&2; exit 1; }
  printf '%s\t%s\t%s\n' "$lo" "$row" "$moved" >> "$OUT"
done
[ "$(parts)" = "$state" ] || { echo "STALE: partition $P changed while it was being checked" >&2; exit 1; }

complete "$OUT" || { echo "lake-slice-check: $OUT does not hold exactly $want chunks" >&2; exit 1; }
read -r rows keys single differ ambiguous lost twice < <(awk -F'\t' '
  {r+=$2; k+=$3; s+=$4; d+=$5; a+=$6; l+=$9; t+=$10} END {printf "%.0f %.0f %.0f %.0f %.0f %.0f %.0f\n", r, k, s, d, a, l, t}' "$OUT")
echo "partition=$P mode=$MODE rows=$rows keys=$keys single_copy=$single copies_differ=$differ ambiguous=$ambiguous lost=$lost kept_twice=$twice"
total="$($CH --query "SELECT count() FROM stellar.ledger_entry_changes WHERE intDiv(ledger_seq, 1000000) = $P" < /dev/null)"
[ "$rows" = "$total" ] || { echo "lake-slice-check: read $rows rows but partition $P holds $total" >&2; exit 1; }
[ "$rows" -gt 0 ] || { echo "lake-slice-check: partition $P is empty" >&2; exit 1; }

if [ "$MODE" != after ]; then
  [ "$ambiguous" -eq 0 ] && [ "$lost" -eq 0 ] && { echo "PASS: every change survives in the newest copies"; exit 0; }
  echo "REFUSED: the newest copies do not hold every change; do not dedupe"; exit 3
fi
[ "$rows" -eq "$keys" ] || { echo "FAIL: $((rows - keys)) duplicate rows remain" >&2; exit 1; }
diff <(sort -n "$BEFORE" | cut -f1,3,7,8) <(sort -n "$OUT" | cut -f1,3,7,8) > /dev/null ||
  { echo "FAIL: surviving rows are not the ones predicted" >&2; exit 1; }
echo "PASS: exactly the predicted rows remain"
