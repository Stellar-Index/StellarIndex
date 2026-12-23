#!/usr/bin/env bash
# lake-slice-check-test.sh: runs lake-slice-check.sh and lake-dedup-driver.sh
# on named partitions against a REAL ClickHouse with the shipped table definition.
# Needs docker; without it exits 2 (not run, never a pass).
# Runs in CI on integration shard 0.
set -uo pipefail

cd "$(dirname "$0")/../.." || exit 1
IMAGE="${CH_IMAGE:-clickhouse/clickhouse-server:26.5}"
command -v docker >/dev/null || { echo "lake-slice-check-test: docker not found: NOT RUN" >&2; exit 2; }

TMP="$(mktemp -d)"; name="lake-slice-check-$$"
trap 'docker rm -f "$name" >/dev/null 2>&1; rm -rf "$TMP"' EXIT
docker run -d --name "$name" -e CLICKHOUSE_SKIP_USER_SETUP=1 "$IMAGE" >/dev/null || exit 1
printf '#!/bin/sh\nexec docker exec -i %s clickhouse-client "$@"\n' "$name" > "$TMP/ch"; chmod +x "$TMP/ch"
q() { "$TMP/ch" --multiquery --query "$1" < /dev/null; }
for _ in $(seq 60); do q 'SELECT 1' >/dev/null 2>&1 && break; sleep 1; done
q 'SELECT 1' >/dev/null || { echo "lake-slice-check-test: ClickHouse did not start" >&2; exit 1; }

pass=0; fail=0
want() { # <label> <expected rc> <expected text> <actual rc> <output file>
  if [ "$4" -eq "$2" ] && grep -q -- "$3" "$5"; then printf '  ok   %s\n' "$1"; pass=$((pass + 1))
  else printf '  FAIL %s (rc=%s)\n' "$1" "$4"; sed 's/^/       /' "$5"; fail=$((fail + 1)); fi
}
check() { CH="$TMP/ch" DIR="$TMP/state" STEP=250000 bash deploy/clickhouse/lake-slice-check.sh "$@" > "$TMP/out" 2>&1; }

ddl="$(awk '/^CREATE TABLE IF NOT EXISTS stellar.ledger_entry_changes$/,/;[[:space:]]*$/' deploy/clickhouse/tier1_schema.sql)"
[ -n "$ddl" ] || { echo "lake-slice-check-test: table definition not found" >&2; exit 1; }
q "CREATE DATABASE stellar; $ddl" || exit 1
# Only an explicit OPTIMIZE may merge, so partition 7 keeps its copies.
q "ALTER TABLE stellar.ledger_entry_changes MODIFY SETTING max_bytes_to_merge_at_max_space_in_pool = 1"

load() { # <partition> <ingested_at> <entry_xdr expression> <intra expression> [where] [account_id expression]
  q "INSERT INTO stellar.ledger_entry_changes (ledger_seq, close_time, tx_hash, op_index, change_index, change_type, entry_type, key_xdr, entry_xdr, ingested_at, account_id, asset, balance, intra_ledger_seq)
     SELECT $1 * 1000000 + number * 997, toDateTime(1700000000 + number, 'UTC'), hex(number), 0, number % 3, 'updated', 'account', concat('k', toString(number)), $3, '$2', ${6:-'G'}, 'native', number, $4
     FROM numbers(1000) WHERE ${5:-1}"
}
# 5: identical copies. 6: contents differ. 7: untouched by any run, must keep its copies.
# 8: two contents at one ingested_at. 9: newest copy lost only its owner. 10: the newest copy gained its position.
load 5 '2026-06-01 00:00:00' "'e'" 7;  load 5 '2026-07-01 00:00:00' "'e'" 7
load 6 '2026-06-01 00:00:00' "'old'" 7; load 6 '2026-07-01 00:00:00' "'new'" 0
load 7 '2026-06-01 00:00:00' "'e'" 7;  load 7 '2026-07-01 00:00:00' "'e'" 7
load 8 '2026-06-01 00:00:00' "'a'" 7;  load 8 '2026-06-01 00:00:00' "'b'" 7
load 9 '2026-06-01 00:00:00' "'e'" 7;  load 9 '2026-07-01 00:00:00' "'e'" 7 1 "''"
load 10 '2026-06-01 00:00:00' "'e'" 0; load 10 '2026-07-01 00:00:00' "'e'" 7
# 21: the newest copy filled in owner, asset and balance. 22: it names a different owner.
load 21 '2026-06-01 00:00:00' "'e'" 7 1 "''"
q "ALTER TABLE stellar.ledger_entry_changes UPDATE asset = '', balance = 0 WHERE intDiv(ledger_seq, 1000000) = 21 SETTINGS mutations_sync = 2"
load 21 '2026-07-01 00:00:00' "'e'" 7
load 22 '2026-06-01 00:00:00' "'e'" 7; load 22 '2026-07-01 00:00:00' "'e'" 7 1 "'H'"
load 17 '2026-06-01 00:00:00' "'e'" 7; load 17 '2026-07-01 00:00:00' "'e'" 0

row() { # <partition> <month> <change_index> <key_xdr> [entry_xdr]
  q "INSERT INTO stellar.ledger_entry_changes (ledger_seq, tx_hash, change_index, key_xdr, entry_xdr, ingested_at)
     VALUES ($1 * 1000000 + 5, 't', $3, '$4', '${5:-e}', '2026-$2-01 00:00:00')"
}
# 13: the newer load numbers the same two changes the other way round.
row 13 06 0 KA; row 13 06 1 KB; row 13 07 0 KB; row 13 07 1 KA
# 14: the newer load lacks KA, so KZ sits at its position.
row 14 06 0 KA; row 14 06 1 KZ; row 14 07 0 KZ
# 15: one load wrote a change twice, the newest copies hold it once.
row 15 06 0 KA; row 15 06 1 KA; row 15 07 0 KA; row 15 07 1 KB
# 16: an older row past the end of the newer load repeats a change that load moved.
row 16 06 0 KB; row 16 06 1 KA; row 16 07 0 KA; row 16 07 2 KB

row_at() { # <partition> <month> <change_index> <key_xdr> <intra_ledger_seq>
  q "INSERT INTO stellar.ledger_entry_changes (ledger_seq, tx_hash, change_index, key_xdr, ingested_at, intra_ledger_seq)
     VALUES ($1 * 1000000 + 5, 't', $3, '$4', '2026-$2-01 00:00:00', $5)"
}
# 18: the newer load drops two positions; the third change was left alone and keeps its own.
row_at 18 06 0 KA 1; row_at 18 06 1 KB 2; row_at 18 06 2 KC 3; row_at 18 07 0 KA 0; row_at 18 07 1 KB 0

# 19: the change left at its old position is the only trace of the renumbering; every repeated key is identical.
row 19 06 0 KA; row 19 06 1 KB; row 19 07 0 KA; row 19 07 2 KB

# 11: differing copies on the first and last ledger of every chunk.
for v in "old 06" "new 07"; do
  q "INSERT INTO stellar.ledger_entry_changes (ledger_seq, tx_hash, entry_xdr, ingested_at)
     SELECT 11000000 + intDiv(number, 2) * 250000 + (number % 2) * 249999, 'edge', '${v% *}', '2026-${v#* }-01 00:00:00' FROM numbers(8)"
done
load 12 '2026-06-01 00:00:00' "'e'" 7

echo "lake-slice-check-test:"
q "SELECT arrayStringConcat(groupArray(name), ', ') FROM (SELECT name FROM system.columns
   WHERE database = 'stellar' AND table = 'ledger_entry_changes' AND name != 'ingested_at' ORDER BY position)" > "$TMP/out"
want "every column but the version is hashed" 0 "^$(sed -n 's/^H="cityHash64(tuple(\(.*\)))"$/\1/p' deploy/clickhouse/lake-slice-check.sh)\$" $? "$TMP/out"
sed -i.bak -E 's/(ledger_seq|change_index|intra_ledger_seq), //g; s/, intra_ledger_seq$//' "$TMP/out"
want "a change is every column but its position" 0 "^$(sed -n 's/^C="cityHash64(tuple(\(.*\)))"$/\1/p' deploy/clickhouse/lake-slice-check.sh)\$" $? "$TMP/out"
check before 11; want "chunk edges are read" 3 'rows=16 keys=8 single_copy=0 copies_differ=8' $? "$TMP/out"
# shellcheck disable=SC2016 # the script's own text
sed 's/ledger_seq < \$2/ledger_seq < $2 - 1/' deploy/clickhouse/lake-slice-check.sh > "$TMP/short.sh"
CH="$TMP/ch" DIR="$TMP/short" STEP=250000 bash "$TMP/short.sh" before 11 > "$TMP/out" 2>&1
want "a check that skips ledgers is caught" 1 'read 8 rows but partition 11 holds 16' $? "$TMP/out"

# A load that lands while the first chunk of partition 12 is being read.
printf '#!/bin/sh\ncase "$*" in *">= 12000000 "*) "%s/ch" --query "INSERT INTO stellar.ledger_entry_changes (ledger_seq, tx_hash) VALUES (12999999, 0)" </dev/null ;; esac\nexec "%s/ch" "$@"\n' "$TMP" "$TMP" > "$TMP/ch-load"; chmod +x "$TMP/ch-load"
CH="$TMP/ch-load" DIR="$TMP/state" STEP=250000 bash deploy/clickhouse/lake-slice-check.sh before 12 > "$TMP/out" 2>&1
want "a load during the check is refused" 1 'changed while it was being checked' $? "$TMP/out"

# 24 is merged after its first chunk was read: that record mixes copies from before with rows from after.
load 24 '2026-06-01 00:00:00' "'e'" 7; load 24 '2026-07-01 00:00:00' "'e'" 7
printf '#!/bin/sh\ncase "$*" in *">= 24250000 "*) "%s/ch" --query "OPTIMIZE TABLE stellar.ledger_entry_changes PARTITION 24 FINAL" </dev/null ;; esac\nexec "%s/ch" "$@"\n' "$TMP" "$TMP" > "$TMP/ch-merge"; chmod +x "$TMP/ch-merge"
CH="$TMP/ch-merge" DIR="$TMP/state" STEP=250000 bash deploy/clickhouse/lake-slice-check.sh before 24 > "$TMP/out" 2>&1
want "a merge during the check is refused" 1 'changed while it was being checked' $? "$TMP/out"
check before 24; want "and its record is not offered as a prediction" 1 'so it proves nothing' $? "$TMP/out"
check after 24; want "and after does not accept it" 1 'NOTHING PROVED' $? "$TMP/out"
# 25: the same, but an earlier finished check of the same parts left its proof behind.
load 25 '2026-06-01 00:00:00' "'e'" 7; load 25 '2026-07-01 00:00:00' "'e'" 7
check before 25; want "a first check passes" 0 'PASS' $? "$TMP/out"
rm "$TMP/state/p25.before.250000.tsv"
sed 's/24250000/25250000/; s/PARTITION 24/PARTITION 25/' "$TMP/ch-merge" > "$TMP/ch-merge25"; chmod +x "$TMP/ch-merge25"
CH="$TMP/ch-merge25" DIR="$TMP/state" STEP=250000 bash deploy/clickhouse/lake-slice-check.sh before 25 > "$TMP/out" 2>&1
want "a merge during the retake is refused" 1 'changed while it was being checked' $? "$TMP/out"
check after 25; want "and the old proof does not vouch for the retake" 1 'NOTHING PROVED' $? "$TMP/out"

check before 5; want "identical copies pass" 0 'rows=2000 keys=1000 single_copy=0 copies_differ=0' $? "$TMP/out"
check before 6; want "different copies are refused" 3 'copies_differ=1000 ambiguous=0 lost=1000' $? "$TMP/out"
check before 8; want "a tie on the newest load is ambiguous" 3 'ambiguous=1000' $? "$TMP/out"
check before 9; want "a newest copy without its owner is refused" 3 'lost=1000' $? "$TMP/out"
check before 21; want "a newest copy that gained its owner passes" 0 'copies_differ=1000 ambiguous=0 lost=0 kept_twice=0' $? "$TMP/out"
check before 22; want "a newest copy with another owner is refused" 3 'lost=1000' $? "$TMP/out"
check before 10; want "a newest copy that gained its position passes" 0 'copies_differ=1000 ambiguous=0 lost=0' $? "$TMP/out"
check before 17; want "ledgers that lose their positions are refused" 3 'lost=1000' $? "$TMP/out"
check before 18; want "one row that kept its position does not hide the ones that lost it" 3 'ambiguous=0 lost=2' $? "$TMP/out"
check before 13; want "renumbered changes pass" 0 'copies_differ=2 ambiguous=0 lost=0 kept_twice=0' $? "$TMP/out"
check before 14; want "a change missing from the newer load is refused" 3 'ambiguous=0 lost=1' $? "$TMP/out"
check before 15; want "a change kept fewer times is refused" 3 'ambiguous=0 lost=1' $? "$TMP/out"
check before 16; want "a change left at an old position is reported" 0 'lost=0 kept_twice=1' $? "$TMP/out"
check before 19; want "and also when no copies differ" 0 'copies_differ=0 ambiguous=0 lost=0 kept_twice=1' $? "$TMP/out"
check after 99; want "after needs a before record" 1 'no complete before record' $? "$TMP/out"
check before 05; want "a leading zero is refused" 2 'not a plain number' $? "$TMP/out"
check after 5;  want "after, before any merge, reports duplicates" 1 'duplicate rows remain' $? "$TMP/out"

rec="$TMP/state/p5.before.250000.tsv"; cp "$rec" "$TMP/full"
head -2 "$TMP/full" > "$rec"
check after 5; want "after refuses half a prediction" 1 'no complete before record' $? "$TMP/out"
check before 5; want "an interrupted run resumes" 0 'rows=2000 keys=1000' $? "$TMP/out"
cmp -s "$rec" "$TMP/full"; want "the resumed record equals the full one" 0 '' $? "$TMP/out"
{ head -3 "$TMP/full"; tail -1 "$TMP/full" | cut -c1-20 | tr -d '\n'; } > "$rec"
check before 5; want "a cut-off last line is read again" 0 'rows=2000 keys=1000' $? "$TMP/out"
cmp -s "$rec" "$TMP/full"; want "and the record is whole" 0 '' $? "$TMP/out"

load 7 '2026-08-01 00:00:00' "'e'" 7
check before 7; want "a third copy is counted" 0 'rows=3000 keys=1000' $? "$TMP/out"
load 7 '2026-09-01 00:00:00' "'x'" 0
check before 7; want "a record older than the partition is refused" 1 'STALE: partition 7' $? "$TMP/out"

export SLICE_CHECK="$TMP/slice-check"
printf '#!/bin/sh\nDIR="%s/state" STEP=250000 exec bash "%s/deploy/clickhouse/lake-slice-check.sh" "$@"\n' "$TMP" "$PWD" > "$SLICE_CHECK"; chmod +x "$SLICE_CHECK"
drive() { # <only-partition>
  mkdir -p "$TMP/bin"; printf '#!/bin/sh\nprintf "Avail\\n9000000000000\\n"\n' > "$TMP/bin/df"; chmod +x "$TMP/bin/df"
  PATH="$TMP/bin:$PATH" CH="$TMP/ch" OUT="$TMP/driver.log" STOP="$TMP/stop" TEXTFILE_DIR=/dev/null \
    bash deploy/clickhouse/lake-dedup-driver.sh "ledger_entry_changes:$1" > "$TMP/out" 2>&1
}
drive 5; want "a partition written this hour is left alone" 1 'skip partition=5 hot' $? "$TMP/out"
sed 's/INTERVAL 1 HOUR/INTERVAL 0 HOUR/' deploy/clickhouse/lake-dedup-driver.sh > "$TMP/driver-cold.sh"
drive_cold() { PATH="$TMP/bin:$PATH" CH="$TMP/ch" OUT="$TMP/driver.log" STOP="$TMP/stop" TEXTFILE_DIR=/dev/null bash "$TMP/driver-cold.sh" "ledger_entry_changes:$1" > "$TMP/out" 2>&1; }
drive_cold 99; want "an absent partition aborts" 1 'not an active partition' $? "$TMP/out"
drive_cold 5x; want "a non-numeric partition is refused" 2 "refusing partition '5x'" $? "$TMP/out"
drive_cold 5; want "only the named partition is merged" 0 'partition=5 rc=0 rows_before=2000 rows_after=1000' $? "$TMP/out"
check after 5; want "the predicted rows remain" 0 'PASS: exactly the predicted rows remain' $? "$TMP/out"

drive_cold 5; want "a partition with no duplicates is left as it is" 0 'skip partition=5 dup_rows=0' $? "$TMP/out"
check before 5; want "the prediction is not replaced after the merge" 1 'STALE: partition 5' $? "$TMP/out"
rows() { q "SELECT count() FROM stellar.ledger_entry_changes WHERE intDiv(ledger_seq, 1000000) = $1" > "$TMP/out"; }
drive_cold 6; want "a partition that before refused is not merged" 1 'REFUSED: the newest copies' $? "$TMP/out"
rows 6; want "and keeps its copies" 0 '^2000$' $? "$TMP/out"
drive_cold 14; want "nor one with a single lost change" 1 'ABORT partition=14: no passing' $? "$TMP/out"
drive_cold 7; want "nor one that changed since it was checked" 1 'STALE: partition 7' $? "$TMP/out"
load 23 '2026-06-01 00:00:00' "'e'" 7; load 23 '2026-07-01 00:00:00' "'e'" 7
drive_cold 23; want "nor one that was never checked" 1 'no complete before record' $? "$TMP/out"
check before 23; want "(23 passes its check)" 0 'PASS' $? "$TMP/out"
# A load that lands during the driver's own duplicate count.
printf '#!/bin/sh\ncase "$*" in *" FINAL WHERE"*) "%s/ch" --query "INSERT INTO stellar.ledger_entry_changes (ledger_seq, tx_hash) VALUES (23999999, 0)" </dev/null ;; esac\nexec "%s/ch" "$@"\n' "$TMP" "$TMP" > "$TMP/ch-late"; chmod +x "$TMP/ch-late"
PATH="$TMP/bin:$PATH" CH="$TMP/ch-late" OUT="$TMP/driver.log" STOP="$TMP/stop" TEXTFILE_DIR=/dev/null bash "$TMP/driver-cold.sh" ledger_entry_changes:23 > "$TMP/out" 2>&1
want "a load during the driver's count stops the merge" 1 'STALE: partition 23' $? "$TMP/out"
rows 23; want "and every copy is still there" 0 '^2001$' $? "$TMP/out"
q "OPTIMIZE TABLE stellar.ledger_entry_changes PARTITION '6' FINAL"
check after 6; want "a merge that before refused is never reported as a pass" 3 'REFUSED: exactly the predicted rows remain' $? "$TMP/out"
rows 7; want "an unnamed partition keeps its copies" 0 '^4000$' $? "$TMP/out"

q "ALTER TABLE stellar.ledger_entry_changes UPDATE entry_xdr = 'z' WHERE ledger_seq = 6000997 SETTINGS mutations_sync = 2"
check after 6; want "a changed survivor fails" 1 'not the ones predicted' $? "$TMP/out"
q "ALTER TABLE stellar.ledger_entry_changes DELETE WHERE ledger_seq = 5000997 SETTINGS mutations_sync = 2"
check after 5; want "a lost row fails" 1 'not the ones predicted' $? "$TMP/out"

mv "$rec" "$TMP/moved"
check before 5; want "a record retaken after the merge is clean" 0 'rows=999 keys=999' $? "$TMP/out"
check after 5; want "and proves nothing" 1 'NOTHING PROVED' $? "$TMP/out"

# A stopped driver must take the server's merge with it: the merge does not end with its client. The second signal
# lands while the cancel is under way. Both are SIGTERM: under nohup a shell cannot trap SIGHUP.
for m in 06 07; do
  q "INSERT INTO stellar.ledger_entry_changes (ledger_seq, tx_hash, change_index, entry_xdr, ingested_at)
     SELECT 20000000 + intDiv(number, 10), 'x', number % 10, toString(cityHash64(number)), '2026-$m-01 00:00:00' FROM numbers(6000000)"
done
check before 20; want "(20 passes its check)" 0 'PASS' $? "$TMP/out"
PATH="$TMP/bin:$PATH" CH="$TMP/ch" OUT="$TMP/driver.log" STOP="$TMP/stop" TEXTFILE_DIR=/dev/null \
  bash "$TMP/driver-cold.sh" ledger_entry_changes:20 > "$TMP/out" 2>&1 & driver=$!
merges() { q "SELECT count() FROM system.merges WHERE table = 'ledger_entry_changes' AND partition_id = '20'"; }
seen=0; for _ in $(seq 300); do [ "$(merges)" -gt 0 ] && { seen=1; break; }; kill -0 "$driver" 2>/dev/null || break; done
kill -TERM "$driver"; sleep 0.2; kill -TERM "$driver"; wait "$driver"
want "a stopped driver reports failure" 143 'no merge left running' $? "$TMP/out"
grep -q 'merges are on again' "$TMP/out"; want "a second signal does not leave merges off" 0 '' $? "$TMP/out"
{ echo "seen=$seen left=$(merges)"; q "SELECT sum(rows) FROM system.parts WHERE active AND partition_id = '20' AND table = 'ledger_entry_changes'"; } | tr '\n' ' ' > "$TMP/out"
want "and its merge is cancelled in the server" 0 'seen=1 left=0 12000000' $? "$TMP/out"
drive_cold 20; want "and the partition can be merged afterwards" 0 'partition=20 rc=0 rows_before=12000000 rows_after=6000000' $? "$TMP/out"

echo "pass=$pass fail=$fail"
[ "$fail" -eq 0 ]
