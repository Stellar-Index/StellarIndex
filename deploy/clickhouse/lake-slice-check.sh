#!/usr/bin/env bash
# lake-slice-check.sh: whole-partition content check of stellar.ledger_entry_changes
# around lake-dedup-driver.sh. Read-only. Runbook: docs/operations/lake-dedup.md.
#
#   lake-slice-check.sh before <partition>   # what would OPTIMIZE FINAL drop, and is it safe
#   lake-slice-check.sh after  <partition>   # do exactly the predicted survivors remain
#
# `before` exits 0 only when every repeated key carries identical content, 3 when copies differ.
# `after` compares each chunk with the `before` record and exits 0 only when all match.
# Chunks append to OUT, so an interrupted run resumes at the next chunk.
set -euo pipefail

MODE="${1:-}"; P="${2:-}"
case "$MODE" in before|after) ;; *) echo "usage: lake-slice-check.sh before|after <partition>" >&2; exit 2 ;; esac
case "$P" in ''|*[!0-9]*) echo "lake-slice-check: partition '$P' is not a number" >&2; exit 2 ;; esac
STEP="${STEP:-2000}"
case "$STEP" in ''|0|*[!0-9]*) echo "lake-slice-check: STEP '$STEP' is not a positive number" >&2; exit 2 ;; esac
[ $((1000000 % STEP)) -eq 0 ] || { echo "lake-slice-check: STEP must divide 1000000" >&2; exit 2; }
CH="${CH:-clickhouse-client --port 9300}"
DIR="${DIR:-/var/lib/stellarindex/lake-slice-check}"
OUT="$DIR/p$P.$MODE.$STEP.tsv"
mkdir -p "$DIR"; touch "$OUT"

# Every column except the RMT version. A tuple hash, so no column can shift into its neighbour.
H="cityHash64(tuple(ledger_seq, close_time, tx_hash, op_index, change_index, change_type, entry_type, key_xdr, entry_xdr, account_id, asset, balance, intra_ledger_seq))"

# One TSV row: lo, rows, keys, keys with one copy, keys whose copies differ, keys whose newest copy
# lost its sequence, keys with two contents at the newest ingested_at (winner unpredictable),
# survivor hash sum, survivor hash xor.
chunk() { # <lo> <hi exclusive>
  $CH --max_threads "${THREADS:-4}" --max_memory_usage 12000000000 --query "
    SELECT $1, sum(n), count(), countIf(n = 1), countIf(lo_h != hi_h),
           countIf(new_ils = 0 AND max_ils > 0), countIf(new_lo != new_hi),
           sum(new_lo), groupBitXor(new_lo)
    FROM (
      SELECT sum(c) AS n, min(l) AS lo_h, max(g) AS hi_h,
             argMax(l, ingested_at) AS new_lo, argMax(g, ingested_at) AS new_hi,
             argMax(ils, ingested_at) AS new_ils, max(ils) AS max_ils
      FROM (
        SELECT ledger_seq, tx_hash, op_index, change_index, ingested_at,
               count() AS c, min(h) AS l, max(h) AS g, max(intra_ledger_seq) AS ils
        FROM (SELECT ledger_seq, tx_hash, op_index, change_index, ingested_at, intra_ledger_seq, $H AS h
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

want=$((1000000 / STEP))
[ "$(cut -f1 "$OUT" | sort -u | wc -l)" -eq "$want" ] && [ "$(wc -l < "$OUT")" -eq "$want" ] ||
  { echo "lake-slice-check: $OUT does not hold exactly $want chunks" >&2; exit 1; }
read -r rows keys single differ lostseq ambiguous < <(awk -F'\t' '
  {r+=$2; k+=$3; s+=$4; d+=$5; l+=$6; a+=$7} END {printf "%.0f %.0f %.0f %.0f %.0f %.0f\n", r, k, s, d, l, a}' "$OUT")
echo "partition=$P mode=$MODE rows=$rows keys=$keys single_copy=$single copies_differ=$differ newest_lost_seq=$lostseq ambiguous=$ambiguous"
[ "$rows" -gt 0 ] || { echo "lake-slice-check: partition $P is empty" >&2; exit 1; }

if [ "$MODE" = before ]; then
  [ "$differ" -eq 0 ] && [ "$ambiguous" -eq 0 ] && { echo "PASS: every repeated key is identical"; exit 0; }
  echo "DIFFERS: copies are not identical; do not dedupe on this check alone"; exit 3
fi
BEFORE="$DIR/p$P.before.$STEP.tsv"
[ -s "$BEFORE" ] || { echo "lake-slice-check: no before record at $BEFORE" >&2; exit 1; }
[ "$rows" -eq "$keys" ] || { echo "FAIL: $((rows - keys)) duplicate rows remain" >&2; exit 1; }
diff <(sort -n "$BEFORE" | cut -f1,3,8,9) <(sort -n "$OUT" | cut -f1,3,8,9) > /dev/null ||
  { echo "FAIL: surviving rows are not the ones predicted" >&2; exit 1; }
echo "PASS: exactly the predicted rows remain"
