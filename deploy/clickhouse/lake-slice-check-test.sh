#!/usr/bin/env bash
# lake-slice-check-test.sh: runs lake-slice-check.sh and lake-dedup-driver.sh's
# ONLY_PARTITION against a REAL ClickHouse with the shipped table definition.
# Needs docker; without it exits 2 (not run, never a pass).
# Not in CI (a 1 GB image); run by hand: bash deploy/clickhouse/lake-slice-check-test.sh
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
q "SYSTEM STOP MERGES stellar.ledger_entry_changes"

load() { # <partition> <ingested_at> <entry_xdr expression> <intra expression> [where]
  q "INSERT INTO stellar.ledger_entry_changes (ledger_seq, close_time, tx_hash, op_index, change_index, change_type, entry_type, key_xdr, entry_xdr, ingested_at, account_id, asset, balance, intra_ledger_seq)
     SELECT $1 * 1000000 + number * 997, toDateTime(1700000000 + number, 'UTC'), hex(number), 0, number % 3, 'updated', 'account', concat('k', toString(number)), $3, '$2', 'G', 'native', number, $4
     FROM numbers(1000) WHERE ${5:-1}"
}
# 5: identical copies. 6: contents differ. 7: untouched by any run, must keep its copies.
# 8: two contents at one ingested_at.
load 5 '2026-06-01 00:00:00' "'e'" 7;  load 5 '2026-07-01 00:00:00' "'e'" 7
load 6 '2026-06-01 00:00:00' "'old'" 7; load 6 '2026-07-01 00:00:00' "'new'" 0
load 7 '2026-06-01 00:00:00' "'e'" 7;  load 7 '2026-07-01 00:00:00' "'e'" 7
load 8 '2026-06-01 00:00:00' "'a'" 7;  load 8 '2026-06-01 00:00:00' "'b'" 7

echo "lake-slice-check-test:"
check before 5; want "identical copies pass" 0 'rows=2000 keys=1000 single_copy=0 copies_differ=0' $? "$TMP/out"
check before 6; want "different copies are refused" 3 'copies_differ=1000 newest_lost_seq=1000' $? "$TMP/out"
check before 8; want "a tie on the newest load is ambiguous" 3 'ambiguous=1000' $? "$TMP/out"
check after 5;  want "after, before any merge, reports duplicates" 1 'duplicate rows remain' $? "$TMP/out"
rm -f "$TMP/state/p5.after."*

drive() { # <only-partition>
  mkdir -p "$TMP/bin"; printf '#!/bin/sh\nprintf "Avail\\n9000000000000\\n"\n' > "$TMP/bin/df"; chmod +x "$TMP/bin/df"
  PATH="$TMP/bin:$PATH" CH="$TMP/ch" OUT="$TMP/driver.log" STOP="$TMP/stop" TEXTFILE_DIR=/dev/null \
    ONLY_PARTITION="$1" bash deploy/clickhouse/lake-dedup-driver.sh ledger_entry_changes 1 > "$TMP/out" 2>&1
}
drive 5; want "a partition written this hour is left alone" 0 'skip partition=5 hot' $? "$TMP/out"
sed 's/INTERVAL 1 HOUR/INTERVAL 0 HOUR/' deploy/clickhouse/lake-dedup-driver.sh > "$TMP/driver-cold.sh"
drive_cold() { PATH="$TMP/bin:$PATH" CH="$TMP/ch" OUT="$TMP/driver.log" STOP="$TMP/stop" TEXTFILE_DIR=/dev/null ONLY_PARTITION="$1" bash "$TMP/driver-cold.sh" ledger_entry_changes 1 > "$TMP/out" 2>&1; }
drive_cold 99; want "an absent partition aborts" 1 'not an active partition' $? "$TMP/out"
drive_cold 5x; want "a non-numeric partition is refused" 2 'refusing ONLY_PARTITION' $? "$TMP/out"
q "SYSTEM START MERGES stellar.ledger_entry_changes"
sleep 1
drive_cold 5; want "only the named partition is merged" 0 'partition=5 rc=0 rows_before=2000 rows_after=1000' $? "$TMP/out"
check after 5; want "the predicted rows remain" 0 'PASS: exactly the predicted rows remain' $? "$TMP/out"

rm -f "$TMP/state/p5.after."*
q "ALTER TABLE stellar.ledger_entry_changes DELETE WHERE ledger_seq = 5000997 SETTINGS mutations_sync = 2"
check after 5; want "a lost row fails" 1 'not the ones predicted' $? "$TMP/out"

echo "pass=$pass fail=$fail"
[ "$fail" -eq 0 ]
