#!/usr/bin/env python3
"""sla-proof-release-gate.py — cut-release.sh step 5b: may a release be cut on
the newest weekly SLA proof?

Reads docs/operations/sla-proof-YYYY-MM-DD.md (its verdict line only) and the
machine-readable record beside it, sla-proof-YYYY-MM-DD.json, written by
scripts/ops/sla-proof-from-probe.sh. It never reads the document's tables.

The proof's verdict is not changed here; only how a release reads it:
  - no proof, or the newest older than --max-age-days: BLOCK (no override).
  - verdict PROVEN: PASS.
  - verdict NOT PROVEN: PASS WITH WARNING only when the record accounts for the
    whole verdict and every condition holds:
      a. every availability row passes;
      b. every missed latency row (p95 or p99) was over its target for at most
         1.0 % of the window;
      c. the preceding proof is the older one whose window ends within 1 hour
         of this window's start; it must exist with a valid record whenever
         any older proof exists (no older proof at all: nothing repeats), list
         the same endpoints, and show no miss on an endpoint that misses here;
      d. the window is clean (coverage at or above the proof's own floor, no
         series gap, liveness bounds held, no unevaluated or uncovered cell);
      e. the record is present, schema-versioned, internally consistent (every
         number finite, every share in [0, 100]), agrees with the document's
         verdict and digest lines, and its missed rows are the only cause.
    Anything else BLOCKs.
  - a BLOCK on the verdict passes with a warning when SLA_PROOF_OVERRIDE_REASON
    is non-blank; the reason is echoed.

Exit codes: 0 PASS, 3 PASS WITH WARNING, 1 BLOCK (2 is argparse's usage error).
"""
import argparse
import datetime
import json
import math
import os
import re
import sys

SCHEMA_VERSION = 1
MAX_MISS_SHARE_PCT = 1.0
LATENCY_ROWS = ("p95", "p99")
PROOF_RE = re.compile(r"^sla-proof-(\d{4}-\d{2}-\d{2})\.md$")
VERDICT_RE = re.compile(r"^\*\*Verdict: (.*)\.\*\*$")
DIGEST_RE = re.compile(r"^digest: (sha256:[0-9a-f]+)$")
TS_FORMAT = "%Y-%m-%dT%H:%M:%SZ"
# Back-to-back weekly windows: the preceding proof ends where this one starts.
MAX_WINDOW_JOIN = datetime.timedelta(hours=1)

PASS, WARN, BLOCK = 0, 3, 1


class Unaccounted(Exception):
    """The record cannot account for the verdict; the gate fails closed."""


def verdict_line(md_path):
    with open(md_path, encoding="utf-8") as fh:
        for line in fh:
            m = VERDICT_RE.match(line.rstrip("\n"))
            if m:
                return m.group(1)
    return None


def digest_line(md_path):
    with open(md_path, encoding="utf-8") as fh:
        for line in fh:
            m = DIGEST_RE.match(line.rstrip("\n"))
            if m:
                return m.group(1)
    return None


def is_num(v):
    # json.load accepts NaN, Infinity and 1e400; none of them is a measurement.
    return isinstance(v, (int, float)) and not isinstance(v, bool) and math.isfinite(v)


def is_share(v):
    return v is None or (is_num(v) and 0.0 <= v <= 100.0)


def parse_ts(v):
    try:
        return datetime.datetime.strptime(v, TS_FORMAT)
    except (TypeError, ValueError):
        return None


def need(cond, msg):
    if not cond:
        raise Unaccounted(msg)


def load_record(md_path):
    """The validated record beside md_path, or None when there is none."""
    json_path = md_path[:-len(".md")] + ".json"
    if not os.path.exists(json_path):
        return None
    name = os.path.basename(json_path)
    try:
        with open(json_path, encoding="utf-8") as fh:
            rec = json.load(fh)
    except (OSError, ValueError) as exc:
        raise Unaccounted("%s is not readable JSON (%s)" % (name, exc))
    need(isinstance(rec, dict), "%s is not a JSON object" % name)
    need(rec.get("schema_version") == SCHEMA_VERSION,
         "%s has schema_version %r; this gate reads %d"
         % (name, rec.get("schema_version"), SCHEMA_VERSION))
    need(rec.get("document") == os.path.basename(md_path),
         "%s names document %r, not %s"
         % (name, rec.get("document"), os.path.basename(md_path)))
    need(rec.get("verdict") in ("PROVEN", "NOT PROVEN"),
         "%s has verdict %r" % (name, rec.get("verdict")))
    doc_digest = digest_line(md_path)
    need(doc_digest is not None, "%s has no digest line" % os.path.basename(md_path))
    need(rec.get("document_digest") == doc_digest,
         "%s document_digest %r is not its document's %s"
         % (name, rec.get("document_digest"), doc_digest))

    targets = rec.get("targets")
    need(isinstance(targets, dict)
         and all(is_num(targets.get(k)) for k in ("p95_ms", "p99_ms", "availability_pct")),
         "%s has no numeric targets" % name)

    win = rec.get("window")
    need(isinstance(win, dict), "%s has no window" % name)
    need(isinstance(win.get("clean"), bool), "%s window.clean is not a boolean" % name)
    start, end = parse_ts(win.get("start")), parse_ts(win.get("end"))
    need(start is not None and end is not None and start < end,
         "%s window start/end %r/%r are not two ordered %s times"
         % (name, win.get("start"), win.get("end"), TS_FORMAT))
    need(is_num(win.get("coverage")) and is_num(win.get("min_coverage")),
         "%s window coverage or its floor is not a number" % name)
    need(isinstance(win.get("series_gaps"), int) and not isinstance(win.get("series_gaps"), bool),
         "%s window.series_gaps is not an integer" % name)
    for key in ("unevaluated", "uncovered"):
        need(isinstance(rec.get(key), list), "%s %s is not a list" % (name, key))

    eps = rec.get("endpoints")
    need(isinstance(eps, dict) and eps, "%s has no endpoints" % name)
    bounds = {"p95": targets["p95_ms"], "p99": targets["p99_ms"]}
    for ep, rows in eps.items():
        need(isinstance(rows, dict), "%s endpoint %s is not an object" % (name, ep))
        for fam in LATENCY_ROWS:
            row = rows.get(fam)
            need(isinstance(row, dict), "%s %s has no %s row" % (name, ep, fam))
            val, bound, ok = row.get("worst_run_ms"), row.get("bound_ms"), row.get("pass")
            share = row.get("window_over_target_pct")
            need(val is None or is_num(val), "%s %s %s worst_run_ms is not a number" % (name, ep, fam))
            need(is_share(share), "%s %s %s window_over_target_pct is not a finite "
                 "percentage in [0, 100]" % (name, ep, fam))
            need(bound == bounds[fam], "%s %s %s bound %r is not the target %r"
                 % (name, ep, fam, bound, bounds[fam]))
            need(isinstance(ok, bool), "%s %s %s pass is not a boolean" % (name, ep, fam))
            need(not ok or (val is not None and val <= bound),
                 "%s %s %s passes with a value over its bound" % (name, ep, fam))
        row = rows.get("availability")
        need(isinstance(row, dict), "%s %s has no availability row" % (name, ep))
        val, bound, ok = row.get("window_pct"), row.get("bound_pct"), row.get("pass")
        need(val is None or is_num(val), "%s %s availability window_pct is not a number" % (name, ep))
        need(is_share(row.get("window_below_target_pct")),
             "%s %s availability window_below_target_pct is not a finite percentage in [0, 100]"
             % (name, ep))
        need(bound == targets["availability_pct"],
             "%s %s availability bound %r is not the target" % (name, ep, bound))
        need(isinstance(ok, bool), "%s %s availability pass is not a boolean" % (name, ep))
        need(not ok or (val is not None and val >= bound),
             "%s %s availability passes with a value under its bound" % (name, ep))

    misses = missed_rows(rec)
    clean = (win["clean"] and win["coverage"] >= win["min_coverage"]
             and win["series_gaps"] == 0 and not rec["unevaluated"] and not rec["uncovered"])
    want = "PROVEN" if (clean and not misses) else "NOT PROVEN"
    need(rec["verdict"] == want,
         "%s says %s but its rows and window give %s" % (name, rec["verdict"], want))
    return rec


def missed_rows(rec):
    return [(ep, fam, rows[fam]) for ep, rows in sorted(rec["endpoints"].items())
            for fam in LATENCY_ROWS + ("availability",) if not rows[fam]["pass"]]


def preceding(rec, older):
    """(path, record) of the older proof whose window ends where rec's starts.

    None when there is no older proof at all; Unaccounted when older proofs
    exist but none has a valid record whose window joins this one.
    """
    if not older:
        return None
    start = parse_ts(rec["window"]["start"])
    for path in reversed(older):
        try:
            prev = load_record(path)
        except Unaccounted:
            continue
        if prev is not None and abs(start - parse_ts(prev["window"]["end"])) <= MAX_WINDOW_JOIN:
            return path, prev
    raise Unaccounted("%s: no older proof has a valid record whose window ends within %s of "
                      "this window's start %s, so a repeated miss cannot be ruled out"
                      % (rec["document"], MAX_WINDOW_JOIN, rec["window"]["start"]))


def tolerated(md_path, older):
    """Warning lines for a NOT PROVEN proof the release may ship on."""
    name = os.path.basename(md_path)
    rec = load_record(md_path)
    need(rec is not None, "%s has no machine-readable record (%s)"
         % (name, os.path.basename(md_path)[:-3] + ".json"))
    need(rec["verdict"] == verdict_line(md_path),
         "%s records %r but its document says %r" % (name, rec["verdict"], verdict_line(md_path)))
    need(rec["verdict"] == "NOT PROVEN", "%s is not NOT PROVEN" % name)

    win = rec["window"]
    need(win["clean"], "%s: the measurement window is not clean" % name)
    need(win["coverage"] >= win["min_coverage"], "%s: window coverage %.4f is under its floor %.4f"
         % (name, win["coverage"], win["min_coverage"]))
    need(win["series_gaps"] == 0, "%s: the series has %d gap(s)" % (name, win["series_gaps"]))
    need(not rec["unevaluated"], "%s: unevaluated cell(s): %s" % (name, ", ".join(map(str, rec["unevaluated"]))))
    need(not rec["uncovered"], "%s: endpoint(s) not measured across the window: %s"
         % (name, ", ".join(map(str, rec["uncovered"]))))

    misses = missed_rows(rec)
    need(misses, "%s is NOT PROVEN but names no missed row" % name)
    lines = []
    for ep, fam, row in misses:
        if fam == "availability":
            raise Unaccounted("%s: %s availability %s is under %s %% (an availability miss "
                              "always blocks)" % (name, ep, row["window_pct"], row["bound_pct"]))
        share = row["window_over_target_pct"]
        need(row["worst_run_ms"] is not None, "%s: %s %s has no worst-run value" % (name, ep, fam))
        need(share is not None, "%s: %s %s has no share of the window over target" % (name, ep, fam))
        need(share <= MAX_MISS_SHARE_PCT,
             "%s: %s %s was over its %g ms target for %.3f %% of the window (limit %.1f %%)"
             % (name, ep, fam, row["bound_ms"], share, MAX_MISS_SHARE_PCT))
        lines.append("%s %s worst-run %.1f ms > %g ms bound, %.3f %% of the window over target"
                     % (ep, fam, row["worst_run_ms"], row["bound_ms"], share))

    found = preceding(rec, older)
    if found is not None:
        prev_path, prev = found
        prev_name = os.path.basename(prev_path)
        need(set(prev["endpoints"]) == set(rec["endpoints"]),
             "%s: its endpoints differ from the preceding proof %s (%s), so a repeated miss "
             "cannot be ruled out" % (name, prev_name, ", ".join(
                 sorted(set(prev["endpoints"]) ^ set(rec["endpoints"])))))
        repeat = sorted({ep for ep, _, _ in misses} & {ep for ep, _, _ in missed_rows(prev)})
        need(not repeat, "%s: %s also missed in the preceding proof %s"
             % (name, ", ".join(repeat), prev_name))
    return lines


def main(argv):
    ap = argparse.ArgumentParser(description=__doc__.split("\n")[0])
    ap.add_argument("--dir", default="docs/operations")
    ap.add_argument("--max-age-days", type=int, default=45)
    ap.add_argument("--today", help="YYYY-MM-DD (UTC); defaults to the current date")
    args = ap.parse_args(argv)

    proofs = sorted((m.group(1), os.path.join(args.dir, f))
                    for f in os.listdir(args.dir) for m in [PROOF_RE.match(f)] if m)
    if not proofs:
        print("ERR: no %s/sla-proof-<YYYY-MM-DD>.md report found; cut one first "
              "(docs/operations/sla-proof-procedure.md)." % args.dir, file=sys.stderr)
        return BLOCK
    date, newest = proofs[-1]
    older = [path for _, path in proofs[:-1]]
    try:
        today = (datetime.date.fromisoformat(args.today) if args.today
                 else datetime.datetime.now(datetime.timezone.utc).date())
        age = (today - datetime.date.fromisoformat(date)).days
    except ValueError as exc:
        print("ERR: %s has an unparseable date (%s)." % (newest, exc), file=sys.stderr)
        return BLOCK
    if age > args.max_age_days:
        print("ERR: newest SLA proof %s is %d day(s) old (max %d); cut a fresh one first."
              % (newest, age, args.max_age_days), file=sys.stderr)
        return BLOCK

    verdict = verdict_line(newest)
    try:
        if verdict == "PROVEN":
            rec = load_record(newest)
            need(rec is None or rec["verdict"] == "PROVEN",
                 "%s says PROVEN but its record says %s" % (newest, rec and rec["verdict"]))
            print("  OK (%s, %dd old)" % (newest, age))
            return PASS
        lines = tolerated(newest, older)
        for line in lines:
            print("WARN: newest SLA proof %s is NOT PROVEN; shipping on a tolerated miss: %s"
                  % (newest, line), file=sys.stderr)
        print("  OK with warning (%s, %dd old)" % (newest, age))
        return WARN
    except Unaccounted as exc:
        reason = str(exc)
    except (KeyError, TypeError, ValueError, OverflowError, OSError) as exc:
        # A shape the validation above did not anticipate still refuses, readably.
        reason = "the proof could not be evaluated (%s: %s)" % (type(exc).__name__, exc)

    override = os.environ.get("SLA_PROOF_OVERRIDE_REASON", "")
    if override.strip():
        print("WARN: newest SLA proof %s records Verdict: %s (%s); cutting anyway under "
              "SLA_PROOF_OVERRIDE_REASON: %s" % (newest, verdict or "<none>", reason, override),
              file=sys.stderr)
        return WARN
    shown = verdict if verdict == "PROVEN" else "%s, not PROVEN" % (verdict or "<none>")
    print("ERR: newest SLA proof %s records Verdict: %s, and the release gate cannot "
          "tolerate it: %s. Fix it and cut a fresh proof, or set "
          "SLA_PROOF_OVERRIDE_REASON='<why this release ships anyway>' "
          "(docs/operations/sla-proof-procedure.md)." % (newest, shown, reason),
          file=sys.stderr)
    return BLOCK


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
