#!/usr/bin/env bash
# lake-dedup-driver.sh: force ReplacingMergeTree deduplication of the raw lake,
# partition by partition. Operator artifact; runbook:
# docs/operations/lake-dedup.md.
#
# WHY. The lake was ingested twice (a partial backfill, then a full one); copies
# are value-identical (only ingested_at differs), except in
# ledger_entry_changes, whose copies can differ in content. RMT dedups ONLY when parts
# merge, and old write-cold partitions (5-9 active parts) never attract
# background merges, so ~34% of rows (~3 TiB of ~14 TiB) stay duplicated forever
# without an explicit OPTIMIZE ... FINAL. Measured dup mass:
#
#   transactions       ~50% of 2.13 TiB   (~1.05 TiB)
#   operations         ~32% of 2.99 TiB   (~0.97 TiB)
#   operation_results  ~32% of 2.03 TiB   (~0.66 TiB)
#   contract_events    ~28% of 772 GiB    (~0.21 TiB)
#   ledgers            ~49% of 23.6 GiB   (small)
#   ledger_entry_changes: concentrated in nine partitions. One named partition
#     at a time, and refused unless `lake-slice-check.sh before` passed on the
#     parts it holds now.
#
# SAFETY. OPTIMIZE ... FINAL is the engine's own merge, forced: it deletes only
# RMT-duplicate rows (same ORDER BY key, keeps max ingested_at), is atomic per
# partition and idempotent. Only write-cold partitions are merged: a partition
# with any active part written in the last hour (the live tip, or one a heal is
# filling) is skipped and left for a later run. Each merge needs scratch ~ the partition's size (~20-40 GB), so
# the driver refuses to start a partition without 3x that free, or with the pool
# below the heavy-job floor (HEAVY_MIN_DATA_KB).
#
# USAGE (on r1):
#   ./lake-dedup-driver.sh <table>[:<partition>] [max_partitions]
#   DRY_RUN=1 ./lake-dedup-driver.sh transactions 1    # plan only
#   A re-run after a partial dedup still FINAL-counts each already-clean
#   partition before reaching max_partitions candidates, and DRY_RUN=1 runs
#   those counts too: run it through /usr/local/sbin/run-heavy-job.sh like the
#   real run, and plan with "<table> 1" first.
#   ./lake-dedup-driver.sh ledger_entry_changes:54      # just that partition
#   touch /tmp/lake-dedup.stop                          # graceful stop
#
# Table order (biggest reclaim first): transactions, operations,
# operation_results, contract_events, ledgers.
#
# Per-partition rows_before/rows_after/dup_rows_removed land in
# /var/log/lake-dedup-<table>.log. Each partition's duplicates are counted
# (one FINAL scan of that partition) before it is touched, and a partition with
# none is skipped. A merge that removes fewer rows than that count (a no-op
# OPTIMIZE, or one racing an insert) aborts the run rather than count the
# partition as done.
#
# Progress also lands as node_exporter textfile gauges (stellarindex_lake_dedup_*
# in <TEXTFILE_DIR>/lake_dedup_<table>.prom), written tmp-then-mv like
# ch-schema-drift.sh's emit_intent_metrics. Every exit, including ABORT or
# SIGTERM/SIGINT/SIGHUP, writes running=0 and last_exit_ok.
# TEXTFILE_DIR=/dev/null opts out.
set -uo pipefail

T="${1:?usage: lake-dedup-driver.sh <table>[:<partition>] [max_partitions]}"
ONLY_PARTITION=""
case "$T" in
  *:*)
    ONLY_PARTITION="${T#*:}"; T="${T%%:*}"
    case "$ONLY_PARTITION" in
      ''|*[!0-9]*) echo "lake-dedup-driver: refusing partition '$ONLY_PARTITION' — not a non-negative integer" >&2; exit 2 ;;
    esac ;;
esac
# $T is spliced into SQL and into the log path below: accept only the lake tables named above.
case "$T" in
  transactions|operations|operation_results|contract_events|ledgers|ledger_entry_changes) ;;
  *) echo "lake-dedup-driver: refusing table '$T' — not one of the lake tables this driver dedups" >&2; exit 2 ;;
esac
if [ "$T" = ledger_entry_changes ] && [ -z "$ONLY_PARTITION" ]; then
  echo "lake-dedup-driver: $T needs a named partition ($T:<partition>): its copies can differ, see docs/operations/lake-dedup.md" >&2
  exit 2
fi
MAXP="${2:-9999}"
DRY_RUN="${DRY_RUN:-0}"
# Both bound real OPTIMIZE work, so a value `[ -gt ]` or `= "1"` cannot read must refuse, not run unbounded.
case "$MAXP" in
  ''|*[!0-9]*) echo "lake-dedup-driver: refusing max_partitions '$MAXP' — not a non-negative integer" >&2; exit 2 ;;
esac
case "$DRY_RUN" in
  0|1) ;;
  *) echo "lake-dedup-driver: refusing DRY_RUN='$DRY_RUN' — must be 0 or 1" >&2; exit 2 ;;
esac
CH="${CH:-clickhouse-client --port 9300}"
OUT="${OUT:-/var/log/lake-dedup-${T}.log}"
STOP="${STOP:-/tmp/lake-dedup.stop}"
SLICE_CHECK="${SLICE_CHECK:-/usr/local/bin/lake-slice-check}"
TEXTFILE_DIR="${TEXTFILE_DIR:-/var/lib/node_exporter/textfile_collector}"
METRICS_OUT="$TEXTFILE_DIR/lake_dedup_${T}.prom"
MV_NO_TARGET_DIR=""; mv --version >/dev/null 2>&1 && MV_NO_TARGET_DIR=1
# Root-private, never in the group-writable textfile directory: a member of that group could link a fixed name there
# and have root write through it or read back a file of its choosing.
PROGRESS_DIR="$(mktemp -d "${TMPDIR:-/tmp}/lake-dedup.XXXXXX")" || { echo "lake-dedup-driver: cannot create a progress directory" >&2; exit 1; }
PROGRESS_FILE="$PROGRESS_DIR/progress"

log() { echo "$(date -Iseconds) $*" | tee -a "$OUT"; }

# write_progress <processed>: the heartbeat ticker is a forked subshell that only
# sees $n as of the fork, so progress crosses to it through a file.
write_progress() {
  [ "$TEXTFILE_DIR" = "/dev/null" ] && return 0
  echo "$1" > "$PROGRESS_FILE" 2>/dev/null || true
}

# emit_metrics <running> <exit_ok-or-empty>: atomic textfile write. exit_ok is
# emitted only once the run has ended; mid-run calls pass "".
emit_metrics() {
  [ "$TEXTFILE_DIR" = "/dev/null" ] && return 0
  local running="$1" exit_ok="$2" processed tmp
  processed=$(cat "$PROGRESS_FILE" 2>/dev/null || echo 0)
  mkdir -p "$TEXTFILE_DIR" 2>/dev/null
  tmp="$(mktemp "${METRICS_OUT}.tmp.XXXXXX" 2>/dev/null)" || return 0
  {
    echo "# HELP stellarindex_lake_dedup_running 1 while lake-dedup-driver is executing this table, 0 once it has exited."
    echo "# TYPE stellarindex_lake_dedup_running gauge"
    echo "stellarindex_lake_dedup_running{table=\"$T\"} $running"
    echo "# HELP stellarindex_lake_dedup_heartbeat_unix Unix time of the most recent liveness write, rewritten every 60s independent of partition progress so a stalled OPTIMIZE is distinguishable from a dead process."
    echo "# TYPE stellarindex_lake_dedup_heartbeat_unix gauge"
    echo "stellarindex_lake_dedup_heartbeat_unix{table=\"$T\"} $(date +%s)"
    echo "# HELP stellarindex_lake_dedup_partitions_total Active partitions the current run probes for duplicates."
    echo "# TYPE stellarindex_lake_dedup_partitions_total gauge"
    echo "stellarindex_lake_dedup_partitions_total{table=\"$T\"} ${total:-0}"
    echo "# HELP stellarindex_lake_dedup_partitions_processed Partitions this run has finished OPTIMIZE-ing (or planned, under DRY_RUN) so far."
    echo "# TYPE stellarindex_lake_dedup_partitions_processed gauge"
    echo "stellarindex_lake_dedup_partitions_processed{table=\"$T\"} $processed"
    if [ -n "$exit_ok" ]; then
      echo "# HELP stellarindex_lake_dedup_last_exit_ok 1 when the most recent run for this table exited cleanly, 0 when it aborted."
      echo "# TYPE stellarindex_lake_dedup_last_exit_ok gauge"
      echo "stellarindex_lake_dedup_last_exit_ok{table=\"$T\"} $exit_ok"
    fi
  } > "$tmp" 2>/dev/null
  chmod 644 "$tmp" 2>/dev/null
  # The directory is group-writable: a link or directory planted at the fixed
  # name would have mv move root's file into it. -T is GNU-only (hosts).
  if [ -L "$METRICS_OUT" ] || [ -d "$METRICS_OUT" ]; then
    rm -f "$tmp"
    echo "lake-dedup-driver: $METRICS_OUT is a link or directory - metrics not published" >&2
    return 0
  fi
  if [ -n "$MV_NO_TARGET_DIR" ]; then
    mv -T "$tmp" "$METRICS_OUT" 2>/dev/null
  else
    mv "$tmp" "$METRICS_OUT" 2>/dev/null
  fi
}

# cancel_merge: the merge runs in the server and outlives its client, so an abort that only drops the client leaves
# it filling the pool with no watchdog. Waits for the server to let go, then lets merges run again. Call it with
# signals ignored: one that landed in between would leave the live table with merges off.
in_server() {
  $CH -q "
    SELECT (SELECT count() FROM system.merges WHERE database='stellar' AND table='${T}' AND partition_id='${p}')
         + (SELECT count() FROM system.processes WHERE query_id='${opt_qid}')" < /dev/null 2>>"$OUT"
}
cancel_merge() {
  local left="" _ until=$((SECONDS + 120))
  # The server answered and holds nothing: leave merges as they are, an operator may have stopped them on purpose.
  if [ -n "${opt_returned:-}" ] && [ "$(in_server)" = 0 ]; then
    log "partition=$p: no merge left running in the server; merges on stellar.${T} not touched"
    return 0
  fi
  log "partition=$p: merges on stellar.${T} go off to cancel this one; if no 'merges are on again' line follows, run: SYSTEM START MERGES stellar.${T}"
  $CH -q "SYSTEM STOP MERGES stellar.${T}" < /dev/null 2>>"$OUT"
  while [ "$SECONDS" -lt "$until" ]; do
    left=$(in_server)
    [ "$left" = 0 ] && break
    sleep 1
  done
  if [ "$left" = 0 ]; then log "partition=$p: no merge left running in the server"
  else log "WARNING partition=$p: the merge may STILL BE RUNNING in the server — see docs/operations/runbooks/ops-job-stalled.md"; fi
  for _ in 1 2 3 4 5; do
    $CH -q "SYSTEM START MERGES stellar.${T}" < /dev/null 2>>"$OUT" && { log "merges are on again on stellar.${T}"; return 0; }
    sleep 1
  done
  log "WARNING: merges on stellar.${T} are STILL STOPPED — run: SYSTEM START MERGES stellar.${T}"
}

# finish_metrics <rc>: stop the heartbeat ticker and any in-flight OPTIMIZE
# client, then write the terminal state. The EXIT trap, so it also covers the
# enumeration ABORT before `total` is known. opt_qid is set from before the
# merge starts until it is known to have succeeded.
finish_metrics() {
  trap '' HUP INT TERM
  local rc="$1"
  if [ -n "${opt_qid:-}" ]; then
    if [ -n "${opt_pid:-}" ]; then kill "$opt_pid" 2>/dev/null; wait "$opt_pid" 2>/dev/null; fi
    cancel_merge
  fi
  if [ -n "${hb_pid:-}" ]; then
    kill "$hb_pid" 2>/dev/null
    wait "$hb_pid" 2>/dev/null
  fi
  if [ "$rc" -eq 0 ]; then emit_metrics 0 1; else emit_metrics 0 0; fi
  rm -rf "$PROGRESS_DIR" 2>/dev/null
}
# On a signal the EXIT trap alone sees the last command's status (often 0), so
# each signal exits 128+signo explicitly and reads as a failure.
on_signal() { trap '' HUP INT TERM; log "ABORT: received SIG$1 — stopping"; exit "$2"; }
trap 'finish_metrics "$?"' EXIT
trap 'on_signal HUP 129' HUP
trap 'on_signal INT 130' INT
trap 'on_signal TERM 143' TERM
# Reset before anything can abort, so no exit path reports a stale progress file.
write_progress 0

# require_number <label> <value>: fail CLOSED unless $2 is a non-negative
# integer. clickhouse-client failure (auth, OOM, down) and unparseable output
# (e.g. a df surprise) both arrive as non-digits, so this is the one check between
# either and an unguarded OPTIMIZE. `${p:+ partition=$p}` is set-u-safe before $p
# exists.
# The floor run-heavy-job.sh enforces, read the way it reads it, so a bare run of this driver keeps the same headroom.
POOL_FLOOR_KB="${HEAVY_MIN_DATA_KB:-}"
FLOOR_FILE="${HEAVY_JOB_FLOOR_FILE:-/etc/default/run-heavy-job}"
if [ -z "$POOL_FLOOR_KB" ] && [ -r "$FLOOR_FILE" ]; then
  POOL_FLOOR_KB="$(sed -n 's/^HEAVY_MIN_DATA_KB=\([0-9][0-9]*\)$/\1/p' "$FLOOR_FILE" | tail -1)"
fi
POOL_FLOOR_KB="${POOL_FLOOR_KB:-314572800}"

require_number() {
  case "$2" in
    ''|*[!0-9]*)
      log "ABORT${p:+ partition=$p}: $1='$2' is not a number — refusing to guess"
      exit 1
      ;;
  esac
}

log "=== lake-dedup start table=$T partition=${ONLY_PARTITION:-all} max_partitions=$MAXP dry_run=$DRY_RUN ==="

# Active partitions come from part metadata, never a table scan. Oldest first:
# coldest data, and failures surface before the big recent partitions.
PARTS=$($CH -q "
  SELECT DISTINCT partition_id FROM system.parts
  WHERE database='stellar' AND table='${T}' AND active
  ORDER BY toUInt32OrZero(partition_id) ASC" < /dev/null)
enum_rc=$?
if [ "$enum_rc" -ne 0 ]; then
  log "ABORT: partition-enumeration query FAILED rc=$enum_rc — NOT reporting success on an unknown partition list"
  exit 1
fi

if [ -n "$ONLY_PARTITION" ]; then
  # A named partition that is absent is an operator mistake, never a quiet success.
  PARTS=$(printf '%s\n' "$PARTS" | grep -x -- "$ONLY_PARTITION") || {
    log "ABORT: named partition $ONLY_PARTITION is not an active partition of $T"
    exit 1
  }
fi

# A legitimate zero (query succeeded, no partitions) is logged here; a failed
# query takes the ABORT above instead.
total=$(echo "$PARTS" | grep -c . || true)
log "active partitions: $total"

HOT=$($CH -q "
  SELECT DISTINCT partition_id FROM system.parts
  WHERE database='stellar' AND table='${T}' AND active
    AND modification_time > now() - INTERVAL 1 HOUR" < /dev/null)
hot_rc=$?
if [ "$hot_rc" -ne 0 ]; then
  log "ABORT: hot-partition query FAILED rc=$hot_rc — cannot tell the live partition from a cold one"
  exit 1
fi

# probe_dups <partition>: rows the engine's own merge would drop from one
# partition. FINAL collapses on the table's ORDER BY key, the identity OPTIMIZE
# FINAL dedups on, and streams it in key order; a whole-table uniqExact holds a
# hash per row of the table and cannot finish on operations or transactions.
probe_dups() {
  $CH -q "
    SELECT greatest(
      toInt64((SELECT count() FROM stellar.${T} WHERE _partition_id = '$1'))
      - toInt64((SELECT count() FROM stellar.${T} FINAL WHERE _partition_id = '$1')), 0)
    SETTINGS max_threads = 4, max_memory_usage = 4294967296" < /dev/null
}

emit_metrics 1 ""
if [ "$TEXTFILE_DIR" != "/dev/null" ]; then
  # $$ is the driver's pid inside the subshell too: stop ticking if the driver was
  # SIGKILLed, or a dead run would keep reporting running=1.
  ( while sleep 60; do kill -0 "$$" 2>/dev/null || exit 0; emit_metrics 1 ""; done ) &
  hb_pid=$!
fi

n=0
for p in $PARTS; do
  if [ -n "$ONLY_PARTITION" ] && [ -f "$STOP" ]; then
    log "ABORT: named partition $p not merged — STOP file present"
    exit 1
  fi
  [ -f "$STOP" ] && { log "STOP file present — exiting cleanly after $n partitions"; break; }
  if [ "$n" -ge "$MAXP" ]; then
    log "max_partitions reached"
    [ -z "$ONLY_PARTITION" ] || { log "ABORT: named partition $p not merged"; exit 1; }
    break
  fi
  hot=0
  for h in $HOT; do [ "$h" = "$p" ] && hot=1; done
  if [ "$hot" -eq 1 ]; then
    log "skip partition=$p hot (a part was written in the last hour)"
    [ -z "$ONLY_PARTITION" ] || { log "ABORT: named partition $p not merged"; exit 1; }
    continue
  fi

  dup_rows=$(probe_dups "$p")
  probe_rc=$?
  if [ "$probe_rc" -ne 0 ]; then
    log "ABORT partition=$p: duplicate-count probe FAILED rc=$probe_rc"
    exit 1
  fi
  require_number "dup_rows" "$dup_rows"
  if [ "$dup_rows" -eq 0 ]; then
    log "skip partition=$p dup_rows=0"
    continue
  fi
  n=$((n+1))

  stats=$($CH -q "
    SELECT sum(rows), sum(bytes_on_disk) FROM system.parts
    WHERE database='stellar' AND table='${T}' AND active AND partition='${p}'" < /dev/null)
  stats_rc=$?
  if [ "$stats_rc" -ne 0 ]; then
    log "ABORT partition=$p: partition-stats query FAILED rc=$stats_rc"
    exit 1
  fi
  read -r rows_before bytes_before <<<"$stats"
  require_number "rows_before" "$rows_before"
  require_number "bytes_before" "$bytes_before"

  # Scratch guard: require 3x the partition's on-disk size free. Operands are
  # validated numeric BEFORE the comparison: an unparseable df line made `[ -lt ]`
  # exit 2, which `if` reads as false, skipping the ABORT and running an unguarded
  # OPTIMIZE.
  free_bytes=$(df --output=avail -B1 /var/lib/clickhouse | tail -1 | tr -d ' ')
  require_number "free_bytes" "$free_bytes"
  if [ "$free_bytes" -lt $((bytes_before * 3)) ]; then
    log "ABORT partition=$p: free=$free_bytes < 3x partition=$bytes_before — pool too tight"
    exit 1
  fi
  # A whole-table rewrite is pinned by ZFS snapshots until they rotate, so one partition's scratch is not the bound: hold the heavy-job pool floor too.
  if [ "$free_bytes" -lt $((POOL_FLOOR_KB * 1024)) ]; then
    log "ABORT partition=$p: free=$free_bytes < pool floor ${POOL_FLOOR_KB} KiB (HEAVY_MIN_DATA_KB) — wait for a snapshot rotation"
    exit 1
  fi

  if [ "$DRY_RUN" = "1" ]; then
    log "DRY partition=$p rows=$rows_before bytes=$bytes_before dup_rows=$dup_rows"
    write_progress "$n"
    continue
  fi

  # Last thing before the merge: a load that landed since the check would have its rows win unproved.
  if [ "$T" = ledger_entry_changes ] && ! CH="$CH" "$SLICE_CHECK" ready "$p" < /dev/null 2>&1 | tee -a "$OUT"; then
    log "ABORT partition=$p: no passing lake-slice-check for the parts it holds now — not merged"
    exit 1
  fi

  t0=$(date +%s)
  # Backgrounded and waited on so a signal is handled now, not after a merge that
  # can run up to --receive_timeout: the server is silent while it merges, and the
  # largest partitions take about two hours.
  opt_returned=""
  opt_qid="lake-dedup-${T}-${p}-$$-$t0"
  $CH --receive_timeout 28800 --query_id "$opt_qid" -q "OPTIMIZE TABLE stellar.${T} PARTITION '${p}' FINAL SETTINGS optimize_throw_if_noop = 1" < /dev/null 2>>"$OUT" &
  opt_pid=$!
  wait "$opt_pid"
  rc=$?
  opt_pid=""; opt_returned=1
  if [ "$rc" -ne 0 ]; then
    log "ABORT partition=$p: OPTIMIZE FAILED rc=$rc — see $OUT for clickhouse-client's stderr"
    exit 1
  fi
  opt_qid=""
  rows_after=$($CH -q "
    SELECT sum(rows) FROM system.parts
    WHERE database='stellar' AND table='${T}' AND active AND partition='${p}'" < /dev/null)
  rows_after_rc=$?
  if [ "$rows_after_rc" -ne 0 ]; then
    log "ABORT partition=$p: post-OPTIMIZE row-count query FAILED rc=$rows_after_rc"
    exit 1
  fi
  require_number "rows_after" "$rows_after"
  removed=$((rows_before - rows_after))
  log "partition=$p rc=$rc rows_before=$rows_before rows_after=$rows_after dup_removed=$removed elapsed=$(( $(date +%s) - t0 ))s"
  if [ "$removed" -lt "$dup_rows" ]; then
    log "ABORT partition=$p: OPTIMIZE removed $removed of $dup_rows duplicate rows — partition NOT deduped"
    exit 1
  fi
  write_progress "$n"
done

log "=== done: $n partitions processed ==="
