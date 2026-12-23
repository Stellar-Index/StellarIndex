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
# 8: two contents at one ingested_at. 9: newest copy lost only its owner. 10: contents differ, nothing lost.
load 5 '2026-06-01 00:00:00' "'e'" 7;  load 5 '2026-07-01 00:00:00' "'e'" 7
load 6 '2026-06-01 00:00:00' "'old'" 7; load 6 '2026-07-01 00:00:00' "'new'" 0
load 7 '2026-06-01 00:00:00' "'e'" 7;  load 7 '2026-07-01 00:00:00' "'e'" 7
load 8 '2026-06-01 00:00:00' "'a'" 7;  load 8 '2026-06-01 00:00:00' "'b'" 7
load 9 '2026-06-01 00:00:00' "'e'" 7;  load 9 '2026-07-01 00:00:00' "'e'" 7 1 "''"
load 10 '2026-06-01 00:00:00' "'old'" 7; load 10 '2026-07-01 00:00:00' "'new'" 7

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
check before 11; want "chunk edges are read" 3 'rows=16 keys=8 single_copy=0 copies_differ=8' $? "$TMP/out"
# shellcheck disable=SC2016 # the script's own text
sed 's/ledger_seq < \$2/ledger_seq < $2 - 1/' deploy/clickhouse/lake-slice-check.sh > "$TMP/short.sh"
CH="$TMP/ch" DIR="$TMP/short" STEP=250000 bash "$TMP/short.sh" before 11 > "$TMP/out" 2>&1
want "a check that skips ledgers is caught" 1 'read 8 rows but partition 11 holds 16' $? "$TMP/out"

# A load that lands while the first chunk of partition 12 is being read.
printf '#!/bin/sh\ncase "$*" in *"SELECT 12000000,"*) "%s/ch" --query "INSERT INTO stellar.ledger_entry_changes (ledger_seq, tx_hash) VALUES (12999999, 0)" </dev/null ;; esac\nexec "%s/ch" "$@"\n' "$TMP" "$TMP" > "$TMP/ch-load"; chmod +x "$TMP/ch-load"
CH="$TMP/ch-load" DIR="$TMP/state" STEP=250000 bash deploy/clickhouse/lake-slice-check.sh before 12 > "$TMP/out" 2>&1
want "a load during the check is refused" 1 'changed while it was being checked' $? "$TMP/out"

check before 5; want "identical copies pass" 0 'rows=2000 keys=1000 single_copy=0 copies_differ=0' $? "$TMP/out"
check before 6; want "different copies are refused" 3 'copies_differ=1000 newest_lost_value=1000' $? "$TMP/out"
check before 8; want "a tie on the newest load is ambiguous" 3 'ambiguous=1000' $? "$TMP/out"
check before 9; want "a newest copy without its owner is counted" 3 'newest_lost_value=1000' $? "$TMP/out"
check accept 10; want "reviewed differing copies are accepted" 0 'ACCEPTED: 1000 keys differ' $? "$TMP/out"
check accept 9; want "a newest copy that lost a value is never accepted" 3 'newest_lost_value=1000' $? "$TMP/out"
check accept 8; want "a tie is never accepted" 3 'ambiguous=1000' $? "$TMP/out"
check after 99; want "after needs a before record" 1 'no complete before record' $? "$TMP/out"
check before 05; want "a leading zero is refused" 2 'not a plain number' $? "$TMP/out"
check after 5;  want "after, before any merge, reports duplicates" 1 'duplicate rows remain' $? "$TMP/out"

rec="$TMP/state/p5.before.250000.tsv"; cp "$rec" "$TMP/full"
head -2 "$TMP/full" > "$rec"
check after 5; want "after refuses half a prediction" 1 'no complete before record' $? "$TMP/out"
check before 5; want "an interrupted run resumes" 0 'rows=2000 keys=1000' $? "$TMP/out"
cmp -s "$rec" "$TMP/full"; want "the resumed record equals the full one" 0 '' $? "$TMP/out"

load 7 '2026-08-01 00:00:00' "'e'" 7
check before 7; want "a third copy is counted" 0 'rows=3000 keys=1000' $? "$TMP/out"
load 7 '2026-09-01 00:00:00' "'x'" 0
check before 7; want "a record older than the partition is refused" 1 'STALE: partition 7' $? "$TMP/out"
check accept 7; want "accept refuses it too" 1 'STALE: partition 7' $? "$TMP/out"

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

check before 5; want "the prediction is not replaced after the merge" 1 'STALE: partition 5' $? "$TMP/out"
drive_cold 6; want "a partition with differing copies is merged" 0 'partition=6 rc=0 rows_before=2000 rows_after=1000' $? "$TMP/out"
check after 6; want "the newest copies are the ones that remain" 0 'PASS: exactly the predicted rows remain' $? "$TMP/out"
q "SELECT count() FROM stellar.ledger_entry_changes WHERE intDiv(ledger_seq, 1000000) = 7" > "$TMP/out"
want "an unnamed partition keeps its copies" 0 '^4000$' $? "$TMP/out"

q "ALTER TABLE stellar.ledger_entry_changes UPDATE entry_xdr = 'z' WHERE ledger_seq = 6000997 SETTINGS mutations_sync = 2"
check after 6; want "a changed survivor fails" 1 'not the ones predicted' $? "$TMP/out"
q "ALTER TABLE stellar.ledger_entry_changes DELETE WHERE ledger_seq = 5000997 SETTINGS mutations_sync = 2"
check after 5; want "a lost row fails" 1 'not the ones predicted' $? "$TMP/out"

mv "$rec" "$TMP/moved"
check before 5; want "a record retaken after the merge is clean" 0 'rows=999 keys=999' $? "$TMP/out"
check after 5; want "and proves nothing" 1 'NOTHING PROVED' $? "$TMP/out"

echo "pass=$pass fail=$fail"
[ "$fail" -eq 0 ]
