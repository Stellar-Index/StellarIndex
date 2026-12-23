#!/usr/bin/env bash
# lake-slice-check.sh: whole-partition content check of stellar.ledger_entry_changes
# around lake-dedup-driver.sh. Read-only. Runbook: docs/operations/lake-dedup.md.
#
#   lake-slice-check.sh before <partition>   # what would OPTIMIZE FINAL drop, and is it safe
#   lake-slice-check.sh accept <partition>   # the same, after a person has compared the differing copies
#   lake-slice-check.sh after  <partition>   # do exactly the predicted survivors remain
#
# `before` exits 0 only when every repeated key carries identical content, 3 when copies differ.
# `accept` also exits 0 on differing copies, never on a tie or when the newest copy lost a value.
# `after` compares each chunk with the `before` record and exits 0 only when all match.
# Chunks append to OUT, so an interrupted run resumes at the next chunk. The record is tied to the
# partition's active parts: when those change, `before` refuses the old record and `after` restarts.
set -euo pipefail

MODE="${1:-}"; P="${2:-}"
case "$MODE" in before|accept|after) ;; *) echo "usage: lake-slice-check.sh before|accept|after <partition>" >&2; exit 2 ;; esac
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
# Which of the columns a load can leave empty are filled.
F="toUInt8((intra_ledger_seq != 0) + 2 * notEmpty(account_id) + 4 * notEmpty(asset) + 8 * (balance != 0) + 16 * notEmpty(entry_xdr))"

# One TSV row: lo, rows, keys, keys with one copy, keys whose copies differ, keys whose newest copy
# lost a value an older copy has, keys with two contents at the newest ingested_at (winner unpredictable),
# survivor hash sum, survivor hash xor.
chunk() { # <lo> <hi exclusive>
  $CH --max_threads "${THREADS:-4}" --max_memory_usage 12000000000 --query "
    SELECT $1, sum(n), count(), countIf(n = 1), countIf(lo_h != hi_h),
           countIf(bitAnd(any_set, bitNot(new_set)) != 0), countIf(new_lo != new_hi),
           sum(new_lo), groupBitXor(new_lo)
    FROM (
      SELECT sum(c) AS n, min(l) AS lo_h, max(g) AS hi_h,
             argMax(l, ingested_at) AS new_lo, argMax(g, ingested_at) AS new_hi,
             argMax(filled, ingested_at) AS new_set, groupBitOr(filled) AS any_set
      FROM (
        SELECT ledger_seq, tx_hash, op_index, change_index, ingested_at,
               count() AS c, min(h) AS l, max(h) AS g, groupBitOr(f) AS filled
        FROM (SELECT ledger_seq, tx_hash, op_index, change_index, ingested_at, $H AS h, $F AS f
              FROM stellar.ledger_entry_changes WHERE ledger_seq >= $1 AND ledger_seq < $2)
        GROUP BY ledger_seq, tx_hash, op_index, change_index, ingested_at
      )
      GROUP BY ledger_seq, tx_hash, op_index, change_index
    )
    FORMAT TSV" < /dev/null
}

for ((lo = P * 1000000; lo < (P + 1) * 1000000; lo += STEP)); do
  grep -q "^$lo	" "$OUT" && continue
  row="$(chunk "$lo" $((lo + STEP)))"
  [[ "$row" =~ ^$lo(	[0-9]+){8}$ ]] || { echo "lake-slice-check: chunk $lo returned an unreadable row" >&2; exit 1; }
  printf '%s\n' "$row" >> "$OUT"
done
[ "$(parts)" = "$state" ] || { echo "STALE: partition $P changed while it was being checked" >&2; exit 1; }

complete "$OUT" || { echo "lake-slice-check: $OUT does not hold exactly $want chunks" >&2; exit 1; }
read -r rows keys single differ lost ambiguous < <(awk -F'\t' '
  {r+=$2; k+=$3; s+=$4; d+=$5; l+=$6; a+=$7} END {printf "%.0f %.0f %.0f %.0f %.0f %.0f\n", r, k, s, d, l, a}' "$OUT")
echo "partition=$P mode=$MODE rows=$rows keys=$keys single_copy=$single copies_differ=$differ newest_lost_value=$lost ambiguous=$ambiguous"
total="$($CH --query "SELECT count() FROM stellar.ledger_entry_changes WHERE intDiv(ledger_seq, 1000000) = $P" < /dev/null)"
[ "$rows" = "$total" ] || { echo "lake-slice-check: read $rows rows but partition $P holds $total" >&2; exit 1; }
[ "$rows" -gt 0 ] || { echo "lake-slice-check: partition $P is empty" >&2; exit 1; }

if [ "$MODE" != after ]; then
  [ "$differ" -eq 0 ] && [ "$ambiguous" -eq 0 ] && { echo "PASS: every repeated key is identical"; exit 0; }
  [ "$MODE" = accept ] && [ "$ambiguous" -eq 0 ] && [ "$lost" -eq 0 ] && { echo "ACCEPTED: $differ keys differ; the newest copy of each will remain"; exit 0; }
  echo "DIFFERS: copies are not identical; do not dedupe on this check alone"; exit 3
fi
[ "$rows" -eq "$keys" ] || { echo "FAIL: $((rows - keys)) duplicate rows remain" >&2; exit 1; }
diff <(sort -n "$BEFORE" | cut -f1,3,8,9) <(sort -n "$OUT" | cut -f1,3,8,9) > /dev/null ||
  { echo "FAIL: surviving rows are not the ones predicted" >&2; exit 1; }
echo "PASS: exactly the predicted rows remain"
