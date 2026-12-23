#!/usr/bin/env bash
# lake-slice-check.sh: whole-partition content check of stellar.ledger_entry_changes
# around lake-dedup-driver.sh. Read-only. Runbook: docs/operations/lake-dedup.md.
#
#   lake-slice-check.sh before <partition>   # what would OPTIMIZE FINAL drop, and is it safe
#   lake-slice-check.sh ready  <partition>   # is a complete, passing `before` record still current (the driver asks)
#   lake-slice-check.sh after  <partition>   # do exactly the predicted survivors remain
#
# `before` exits 0 only when every ledger change any copy holds is still held by the newest copies, else 3.
# `after` compares each chunk with the `before` record and exits 0 only when all match, 3 when they match a record `before` refused.
# Chunks append to OUT, so an interrupted run resumes at the next chunk. The record is tied to the
# partition's active parts: when those change, `before` refuses the old record and `after` restarts.
set -euo pipefail

MODE="${1:-}"; P="${2:-}"
case "$MODE" in before|ready|after) ;; *) echo "usage: lake-slice-check.sh before|ready|after <partition>" >&2; exit 2 ;; esac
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
# A record counts only once its own run saw the same parts at both ends: a merge in between would leave a mix of before and after.
proven() { [ -s "$1.proven" ] && cmp -s "$1.proven" "$1.parts"; }
has_copies() { [ "$(awk -F'\t' '{d+=$2-$3} END {printf "%.0f", d}' "$1")" -gt 0 ]; }
mkdir -p "$DIR"
if [ "$MODE" != before ]; then
  { [ -s "$BEFORE" ] && complete "$BEFORE"; } || { echo "lake-slice-check: no complete before record at $BEFORE" >&2; exit 1; }
  proven "$BEFORE" || { echo "NOTHING PROVED: partition $P changed while $BEFORE was being written, or that run never finished. Move it away and check again; if a merge ran, compare with a backup" >&2; exit 1; }
fi
if [ "$MODE" = after ]; then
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
  [ "$MODE" = after ] || proven "$OUT" || { echo "STALE: partition $P changed while $OUT was being written, so it proves nothing. Move it away and check again; if a merge ran, compare with a backup" >&2; exit 1; }
  [ "$MODE" = after ] || { echo "STALE: partition $P changed since $OUT was written. If it was merged, keep that file and run: after $P. Otherwise move it away and check again" >&2; exit 1; }
  : > "$OUT"
fi
printf '%s\n' "$state" > "$OUT.parts"

# Every column except the RMT version. A tuple hash, so no column can shift into its neighbour.
H="cityHash64(tuple(ledger_seq, close_time, tx_hash, op_index, change_index, change_type, entry_type, key_xdr, entry_xdr, account_id, asset, balance, intra_ledger_seq))"
# A ledger change without its position: a re-extract may number a ledger's changes differently, so two copies
# at one key can be two different changes, and what must survive is the change, wherever it now sits.
C="cityHash64(tuple(close_time, tx_hash, op_index, change_type, entry_type, key_xdr, entry_xdr, account_id, asset, balance))"
# The same without the columns parsed out of the entry: older loads left them blank, and a newer copy may fill them.
B="cityHash64(tuple(close_time, tx_hash, op_index, change_type, entry_type, key_xdr, entry_xdr))"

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
# <lo> <hi exclusive>: changes that survive fewer times, or with their owner columns or an intra_ledger_seq fewer
# times, than some load wrote them; changes that survive more often than any load wrote them.
# Each change is counted bare (parsed = 0) and, unless its owner columns are blank, again with them (parsed = 1).
changes() {
  $CH --max_threads "${THREADS:-4}" --max_memory_usage 12000000000 --max_bytes_before_external_group_by 4000000000 --query "
    SELECT greatest(countIf(parsed = 0 AND short), countIf(parsed = 1 AND short)), countIf(parsed = 0 AND kept > wrote)
    FROM (
      SELECT ledger_seq, h, parsed, kept < wrote OR kept_pos < wrote_pos AS short, max(n) AS wrote, sum(k) AS kept, max(np) AS wrote_pos, sum(kp) AS kept_pos
      FROM (
        SELECT ledger_seq, v.1 AS h, v.2 AS parsed, c.1 AS at, count() AS n, countIf(at = newest) AS k,
               countIf(c.3 > 0) AS np, countIf(c.3 > 0 AND at = newest) AS kp
        FROM (
          SELECT ledger_seq, newest, c, arrayJoin(if(c.4, [(c.2, 0), (c.5, 1)], [(c.2, 0)])) AS v
          FROM (
            SELECT ledger_seq, max(ingested_at) AS newest,
                   arrayJoin(groupUniqArray((ingested_at, $B, intra_ledger_seq, account_id != '' OR asset != '' OR balance != 0, $C))) AS c
            FROM stellar.ledger_entry_changes WHERE ledger_seq >= $1 AND ledger_seq < $2
            GROUP BY ledger_seq, tx_hash, op_index, change_index
          )
        )
        GROUP BY ledger_seq, h, parsed, at
      )
      GROUP BY ledger_seq, h, parsed
    )
    FORMAT TSV" < /dev/null
}

# A line cut off by a full disk or a crash is dropped, so its chunk is read again.
grep -E "^[0-9]+(	[0-9]+){9}$" "$OUT" > "$OUT.tmp" || true
mv "$OUT.tmp" "$OUT"
# Chunks still to read: a proof left by an earlier run does not cover them.
complete "$OUT" || rm -f "$OUT.proven"

for ((lo = P * 1000000; lo < (P + 1) * 1000000; lo += STEP)); do
  grep -q "^$lo	" "$OUT" && continue
  row="$(keys "$lo" $((lo + STEP)))"
  [[ "$row" =~ ^[0-9]+(	[0-9]+){6}$ ]] || { echo "lake-slice-check: chunk $lo returned an unreadable row" >&2; exit 1; }
  moved="$(changes "$lo" $((lo + STEP)))"
  [[ "$moved" =~ ^[0-9]+(	[0-9]+){1}$ ]] || { echo "lake-slice-check: chunk $lo returned an unreadable change count" >&2; exit 1; }
  printf '%s\t%s\t%s\n' "$lo" "$row" "$moved" >> "$OUT"
done
total="$($CH --query "SELECT count() FROM stellar.ledger_entry_changes WHERE intDiv(ledger_seq, 1000000) = $P" < /dev/null)"
# The last read, so nothing slow sits between this answer and the merge it allows.
[ "$(parts)" = "$state" ] || { echo "STALE: partition $P changed while it was being checked" >&2; exit 1; }

complete "$OUT" || { echo "lake-slice-check: $OUT does not hold exactly $want chunks" >&2; exit 1; }
read -r rows keys single differ ambiguous lost twice < <(awk -F'\t' '
  {r+=$2; k+=$3; s+=$4; d+=$5; a+=$6; l+=$9; t+=$10} END {printf "%.0f %.0f %.0f %.0f %.0f %.0f %.0f\n", r, k, s, d, a, l, t}' "$OUT")
echo "partition=$P mode=$MODE rows=$rows keys=$keys single_copy=$single copies_differ=$differ ambiguous=$ambiguous lost=$lost kept_twice=$twice"
[ "$rows" = "$total" ] || { echo "lake-slice-check: read $rows rows but partition $P holds $total" >&2; exit 1; }
[ "$rows" -gt 0 ] || { echo "lake-slice-check: partition $P is empty" >&2; exit 1; }
[ "$MODE" != before ] || cp "$OUT.parts" "$OUT.proven"

if [ "$MODE" != after ]; then
  [ "$ambiguous" -eq 0 ] && [ "$lost" -eq 0 ] && { echo "PASS: every change survives in the newest copies"; exit 0; }
  echo "REFUSED: the newest copies do not hold every change; do not dedupe"; exit 3
fi
[ "$rows" -eq "$keys" ] || { echo "FAIL: $((rows - keys)) duplicate rows remain" >&2; exit 1; }
diff <(sort -n "$BEFORE" | cut -f1,3,7,8) <(sort -n "$OUT" | cut -f1,3,7,8) > /dev/null ||
  { echo "FAIL: surviving rows are not the ones predicted" >&2; exit 1; }
refused="$(awk -F'\t' '{r+=$6+$9} END {printf "%.0f", r}' "$BEFORE")"
[ "$refused" -eq 0 ] || { echo "REFUSED: exactly the predicted rows remain, but $BEFORE predicted a loss" >&2; exit 3; }
echo "PASS: exactly the predicted rows remain"
