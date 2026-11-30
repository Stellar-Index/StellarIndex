#!/usr/bin/env bash
# sla-proof-release-gate-test.sh — table-driven cases for the release gate on
# the weekly SLA proof (scripts/ci/sla-proof-release-gate.py), plus an
# agreement check of every committed proof record against its document.
#
# Run: bash scripts/ci/sla-proof-release-gate-test.sh
set -uo pipefail

cd "$(dirname "$0")/../.." || exit 1
GATE="$PWD/scripts/ci/sla-proof-release-gate.py"

TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

# Each case is a directory of proofs. Newest is 2026-11-29, the preceding one
# 2026-11-22; a spec of None writes the document with no record beside it.
python3 - "$TMP" <<'PY'
import copy
import json
import os
import sys

tmp = sys.argv[1]
EPS = ("diagnostics-cursors", "healthz", "price")


def row(val, bound, share=0.0):
    return {"worst_run_ms": val, "bound_ms": bound, "pass": val <= bound,
            "window_over_target_pct": share}


def rec(date, misses=(), avail_miss=(), **window):
    eps = {}
    for ep in EPS:
        eps[ep] = {"p95": row(20.0, 200.0), "p99": row(90.0, 500.0),
                   "availability": {"window_pct": 100.0, "bound_pct": 99.9, "pass": True,
                                    "worst_run_pct": 100.0, "window_below_target_pct": 0.0}}
    for ep, fam, val, share in misses:
        eps[ep][fam] = row(val, eps[ep][fam]["bound_ms"], share)
    for ep in avail_miss:
        eps[ep]["availability"].update(window_pct=99.5, **{"pass": False})
    win = {"start": "x", "end": "y", "effective_seconds": 604788, "coverage": 0.9994,
           "min_coverage": 0.95, "series_gaps": 0, "no_pass_max_seconds": 960,
           "max_no_pass_seconds": 1800, "unit_failed_fraction": 0.0092,
           "max_unit_failed_fraction": 0.05, "clean": True}
    win.update(window)
    clean = win["clean"] and win["coverage"] >= win["min_coverage"] and not win["series_gaps"]
    bad = misses or avail_miss or not clean
    return {"schema_version": 1, "generator": "test", "derivation": "rendered",
            "document": "sla-proof-%s.md" % date, "document_digest": "sha256:0",
            "verdict": "NOT PROVEN" if bad else "PROVEN",
            "targets": {"p95_ms": 200.0, "p99_ms": 500.0, "availability_pct": 99.9},
            "window": win, "unevaluated": [], "uncovered": [], "endpoints": eps}


def proof(case, date, record, verdict=None, raw=None):
    d = os.path.join(tmp, case)
    os.makedirs(d, exist_ok=True)
    if verdict is None:
        verdict = record["verdict"] if record else "PROVEN"
    with open(os.path.join(d, "sla-proof-%s.md" % date), "w") as fh:
        fh.write("# SLA proof report\n\n**Verdict: %s.**\n" % verdict)
    if raw is not None:
        with open(os.path.join(d, "sla-proof-%s.json" % date), "w") as fh:
            fh.write(raw)
    elif record is not None:
        with open(os.path.join(d, "sla-proof-%s.json" % date), "w") as fh:
            json.dump(record, fh)


N, P = "2026-11-29", "2026-11-22"
small = [("diagnostics-cursors", "p95", 204.8, 0.151)]

proof("proven", N, rec(N)); proof("proven", P, rec(P))
proof("proven_norecord", N, None)
proof("small_miss", N, rec(N, small)); proof("small_miss", P, rec(P))
proof("share_exact_1", N, rec(N, [("diagnostics-cursors", "p95", 260.0, 1.0)])); proof("share_exact_1", P, rec(P))
proof("share_1_01", N, rec(N, [("diagnostics-cursors", "p95", 260.0, 1.01)])); proof("share_1_01", P, rec(P))
proof("p99_miss", N, rec(N, [("price", "p99", 510.0, 0.5)])); proof("p99_miss", P, rec(P))
proof("p99_big", N, rec(N, [("price", "p99", 900.0, 2.0)])); proof("p99_big", P, rec(P))
proof("avail_miss", N, rec(N, avail_miss=["healthz"])); proof("avail_miss", P, rec(P))
proof("avail_and_latency", N, rec(N, small, avail_miss=["healthz"])); proof("avail_and_latency", P, rec(P))
proof("repeat", N, rec(N, small)); proof("repeat", P, rec(P, [("diagnostics-cursors", "p99", 600.0, 0.2)]))
proof("repeat_avail", N, rec(N, small)); proof("repeat_avail", P, rec(P, avail_miss=["diagnostics-cursors"]))
proof("different", N, rec(N, small)); proof("different", P, rec(P, [("price", "p95", 230.0, 0.3)]))
proof("no_prev", N, rec(N, small))
proof("prev_norecord_proven", N, rec(N, small)); proof("prev_norecord_proven", P, None, "PROVEN")
proof("prev_norecord_notproven", N, rec(N, small)); proof("prev_norecord_notproven", P, None, "NOT PROVEN")
proof("prev_malformed", N, rec(N, small)); proof("prev_malformed", P, None, "NOT PROVEN", raw="{")
proof("missing_record", N, None, "NOT PROVEN"); proof("missing_record", P, rec(P))
proof("malformed", N, None, "NOT PROVEN", raw="{not json"); proof("malformed", P, rec(P))
r = rec(N, small); r["schema_version"] = 2
proof("unknown_schema", N, r); proof("unknown_schema", P, rec(P))
r = rec(N, small); del r["endpoints"]["healthz"]["p99"]
proof("missing_row", N, r, "NOT PROVEN"); proof("missing_row", P, rec(P))
proof("unclean", N, rec(N, small, clean=False)); proof("unclean", P, rec(P))
proof("under_floor", N, rec(N, small, coverage=0.9)); proof("under_floor", P, rec(P))
proof("gapped", N, rec(N, small, series_gaps=1)); proof("gapped", P, rec(P))
r = rec(N, small); r["uncovered"] = ["healthz"]
proof("uncovered", N, r); proof("uncovered", P, rec(P))
r = rec(N, small); r["unevaluated"] = ["healthz p99"]
proof("unevaluated", N, r); proof("unevaluated", P, rec(P))
proof("verdict_disagrees", N, rec(N, small), "PROVEN"); proof("verdict_disagrees", P, rec(P))
proof("verdict_disagrees_np", N, rec(N), "NOT PROVEN"); proof("verdict_disagrees_np", P, rec(P))
r = rec(N); r["verdict"] = "NOT PROVEN"
proof("unaccounted", N, r); proof("unaccounted", P, rec(P))
r = rec(N, small); r["endpoints"]["price"]["p95"].update(worst_run_ms=250.0)
proof("pass_over_bound", N, r); proof("pass_over_bound", P, rec(P))
r = rec(N, small); r["endpoints"]["price"]["p95"]["bound_ms"] = 300.0
proof("loosened_bound", N, r); proof("loosened_bound", P, rec(P))
r = rec(N, small); r["endpoints"]["diagnostics-cursors"]["p95"]["window_over_target_pct"] = None
proof("null_share", N, r); proof("null_share", P, rec(P))
r = rec(N, small); r["document"] = "sla-proof-2026-11-28.md"
proof("wrong_document", N, r); proof("wrong_document", P, rec(P))
proof("k6_fail", N, None, "FAIL"); proof("k6_fail", P, rec(P))
os.makedirs(os.path.join(tmp, "empty"))
PY

pass=0
fail=0

# check <case> <want-rc> <substring> [today] [override]
check() {
  local case="$1" want="$2" sub="$3" today="${4:-2026-12-01}" out rc
  out="$(SLA_PROOF_OVERRIDE_REASON="${5:-}" python3 "$GATE" --dir "$TMP/$case" \
    --max-age-days 45 --today "$today" 2>&1)"
  rc=$?
  if [ "$rc" -ne "$want" ]; then
    echo "FAIL: $case — exit $rc, want $want" >&2
    printf '%s\n' "$out" | sed 's/^/    /' >&2
    fail=$((fail + 1)); return
  fi
  if ! grep -qF -- "$sub" <<<"$out"; then
    echo "FAIL: $case — output missing '$sub'" >&2
    printf '%s\n' "$out" | sed 's/^/    /' >&2
    fail=$((fail + 1)); return
  fi
  echo "ok: $case → $rc"
  pass=$((pass + 1))
}

check proven                  0 'OK ('
check proven_norecord         0 'OK ('
check small_miss              3 'diagnostics-cursors p95 worst-run 204.8 ms > 200 ms bound, 0.151 % of the window over target'
check share_exact_1           3 'diagnostics-cursors p95 worst-run 260.0 ms'
check share_1_01              1 'for 1.010 % of the window (limit 1.0 %)'
check p99_miss                3 'price p99 worst-run 510.0 ms > 500 ms bound'
check p99_big                 1 'price p99 was over its 500 ms target for 2.000 %'
check avail_miss              1 'an availability miss always blocks'
check avail_and_latency       1 'an availability miss always blocks'
check repeat                  1 'diagnostics-cursors also missed in the preceding proof'
check repeat_avail            1 'diagnostics-cursors also missed in the preceding proof'
check different               3 'diagnostics-cursors p95 worst-run 204.8 ms'
check no_prev                 3 'diagnostics-cursors p95 worst-run 204.8 ms'
check prev_norecord_proven    3 'diagnostics-cursors p95 worst-run 204.8 ms'
check prev_norecord_notproven 1 'the endpoints it missed are unknown'
check prev_malformed          1 'is not readable JSON'
check missing_record          1 'has no machine-readable record'
check malformed               1 'is not readable JSON'
check unknown_schema          1 'schema_version 2; this gate reads 1'
check missing_row             1 'healthz has no p99 row'
check unclean                 1 'the measurement window is not clean'
check under_floor             1 'is under its floor'
check gapped                  1 'the series has 1 gap(s)'
check uncovered               1 'not measured across the window: healthz'
check unevaluated             1 'unevaluated cell(s): healthz p99'
check verdict_disagrees       1 'says PROVEN but its record says NOT PROVEN'
check verdict_disagrees_np    1 "records 'PROVEN' but its document says 'NOT PROVEN'"
check unaccounted             1 'says NOT PROVEN but its rows and window give PROVEN'
check pass_over_bound         1 'price p95 passes with a value over its bound'
check loosened_bound          1 'price p95 bound 300.0 is not the target'
check null_share              1 'has no share of the window over target'
check wrong_document          1 'names document'
check k6_fail                 1 'records Verdict: FAIL'
check empty                   1 'no '
check small_miss              1 'day(s) old (max 45)' 2027-01-14
check small_miss              3 'diagnostics-cursors p95' 2027-01-13
check proven                  1 'day(s) old' 2027-01-14 'ship it'
check missing_record          3 'SLA_PROOF_OVERRIDE_REASON: ship it' 2026-12-01 'ship it'
check share_1_01              3 'SLA_PROOF_OVERRIDE_REASON: ship it' 2026-12-01 'ship it'
check missing_record          1 'has no machine-readable record' 2026-12-01 '   '

# The committed proofs, read exactly as a release would read them.
mkdir -p "$TMP/real"
cp docs/operations/sla-proof-2026-11-22.md docs/operations/sla-proof-2026-11-22.json \
   docs/operations/sla-proof-2026-11-29.md docs/operations/sla-proof-2026-11-29.json "$TMP/real/"
check real 3 'diagnostics-cursors p95 worst-run 204.8 ms > 200 ms bound, 0.151 % of the window over target' 2026-11-30

# Every committed record agrees with its document: verdict line, digest, and
# each headline and share cell as the document prints it.
cat >"$TMP/agree.py" <<'PY'
import glob
import json
import re
import sys

bad = []
records = sorted(glob.glob(sys.argv[1] + "/sla-proof-*.json"))
if not records:
    bad.append("no committed sla-proof-*.json record")
for path in records:
    md = open(path[:-5] + ".md", encoding="utf-8").read()
    rec = json.load(open(path))
    verdict = re.search(r"^\*\*Verdict: (.*)\.\*\*$", md, re.M).group(1)
    digest = re.search(r"^digest: (\S+)$", md, re.M).group(1)
    if rec["verdict"] != verdict:
        bad.append("%s: verdict %r, document %r" % (path, rec["verdict"], verdict))
    if rec["document_digest"] != digest:
        bad.append("%s: digest differs from the document's" % path)

    def ms(v):
        return "n/a" if v is None else "%.1f ms" % v

    def pc(v):
        return "n/a" if v is None else "%.3f %%" % v

    def ok(b):
        return "PROVEN" if b else "NOT PROVEN"

    for ep, r in rec["endpoints"].items():
        a = r["availability"]
        head = "| %s | %s | %s | %s | %s | %s | %s |" % (
            ms(r["p95"]["worst_run_ms"]), ok(r["p95"]["pass"]),
            ms(r["p99"]["worst_run_ms"]), ok(r["p99"]["pass"]),
            pc(a["window_pct"]), ok(a["pass"]), pc(a["worst_run_pct"]))
        share = "| %s | %s | %s |" % (pc(r["p95"]["window_over_target_pct"]),
                                      pc(r["p99"]["window_over_target_pct"]),
                                      pc(a["window_below_target_pct"]))
        lines = [l for l in md.splitlines() if l.startswith("| `%s` |" % ep)]
        if len(lines) < 2 or not lines[0].endswith(head) or not lines[1].endswith(share):
            bad.append("%s: %s cells differ from the document" % (path, ep))
    if len([l for l in md.splitlines() if re.match(r"^\| `[^`]+` \| (\d+|n/a) \|", l)]) != len(rec["endpoints"]):
        bad.append("%s: endpoint count differs from the document" % path)
print("\n".join(bad))
sys.exit(1 if bad else 0)
PY
if out="$(python3 "$TMP/agree.py" docs/operations 2>&1)"; then
  echo "ok: every committed record agrees with its document"
  pass=$((pass + 1))
else
  echo "FAIL: a committed record disagrees with its document" >&2
  printf '%s\n' "$out" | sed 's/^/    /' >&2
  fail=$((fail + 1))
fi

echo
echo "sla-proof-release-gate-test: ${pass} passed, ${fail} failed"
[ "$fail" -eq 0 ] || exit 1
