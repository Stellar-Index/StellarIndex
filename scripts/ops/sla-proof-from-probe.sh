#!/usr/bin/env bash
# sla-proof-from-probe.sh — render the dated SLA proof report from the
# stellarindex-sla-probe series already in r1's Prometheus, instead of from a k6
# load run against a target that does not exist.
#
# WHY. The weekly SLA proof had one source: a k6 soak against
# K6_TARGET_STAGING, a secret deliberately unset. The scenarios refuse a
# production target by design (test/load/scenarios/lib/env.js) and the canonical
# scenario is a 300 rps / 10 min soak, so aiming it at the single production host
# was never on the table. k6-weekly.yml's own header offered two ways out,
# "provision a production-shaped target, or retire this workflow".
#
# The third source: stellarindex-sla-probe fires every 15 minutes on r1, writes
# per-endpoint p50/p95/p99, availability, freshness and sample counts into
# node_exporter's textfile collector, and Prometheus scrapes them at 15 s for as
# long as its retention holds: a continuous measurement of served latency across
# ten endpoints. It is NOT a load test; this script renders it as proof of
# exactly what it measured and nothing more.
#
# THE RULE, unchanged from scripts/ci/render-sla-proof.sh: an unlabelled number
# is not evidence. The report is refused outright (rc 2, nothing written) unless
# the run can name its own provenance and the series carry the numbers the claim
# is about. A run that cannot produce evidence fails loudly and never publishes a
# partial report that reads as a pass.
#
# THE WEEKLY FIGURE. Percentiles do not average. The probe exports one
# p50/p95/p99 PER RUN, never the samples, so the population percentile for the
# week is not recoverable and is not computed. What is published is a bound that
# is exactly true:
#
#   the pooled p95 over the window <= max(per-run p95)
#
# because every run has at least 95 % of its own samples at or below its own
# p95, so pooling keeps at least 95 % at or below the largest of them, for any
# run sizes. The bound is one-directional and the report says so: a max under the
# target PROVES it held; a max over it proves only that the bound is
# uninformative, never that the target was missed. Nothing averages a percentile
# or rolls percentiles up across endpoints.
#
# Usage:
#   sla-proof-from-probe.sh [--prom-url URL] [--window 7d] [--host NAME]
#                           [--out-dir DIR] [--extract-out FILE]
#   sla-proof-from-probe.sh --extract FILE [--out-dir DIR]
#
# Two modes, one renderer. FETCH mode queries Prometheus, builds a
# self-contained extract of every series read, and renders it. --extract mode
# renders a saved extract with no network, which is how
# scripts/ops/sla-proof-from-probe-test.sh exercises every refusal path on a PR.
#
# The filename is DERIVED from the last sample in the effective window, never
# passed in: a name that disagrees with the window measured is the mislabelling
# this script exists to prevent. The written path is the last line of stdout.
# Beside it goes sla-proof-<YYYY-MM-DD>.json, the schema-versioned record of the
# same verdict, rows and window that scripts/ci/sla-proof-release-gate.py reads.
#
# Required provenance (environment variables, every one non-empty; none is
# recoverable from the series, and the numbers are meaningless without each):
#   SLA_PROOF_PROBE_TARGET       base URL the probe requests. The report
#                                DERIVES its network-path caveat from this: a
#                                loopback target excludes TLS, the reverse
#                                proxy and any CDN, and the report says which.
#   SLA_PROOF_PROBE_CONCURRENCY  the probe's -concurrency: the load condition
#                                NOT exercised, the difference between a
#                                latency measurement and a latency claim.
#   SLA_PROOF_COMMIT             the commit/release the measured API served.
#
# Optional provenance:
#   SLA_PROOF_RUN_URL   CI run permalink (recorded as a local run if unset)
#   SLA_PROOF_NOTE      free text appended to "Notes / caveats"
#
# Exit codes — the workflow branches on all three (a contract, mirroring
# render-sla-proof.sh's):
#   0  PASS     report written; every per-endpoint bound held across a
#               window with no gaps.
#   1  FAIL     report written; a bound did not hold, a headline cell could not
#               be evaluated (no finite value for that endpoint in that family;
#               an unmeasured cell is not a pass), or the window has gaps that
#               stop it proving anything. Still evidence: a failing proof is a
#               real measurement and must be retained, but the run is red.
#   2  REFUSED  nothing written: the inputs cannot support a labelled claim
#               (Prometheus unreachable, headline series absent, provenance
#               missing, more than one host in the data, effective window below
#               the floor, credential in the target URL).
set -euo pipefail

cd "$(dirname "$0")/../.."

usage() {
  cat >&2 <<'EOF'
usage: sla-proof-from-probe.sh [--prom-url URL] [--window 7d] [--host NAME]
                               [--out-dir DIR] [--extract-out FILE]
                               [--min-window 24h] [--min-coverage 0.95]
                               [--max-no-pass-sec 1800]
                               [--max-unit-failed-frac 0.05]
       sla-proof-from-probe.sh --extract FILE [--out-dir DIR]

Renders docs/operations/sla-proof-<YYYY-MM-DD>.md from the
stellarindex_sla_probe_* series in a Prometheus. The date comes from the
last sample inside the effective window. See the header of this script
for the required provenance env vars.
EOF
}

PROM_URL="${SLA_PROOF_PROM_URL:-http://127.0.0.1:9090}"
WINDOW="7d"
HOST=""
OUT_DIR="docs/operations"
EXTRACT_IN=""
EXTRACT_OUT=""
MIN_WINDOW="24h"
MIN_COVERAGE="0.95"
# A dead probe (masked by a textfile collector re-serving its last file) leaves
# the scrape series continuous, so coverage alone cannot catch it.
# no_pass_max_sec / unit_failed_frac are the liveness facts that do; see the
# window_clean fold below.
MAX_NO_PASS_SEC="1800"
MAX_UNIT_FAILED_FRAC="0.05"

while [ $# -gt 0 ]; do
  case "$1" in
    --prom-url)     PROM_URL="${2:-}"; shift 2 ;;
    --window)       WINDOW="${2:-}"; shift 2 ;;
    --host)         HOST="${2:-}"; shift 2 ;;
    --out-dir)      OUT_DIR="${2:-}"; shift 2 ;;
    --extract)      EXTRACT_IN="${2:-}"; shift 2 ;;
    --extract-out)  EXTRACT_OUT="${2:-}"; shift 2 ;;
    --min-window)   MIN_WINDOW="${2:-}"; shift 2 ;;
    --min-coverage) MIN_COVERAGE="${2:-}"; shift 2 ;;
    --max-no-pass-sec)       MAX_NO_PASS_SEC="${2:-}"; shift 2 ;;
    --max-unit-failed-frac)  MAX_UNIT_FAILED_FRAC="${2:-}"; shift 2 ;;
    -h|--help)      usage; exit 0 ;;
    *) echo "sla-proof-from-probe: unknown argument '$1'" >&2; usage; exit 2 ;;
  esac
done

if [ -n "$EXTRACT_IN" ] && [ ! -s "$EXTRACT_IN" ]; then
  cat >&2 <<EOF
sla-proof-from-probe: REFUSED (rc=2) — the extract '${EXTRACT_IN}' is
  missing or empty, so this run read nothing. A run that cannot produce
  evidence must fail; it must not publish a report.
EOF
  exit 2
fi

# ── Provenance gate ─────────────────────────────────────────────────────
# Every field answers "against what, under what load, at which commit"; a report
# missing any is a number without a claim attached.
missing=""
for v in SLA_PROOF_PROBE_TARGET SLA_PROOF_PROBE_CONCURRENCY SLA_PROOF_COMMIT; do
  if [ -z "${!v:-}" ]; then
    missing="${missing:+${missing} }${v}"
  fi
done
if [ -n "$missing" ]; then
  cat >&2 <<EOF
sla-proof-from-probe: REFUSED (rc=2) — unset provenance: ${missing}.
  An SLA proof states what was measured, against what, under which load
  condition and at which commit. None of those is recoverable from the
  Prometheus series, so without them the numbers are unattributable and
  no report is written.
EOF
  exit 2
fi

# A committed report is public and records the probe target verbatim, so a URL
# with userinfo would publish a credential. Refuse rather than silently strip.
case "$SLA_PROOF_PROBE_TARGET" in
  *"@"*)
    cat >&2 <<'EOF'
sla-proof-from-probe: REFUSED (rc=2) — SLA_PROOF_PROBE_TARGET contains
  userinfo ("user:pass@host"). The proof report is committed to a public
  repo and records the target verbatim. Pass a credential-free URL; the
  probe's key travels in STELLARINDEX_PROBE_API_KEY, never in the target.
EOF
    exit 2 ;;
esac

mkdir -p "$OUT_DIR"

export SLA_PROBE_PROM_URL="$PROM_URL"
export SLA_PROBE_WINDOW="$WINDOW"
export SLA_PROBE_HOST="$HOST"
export SLA_PROBE_OUT_DIR="$OUT_DIR"
export SLA_PROBE_EXTRACT_IN="$EXTRACT_IN"
export SLA_PROBE_EXTRACT_OUT="$EXTRACT_OUT"
export SLA_PROBE_MIN_WINDOW="$MIN_WINDOW"
export SLA_PROBE_MIN_COVERAGE="$MIN_COVERAGE"
export SLA_PROBE_MAX_NO_PASS_SEC="$MAX_NO_PASS_SEC"
export SLA_PROBE_MAX_UNIT_FAILED_FRAC="$MAX_UNIT_FAILED_FRAC"

# Export explicitly so the renderer sees them however the caller set them
# (exported, inline, or plain wrapper variables).
export SLA_PROOF_PROBE_TARGET SLA_PROOF_PROBE_CONCURRENCY SLA_PROOF_COMMIT
export SLA_PROOF_RUN_URL="${SLA_PROOF_RUN_URL:-}"
export SLA_PROOF_NOTE="${SLA_PROOF_NOTE:-}"

set +e
python3 - <<'PY'
import hashlib
import json
import math
import os
import re
import sys
import time
import urllib.error
import urllib.parse
import urllib.request

REFUSED = 2

# Targets. 200 / 500 ms and 99.9 % are what ADR-0009 states as the
# headline service SLA and what the probe's own verdict and
# deploy/monitoring/rules/sla-probe.yml already assert, so they are the
# bound this report gates on. ADR-0009's per-endpoint table is tighter
# for the smoke endpoints and silent on the catalogue ones; the rendered
# report says so rather than quietly inventing a bar.
P95_TARGET_MS = 200.0
P99_TARGET_MS = 500.0
AVAILABILITY_TARGET_PCT = 99.9

# Freshness bounds, from cmd/stellarindex-sla-probe/main.go. /price serves
# the ADR-0015 closed bucket and is structurally 30-150 s old by design;
# the 30 s pricing SLA is served and measured on /price/tip.
FRESHNESS_TARGET_SEC = {"price": 150.0, "price-tip": 30.0}

HTTP_TIMEOUT = 120


def refuse(msg):
    sys.stderr.write("sla-proof-from-probe: REFUSED (rc=2) — %s\n" % msg)
    sys.exit(REFUSED)


def parse_duration(text, what):
    """promql-style duration -> seconds. Deliberately strict."""
    m = re.fullmatch(r"(\d+)(s|m|h|d|w)", (text or "").strip())
    if not m:
        refuse("%s='%s' is not a promql duration (e.g. 90m, 24h, 7d, 2w)."
               % (what, text))
    mult = {"s": 1, "m": 60, "h": 3600, "d": 86400, "w": 604800}[m.group(2)]
    secs = int(m.group(1)) * mult
    if secs <= 0:
        refuse("%s='%s' is not a positive duration." % (what, text))
    return secs


def human_duration(secs):
    secs = int(round(secs))
    days, rem = divmod(secs, 86400)
    hours, rem = divmod(rem, 3600)
    mins = rem // 60
    parts = []
    if days:
        parts.append("%dd" % days)
    if hours:
        parts.append("%dh" % hours)
    if mins and not days:
        parts.append("%dm" % mins)
    return " ".join(parts) or "%ds" % secs


def iso(ts):
    return time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime(ts))


# ── Transport ───────────────────────────────────────────────────────────
class Prom(object):
    def __init__(self, base):
        self.base = base.rstrip("/")

    def call(self, path, params):
        url = "%s/api/v1/%s?%s" % (self.base, path, urllib.parse.urlencode(params))
        try:
            with urllib.request.urlopen(url, timeout=HTTP_TIMEOUT) as fh:
                doc = json.loads(fh.read().decode("utf-8"))
        except urllib.error.HTTPError as exc:
            refuse("Prometheus at %s answered HTTP %s for %s. Nothing was "
                   "written." % (self.base, exc.code, path))
        except (urllib.error.URLError, OSError) as exc:
            refuse("Prometheus at %s is unreachable (%s). A proof cannot be "
                   "rendered from series that could not be read, and a "
                   "half-read window must never be published as a whole one."
                   % (self.base, exc))
        except ValueError as exc:
            refuse("Prometheus at %s did not answer JSON (%s)." % (self.base, exc))
        if doc.get("status") != "success":
            refuse("Prometheus rejected a query: %s %s"
                   % (doc.get("errorType"), doc.get("error")))
        return doc["data"]


# ── Fetch ───────────────────────────────────────────────────────────────
PROBE_METRICS = (
    "stellarindex_sla_probe_latency_ms",
    "stellarindex_sla_probe_availability_pct",
    "stellarindex_sla_probe_samples",
)


def selector(metric, host, extra=""):
    parts = []
    if host:
        parts.append('host="%s"' % host)
    if extra:
        parts.append(extra)
    return "%s{%s}" % (metric, ",".join(parts))


def build_extract(prom_url, window_text, host):
    prom = Prom(prom_url)
    window_secs = parse_duration(window_text, "--window")
    queried_at = time.time()

    lat = selector("stellarindex_sla_probe_latency_ms", host, 'quantile="0.95"')
    # The coverage clock. Latency is published only for runs with a
    # successful response, so a probe-recorded outage leaves a hole in it;
    # run_duration_seconds is written by every run, pass or fail.
    beat = selector("stellarindex_sla_probe_run_duration_seconds", host)

    # Pass 1 — where does the data actually START and END? Prometheus'
    # retention here is the 15-day default (retention.time is 0s, which
    # means "use the default", not "unbounded"), and the unit has been
    # restarted, so a 7-day window is not a fact to assume. The effective
    # window is measured, and every aggregate below is then evaluated
    # over the effective window rather than the requested one — otherwise
    # the report's own label would describe a range its numbers do not
    # cover.
    step = max(300, int(window_secs / 2000) + 1)
    data = prom.call("query_range", {
        "query": beat,
        "start": "%.3f" % (queried_at - window_secs),
        "end": "%.3f" % queried_at,
        "step": "%ds" % step,
    })
    series = data.get("result") or []
    if not series:
        refuse("no %s samples exist in the last %s at %s. The probe series "
               "this report is made of are absent, so there is nothing to "
               "prove and nothing is written."
               % (beat, window_text, prom_url))

    stamps = sorted({float(ts) for s in series for ts, _ in s["values"]})
    first_ts, last_ts = stamps[0], stamps[-1]

    # Series gaps: every run writes this series and the textfile collector
    # holds the last probe output until the next run rewrites it, so a
    # hole in it means scraping stopped, not that the probe did or that
    # the API was down. Probe outages are measured separately, below.
    gaps = []
    for a, b in zip(stamps, stamps[1:]):
        if b - a > 2 * step:
            gaps.append({"after": a, "seconds": b - a})

    eff_secs = max(int(round(last_ts - first_ts)), step)
    rng = "%ds" % eff_secs

    def q(expr):
        return prom.call("query", {"query": expr, "time": "%.3f" % last_ts}).get("result") or []

    # Subquery resolution. Every fraction-of-window and weighted figure
    # below is a subquery, and its step decides what "a sample" means.
    # Measured from the last hour of the series itself rather than
    # assumed, so a re-tuned scrape interval does not silently re-weight
    # the arithmetic.
    got = q("count_over_time(%s[1h])" % beat)
    try:
        per_hour = float((got[0].get("value") or [None, None])[1])
    except (IndexError, TypeError, ValueError):
        per_hour = 0.0
    sub_step = int(round(3600.0 / per_hour)) if per_hour > 0 else 15
    sub_step = max(sub_step, 1)

    lat_all = selector("stellarindex_sla_probe_latency_ms", host)
    avail = selector("stellarindex_sla_probe_availability_pct", host)
    samples = selector("stellarindex_sla_probe_samples", host)
    fresh = selector("stellarindex_sla_probe_freshness_sec", host)
    lastpass = selector("stellarindex_sla_probe_last_pass_timestamp", host)
    failed = selector("stellarindex_sla_probe_unit_failed", host)
    verinfo = selector("stellarindex_binary_version_info", host,
                       'binary="stellarindex-api"')

    queries = {
        # Bounds. max/min are immune to how many scrapes each run is held
        # for; the descriptive quantiles below are not, and say so.
        "p50_max": "max_over_time(%s[%s])" % (
            selector("stellarindex_sla_probe_latency_ms", host, 'quantile="0.5"'), rng),
        "p95_max": "max_over_time(%s[%s])" % (lat, rng),
        "p99_max": "max_over_time(%s[%s])" % (
            selector("stellarindex_sla_probe_latency_ms", host, 'quantile="0.99"'), rng),
        "p95_min": "min_over_time(%s[%s])" % (lat, rng),
        "p95_typ": "quantile_over_time(0.5, %s[%s])" % (lat, rng),
        "p99_typ": "quantile_over_time(0.5, %s[%s])" % (
            selector("stellarindex_sla_probe_latency_ms", host, 'quantile="0.99"'), rng),
        "p95_over_frac": "avg_over_time((%s > bool %g)[%s:%ds])"
                         % (lat, P95_TARGET_MS, rng, sub_step),
        "p99_over_frac": "avg_over_time((%s > bool %g)[%s:%ds])"
                         % (selector("stellarindex_sla_probe_latency_ms", host,
                                     'quantile="0.99"'), P99_TARGET_MS, rng, sub_step),
        "avail_min": "min_over_time(%s[%s])" % (avail, rng),
        # Availability is a RATIO over the window, not a percentile, so
        # unlike the latency rows it is estimated rather than bounded —
        # see the method note in the rendered report. Each run weighs the
        # wall-clock time its result stood, NOT its request count: an
        # outage or a hang collapses the count, so count-weighting gives
        # exactly the bad runs the least say (a zero-sample run, none).
        "avail_time_weighted": "avg_over_time((%s)[%s:%ds])"
                               % (avail, rng, sub_step),
        "avail_under_frac": "avg_over_time((%s < bool %g)[%s:%ds])"
                            % (avail, AVAILABILITY_TARGET_PCT, rng, sub_step),
        "samples_avg": "avg_over_time(%s[%s])" % (samples, rng),
        "samples_min": "min_over_time(%s[%s])" % (samples, rng),
        "samples_max": "max_over_time(%s[%s])" % (samples, rng),
        "scrape_count": "count_over_time(%s[%s])" % (beat, rng),
        # Coverage per endpoint. The beat has no endpoint label, and every
        # aggregate above describes only the samples that exist, so an
        # endpoint whose series spans two hours of the week would
        # otherwise be judged on those two hours under the week's label.
        # Availability is the family every run writes for every endpoint.
        "endpoint_scrape_count": "count_over_time(%s[%s])" % (avail, rng),
        "scrape_count_1h": "count_over_time(%s[1h])" % beat,
        "fresh_max": "max_over_time(%s[%s])" % (fresh, rng),
        "fresh_typ": "quantile_over_time(0.5, %s[%s])" % (fresh, rng),
        "passing_runs": "changes(%s[%s])" % (lastpass, rng),
        "pass_present": "count_over_time(%s[%s])" % (lastpass, rng),
        "no_pass_max_sec": "max_over_time((time() - %s)[%s:%ds])"
                           % (lastpass, rng, sub_step),
        "unit_failed_frac": "avg_over_time(%s[%s])" % (failed, rng),
        "run_duration_max": "max_over_time(%s[%s])" % (beat, rng),
        "run_duration_min": "min_over_time(%s[%s])" % (beat, rng),
        "api_versions": "count by (version) (count_over_time(%s[%s]))" % (verinfo, rng),
    }

    return {
        "extract_version": 2,
        "generator": "scripts/ops/sla-proof-from-probe.sh",
        "prom_url": prom_url,
        "host_filter": host,
        "window_requested": window_text,
        "window_requested_seconds": window_secs,
        "queried_at": queried_at,
        "first_sample": first_ts,
        "last_sample": last_ts,
        "effective_seconds": eff_secs,
        "range_step_seconds": step,
        "subquery_step_seconds": sub_step,
        "series_gaps": gaps,
        "queries": queries,
        "series": {name: q(expr) for name, expr in sorted(queries.items())},
    }


# ── Read the inputs ─────────────────────────────────────────────────────
extract_in = os.environ.get("SLA_PROBE_EXTRACT_IN", "")
if extract_in:
    try:
        with open(extract_in) as fh:
            ex = json.load(fh)
    except (OSError, ValueError) as exc:
        refuse("the extract %s is not readable JSON (%s). Nothing was "
               "written." % (extract_in, exc))
    if not isinstance(ex, dict) or "series" not in ex:
        refuse("the extract %s carries no `series` object — it is not an "
               "extract this renderer produced." % extract_in)
    extract_source = "re-rendered from %s" % extract_in
else:
    ex = build_extract(os.environ["SLA_PROBE_PROM_URL"],
                       os.environ["SLA_PROBE_WINDOW"],
                       os.environ["SLA_PROBE_HOST"])
    extract_source = "read live from %s" % ex["prom_url"]

series = ex.get("series") or {}
if not isinstance(series, dict):
    refuse("the extract's `series` is not an object.")

# --host narrows the render in BOTH modes. In fetch mode the queries
# already carried the matcher and this is a no-op; in --extract mode it is
# the only place it can be applied, and without it a saved multi-host
# extract could never be rendered at all.
host_arg = os.environ.get("SLA_PROBE_HOST", "").strip()
if host_arg:
    for name, got in list(series.items()):
        if not isinstance(got, list):
            continue
        series[name] = [
            r for r in got
            if (r.get("metric") or {}).get("host", host_arg) == host_arg
        ]
    ex["host_filter"] = host_arg


def rows(name):
    got = series.get(name)
    return got if isinstance(got, list) else []


def by_endpoint(name):
    out = {}
    seen = set()
    for r in rows(name):
        ep = (r.get("metric") or {}).get("endpoint")
        # Keeping the last row would let a passing series overwrite a breaching one.
        if ep in seen:
            refuse("%s carries more than one series for endpoint %r (a second "
                   "-pair, or a label that changed mid-window). One table row "
                   "cannot describe both; narrow the probe or the window."
                   % (name, ep))
        seen.add(ep)
        try:
            out[ep] = float((r.get("value") or [None, None])[1])
        except (TypeError, ValueError):
            continue
    return out


def scalar(name, default=None):
    # A host-level series must be one row. Extracts whose beat was a
    # per-endpoint family carry one row per endpoint; those keep the first.
    host_level = [r for r in rows(name) if "endpoint" not in (r.get("metric") or {})]
    if len(host_level) > 1:
        refuse("%s returned %d series where one is expected (a label changed "
               "mid-window). Reading the first would hide the rest."
               % (name, len(host_level)))
    for r in rows(name):
        try:
            v = float((r.get("value") or [None, None])[1])
        except (TypeError, ValueError):
            return default
        # Prometheus's literal 'NaN'/'Inf' sample values parse cleanly via
        # float() without raising, so a non-finite reading has to be caught
        # here rather than relying on the except above.
        return v if math.isfinite(v) else default
    return default


# ── Refusals that need the data ─────────────────────────────────────────
# One host, or none. Two hosts silently merged into one table is a
# cross-deployment roll-up wearing the name of a single deployment.
hosts = sorted({
    (r.get("metric") or {}).get("host")
    for name in ("p95_max", "avail_min", "samples_avg")
    for r in rows(name)
    if (r.get("metric") or {}).get("host")
})
if len(hosts) > 1 and not ex.get("host_filter"):
    refuse("the series span %d hosts (%s). Rolling several deployments into "
           "one table publishes a number that describes none of them. Re-run "
           "with --host <name>." % (len(hosts), ", ".join(hosts)))
probe_host = ex.get("host_filter") or (hosts[0] if hosts else "")

p95_max = by_endpoint("p95_max")
p99_max = by_endpoint("p99_max")
avail_min = by_endpoint("avail_min")
samples_avg = by_endpoint("samples_avg")

for label, table in (("stellarindex_sla_probe_latency_ms{quantile=\"0.95\"}", p95_max),
                     ("stellarindex_sla_probe_latency_ms{quantile=\"0.99\"}", p99_max),
                     ("stellarindex_sla_probe_availability_pct", avail_min),
                     ("stellarindex_sla_probe_samples", samples_avg)):
    if not table:
        refuse("the window carries no %s series. ADR-0009 claims p95 <= 200 ms "
               "AND p99 <= 500 ms AND availability; a report rendered without "
               "one of them would read \"n/a\" for part of the SLA while "
               "looking complete." % label)

if not any(v > 0 for v in samples_avg.values()):
    refuse("every endpoint records 0 samples per run. A probe that issued no "
           "requests measured nothing and is not evidence.")

eff_secs = int(ex.get("effective_seconds") or 0)
min_window = parse_duration(os.environ.get("SLA_PROBE_MIN_WINDOW", "24h"),
                            "--min-window")
if eff_secs < min_window:
    refuse("the retained series span only %s (%s -> %s), below the --min-window "
           "floor of %s. Prometheus here keeps the 15-day default and has been "
           "restarted, so a requested week is not necessarily a retained week. "
           "A window this short cannot carry a weekly claim, and shortening the "
           "claim silently to fit the data is the mislabelling this script "
           "refuses."
           % (human_duration(eff_secs), iso(ex["first_sample"]),
              iso(ex["last_sample"]), human_duration(min_window)))

# ── Coverage ────────────────────────────────────────────────────────────
# Two different outages, deliberately measured apart. A hole in the series
# means SCRAPING stopped. A frozen last_pass_timestamp means the PROBE
# stopped (or every run since failed) while node_exporter kept re-serving
# the last textfile it was given — so the series stays continuous and
# looks healthy. Only the second one is invisible without asking.
step = int(ex.get("range_step_seconds") or 300)
scrape_1h = scalar("scrape_count_1h", 0.0) or 0.0
scrape_interval = (3600.0 / scrape_1h) if scrape_1h > 0 else 0.0
scrape_count = scalar("scrape_count", 0.0) or 0.0
expected_scrapes = (eff_secs / scrape_interval) if scrape_interval > 0 else 0.0
coverage = (scrape_count / expected_scrapes) if expected_scrapes > 0 else 0.0

gaps = ex.get("series_gaps") or []
passing_runs = scalar("passing_runs", 0.0) or 0.0
no_pass_max = scalar("no_pass_max_sec")
unit_failed_frac = scalar("unit_failed_frac", 0.0) or 0.0
run_dur_max = scalar("run_duration_max")
run_dur_min = scalar("run_duration_min")

try:
    min_coverage = float(os.environ.get("SLA_PROBE_MIN_COVERAGE", "0.95"))
except ValueError:
    refuse("--min-coverage is not a number.")
try:
    max_no_pass_sec = float(os.environ.get("SLA_PROBE_MAX_NO_PASS_SEC", "1800"))
except ValueError:
    refuse("--max-no-pass-sec is not a number.")
try:
    max_unit_failed_frac = float(
        os.environ.get("SLA_PROBE_MAX_UNIT_FAILED_FRAC", "0.05"))
except ValueError:
    refuse("--max-unit-failed-frac is not a number.")

# A window the probe did not cover cannot prove a claim about that window.
# It does not refuse the report — the measurement is real and worth
# retaining — it refuses the PASS. Coverage and gaps only catch a SCRAPE
# outage; a masked timer (the probe stopped running or kept failing while
# node_exporter re-served its last textfile) leaves the scrape series
# perfectly continuous, so no_pass_max/unit_failed_frac — computed above
# for exactly this reason — have to gate the verdict too, not just the
# descriptive table.
no_pass_clean = no_pass_max is None or no_pass_max <= max_no_pass_sec
unit_failed_clean = unit_failed_frac <= max_unit_failed_frac
window_clean = bool(coverage >= min_coverage and not gaps
                     and no_pass_clean and unit_failed_clean)


# ── Verdicts ────────────────────────────────────────────────────────────
# The family-level refusal above catches a headline series that is absent
# for EVERY endpoint. It cannot catch one that is absent for ONE endpoint
# — a probe relabel, an endpoint that exports latency but not
# availability, a zero denominator — and the verdict is computed per
# cell, so that cell has to carry the refusal itself. A cell the series
# cannot fill is not a measurement, and an unmeasured cell is not a pass:
# it reads NOT PROVEN, and the window cannot read PROVEN while it stands.
def evaluable(value):
    return value is not None and math.isfinite(value)


def bound_verdict(value, target, lower_is_better=True):
    if not evaluable(value):
        return "NOT PROVEN"
    held = value <= target if lower_is_better else value >= target
    return "PROVEN" if held else "NOT PROVEN"


# Availability is the one headline row that is NOT a percentile, so it
# does not get the percentile treatment. A 99.9 % availability SLO is a
# ratio over the window; gating it on the worst single 30-second probe
# run would publish NOT PROVEN for a window the SLO was comfortably met
# in, which overstates the bar in the opposite direction to averaging a
# p95 and is just as wrong. The window ratio weights each run by the
# wall-clock time its result stood, so a run that recorded no samples
# counts at the 0 % it published. A version-1 extract carries only the
# sample-count-weighted pair, which gave such runs no weight at all; it
# is not re-certified under this method, so its availability cells read
# n/a and NOT PROVEN.
avail_window = by_endpoint("avail_time_weighted")

# Every endpoint any headline family names, INCLUDING the sample count:
# an endpoint the probe issued requests to but reported no latency or
# availability for must appear in the table with its cells empty, not
# vanish from it.
endpoints = sorted(set(p95_max) | set(p99_max) | set(avail_min) | set(samples_avg))

# The window's coverage above is the HOST's: the beat series carries no
# endpoint label. An endpoint added, renamed or dropped mid-window has a
# series covering part of it, and max/min/avg over a range describe only
# the samples that exist, so its cells would be judged on that part and
# published under the whole window's label. Each endpoint's own scrape
# count is held to the same floor; below it (or with no count at all, as
# in an extract that predates the query) its cells read NOT PROVEN.
endpoint_scrapes = by_endpoint("endpoint_scrape_count")
uncovered = {}
for ep in endpoints:
    n = endpoint_scrapes.get(ep)
    cov = (n / expected_scrapes) if (evaluable(n) and expected_scrapes > 0) else None
    if cov is None or cov < min_coverage:
        uncovered[ep] = cov


def cell_verdict(ep, value, target, lower_is_better=True):
    if ep in uncovered:
        return "NOT PROVEN"
    return bound_verdict(value, target, lower_is_better)


def uncovered_text(ep):
    cov = uncovered[ep]
    if cov is None:
        return "`%s` (no scrape count in the extract)" % ep
    return "`%s` (%.1f %% of the window's scrapes)" % (ep, cov * 100.0)


not_proven = []
unevaluated = []
for ep in endpoints:
    for family, value, target, lower_is_better in (
            ("p95", p95_max.get(ep), P95_TARGET_MS, True),
            ("p99", p99_max.get(ep), P99_TARGET_MS, True),
            ("availability", avail_window.get(ep), AVAILABILITY_TARGET_PCT, False)):
        if not evaluable(value):
            unevaluated.append("%s %s" % (ep, family))
        if cell_verdict(ep, value, target, lower_is_better) == "NOT PROVEN":
            not_proven.append("%s %s" % (ep, family))

overall = "PROVEN" if (not not_proven and window_clean) else "NOT PROVEN"

# ── Optional side output ────────────────────────────────────────────────
extract_out = os.environ.get("SLA_PROBE_EXTRACT_OUT", "")
extract_blob = json.dumps(ex, sort_keys=True, indent=2, default=float)
extract_sha = hashlib.sha256(extract_blob.encode("utf-8")).hexdigest()
if extract_out:
    with open(extract_out, "w") as fh:
        fh.write(extract_blob + "\n")


# ── Render ──────────────────────────────────────────────────────────────
def ms(value):
    return "n/a" if not evaluable(value) else "%.1f ms" % value


def pct(value, places=3):
    return "n/a" if not evaluable(value) else ("%." + str(places) + "f %%") % value


def pct_frac(frac, places=3):
    # frac is a 0..1 ratio, possibly absent (None) or non-finite (NaN from
    # a zero denominator). `(frac or 0.0)` before this call would turn
    # an unmeasured endpoint into a claimed 0 % breach rate, defeating
    # pct()'s own evaluable() gate — so the gate has to run BEFORE the
    # multiply, not after a masking `or`.
    return pct(frac * 100.0, places) if evaluable(frac) else "n/a"


def secs(value):
    return "n/a" if not evaluable(value) else "%.1f s" % value


first_ts = float(ex["first_sample"])
last_ts = float(ex["last_sample"])
report_date = time.strftime("%Y-%m-%d", time.gmtime(last_ts))
out_dir = os.environ["SLA_PROBE_OUT_DIR"]
out_path = os.path.join(out_dir, "sla-proof-%s.md" % report_date)

target = os.environ["SLA_PROOF_PROBE_TARGET"]
concurrency = os.environ["SLA_PROOF_PROBE_CONCURRENCY"]
commit = os.environ["SLA_PROOF_COMMIT"]
run_url = os.environ.get("SLA_PROOF_RUN_URL", "").strip()
note = os.environ.get("SLA_PROOF_NOTE", "").strip()

# The network-path caveat is DERIVED from the recorded target, never
# asserted. A probe repointed at the public name makes the opposite
# statement true, and the report must follow the configuration rather
# than repeat a sentence someone wrote when it was loopback.
host_part = urllib.parse.urlsplit(target).hostname or ""
loopback = host_part in ("localhost", "127.0.0.1", "::1", "0.0.0.0")

api_versions = sorted({
    (r.get("metric") or {}).get("version")
    for r in rows("api_versions")
    if (r.get("metric") or {}).get("version")
})

out = []
w = out.append

DIGEST_PLACEHOLDER = "0" * 64

w("---")
w("title: SLA proof report — %s" % report_date)
w("status: evidence (generated — do not hand-edit)")
w("generator: scripts/ops/sla-proof-from-probe.sh")
# Self-referential: computed over the document with this line's value
# zeroed, then substituted in below. A verifier reproduces it by zeroing
# the line the same way before hashing — see scripts/ci/check-sla-evidence.sh.
w("digest: sha256:%s" % DIGEST_PLACEHOLDER)
w("related:")
w("  - docs/adr/0009-latency-budget.md")
w("  - docs/operations/sla-proof-procedure.md")
w("  - cmd/stellarindex-sla-probe/main.go")
w("---")
w("")
w("# SLA proof report — %s" % report_date)
w("")
w("**Verdict: %s.**" % overall)
w("")
w("Generated by")
w("[`scripts/ops/sla-proof-from-probe.sh`](../../scripts/ops/sla-proof-from-probe.sh)")
w("by aggregating the `stellarindex_sla_probe_*` series that")
w("`stellarindex-sla-probe` writes into node_exporter's textfile collector")
w("every 15 minutes. Every number below is a literal reading of those")
w("series; nothing is hand-entered, and the generator refuses to write a")
w("report at all when a headline series is absent, when the run cannot name")
w("its own provenance, or when the retained window is too short to carry a")
w("claim.")
w("")
w("## Read this before reading the numbers")
w("")
w("Four things this measurement is not, each of which would otherwise be")
w("assumed from the shape of the document:")
w("")
w("1. **It is not a load test.** The probe drives %s concurrent worker(s)"
  % concurrency)
w("   in ~%s bursts every 15 minutes; it measures served latency under"
  % (("%.0f s" % run_dur_max) if run_dur_max else "fixed-length"))
w("   whatever real traffic the host had at the time. ADR-0009 states")
w("   p95 ≤ 200 ms and p99 ≤ 500 ms **unconditionally** — the target is not")
w("   qualified by a request rate — so a low-concurrency measurement does")
w("   test the stated target. What it does **not** exercise is ADR-0009's")
w("   *enforcement* clause, which calls for a load test at volume. Nothing")
w("   here is evidence about behaviour under concurrency the probe never")
w("   applied.")
if loopback:
    w("2. **The probe measures `%s` from inside the box.** Its requests never" % target)
    w("   traverse DNS, TLS, the reverse proxy or any CDN, so the numbers")
    w("   below EXCLUDE every component ADR-0009's budget allocates outside")
    w("   the API process — 5 ms of TLS terminate + proxy ingress and 15 ms of")
    w("   network egress in the p95 table alone. **A client's p95 is strictly")
    w("   larger than every latency figure in this report.**")
else:
    w("2. **The probe measures `%s`,** which is not a loopback address, so" % target)
    w("   these numbers include whatever DNS, TLS and proxy time that path")
    w("   carries from the probe's vantage point on `%s`. They are still a"
      % (probe_host or "the probe host"))
    w("   single-vantage measurement and do not describe a client elsewhere on")
    w("   the internet.")
w("3. **Percentiles were not averaged, because percentiles do not average.**")
w("   The probe exports one p50/p95/p99 per run and never the underlying")
w("   samples, so the request-level population percentile for this window is")
w("   not recoverable and is not computed here. The headline column is the")
w("   **largest per-run percentile in the window**, which is a true upper")
w("   bound on the pooled one: every run has ≥ 95 % of its samples at or")
w("   below its own p95, so pooling runs keeps ≥ 95 % at or below the largest")
w("   of those values, for any run sizes. The bound runs one way — under the")
w("   target it PROVES the target held; over the target it proves only that")
w("   this bound cannot settle it.")
w("4. **Nothing is rolled up across endpoints.** There is no \"overall p95\"")
w("   in this document. The verdict is the conjunction of the per-endpoint")
w("   bounds, not a percentile of a merged population.")
w("")
w("## Provenance")
w("")
w("| Field | Value |")
w("| --- | --- |")
w("| Claim under test | ADR-0009: p95 ≤ %g ms, p99 ≤ %g ms; probe availability ≥ %g %% |"
  % (P95_TARGET_MS, P99_TARGET_MS, AVAILABILITY_TARGET_PCT))
w("| Method | aggregate of `stellarindex_sla_probe_*` gauges; per-run percentiles bounded, never averaged |")
w("| Instrument | `stellarindex-sla-probe`, systemd timer `stellarindex-sla-probe.timer` (15 min cadence) |")
w("| Probe target | `%s` |" % target)
w("| Probe concurrency | %s |" % concurrency)
w("| Probe host | `%s` |" % (probe_host or "not labelled"))
w("| Metrics source | `%s`, `%s` |"
  % (ex.get("prom_url", "unknown"), "node_exporter textfile collector"))
w("| Window requested | `%s` |" % ex.get("window_requested", "?"))
w("| Window measured (UTC) | `%s` → `%s` (%s) |"
  % (iso(first_ts), iso(last_ts), human_duration(eff_secs)))
w("| Commit at render time | `%s` |" % commit)
w("| API builds observed in window | %s |"
  % (("%d — %s" % (len(api_versions), ", ".join("`%s`" % v for v in api_versions)))
     if api_versions else "not exposed by `stellarindex_binary_version_info`"))
w("| CI run | %s |" % (run_url or "not a CI run (rendered locally)"))
w("| Extract | %s, sha256 `%s` |" % (extract_source, extract_sha))
w("")
w("## Window and coverage")
w("")
w("A window with holes in it is not a clean window, and averaging over")
w("what survived would hide exactly the minutes worth looking at. Both")
w("kinds of hole are measured, because they are different failures: the")
w("textfile collector keeps re-serving the last file the probe wrote, so a")
w("dead probe leaves a perfectly continuous series.")
w("")
w("| Coverage question | Measured |")
w("| --- | --- |")
w("| Scrapes of the probe series in the window | %d of ~%d expected (%s) |"
  % (int(scrape_count), int(round(expected_scrapes)),
     pct(coverage * 100.0, 2) if expected_scrapes else "n/a"))
w("| Scrape interval (from the last hour) | %s |"
  % ("%.0f s" % scrape_interval if scrape_interval else "n/a"))
w("| Holes in the series (scraping stopped) | %s |"
  % ("none" if not gaps
     else "; ".join("%s for %s" % (iso(g["after"]), human_duration(g["seconds"]))
                    for g in gaps[:6])))
w("| Passing probe runs recorded | %d |" % int(passing_runs))
w("| Longest stretch with no recorded passing run | %s |"
  % (human_duration(no_pass_max) if no_pass_max is not None else "n/a"))
w("| Window spent under the probe's own FAIL verdict | %s |"
  % pct(unit_failed_frac * 100.0, 2))
w("| Probe run duration (min/max) | %s / %s |"
  % (secs(run_dur_min), secs(run_dur_max)))
w("")
if window_clean:
    w("The window is continuous at the configured floor (coverage ≥ %g %%, no"
      % (min_coverage * 100.0))
    w("holes, no stretch without a passing run longer than %s, no more than"
      % human_duration(max_no_pass_sec))
    w("%s under the probe's own FAIL verdict), so the aggregates below cover"
      % pct(max_unit_failed_frac * 100.0, 2))
    w("it rather than a surviving fraction of it.")
else:
    reasons = []
    if coverage < min_coverage:
        reasons.append("coverage is %s against a floor of %g %%"
                        % (pct(coverage * 100.0, 2), min_coverage * 100.0))
    if gaps:
        reasons.append("the series has %d hole(s)" % len(gaps))
    if not no_pass_clean:
        reasons.append("the longest stretch with no passing run is %s "
                        "(floor %s) — the probe may have been dead while "
                        "node_exporter kept re-serving its last result"
                        % (human_duration(no_pass_max),
                           human_duration(max_no_pass_sec)))
    if not unit_failed_clean:
        reasons.append("%s of the window ran under the probe's own FAIL "
                        "verdict (floor %s)"
                        % (pct(unit_failed_frac * 100.0, 2),
                           pct(max_unit_failed_frac * 100.0, 2)))
    w("**This window is not clean.** %s." % "; ".join(reasons))
    w("The aggregates below describe the samples that exist; they do not")
    w("describe the missing minutes, and the verdict is therefore NOT PROVEN")
    w("regardless of how the bounds read.")
w("")
w("## Result — per endpoint")
w("")
w("`worst-run p95` / `worst-run p99` are the largest value any single probe")
w("run produced in the window — the bound described above. `samples/run` is")
w("the probe's own request count for that endpoint.")
w("")
w("| Endpoint | samples/run | worst-run p95 | ≤ %g ms | worst-run p99 | ≤ %g ms | window availability | ≥ %g %% | worst run |"
  % (P95_TARGET_MS, P99_TARGET_MS, AVAILABILITY_TARGET_PCT))
w("| --- | --- | --- | --- | --- | --- | --- | --- | --- |")
for ep in endpoints:
    w("| `%s` | %s | %s | %s | %s | %s | %s | %s | %s |"
      % (ep,
         "%.0f" % samples_avg[ep]
         if ep in samples_avg and evaluable(samples_avg[ep]) else "n/a",
         ms(p95_max.get(ep)), cell_verdict(ep, p95_max.get(ep), P95_TARGET_MS),
         ms(p99_max.get(ep)), cell_verdict(ep, p99_max.get(ep), P99_TARGET_MS),
         pct(avail_window.get(ep)),
         cell_verdict(ep, avail_window.get(ep), AVAILABILITY_TARGET_PCT, False),
         pct(avail_min.get(ep))))
w("")
w("The two latency columns are **bounds**; the availability column is an")
w("**estimate**, and they are different kinds of number on purpose. A")
w("percentile cannot be pooled across runs, so the largest per-run value is")
w("published instead and is a true ceiling on the pooled one. Availability")
w("is a ratio and the SLO is a ratio over the window, so gating it on the")
w("worst single 30-second run would fail a window the SLO was met in — each")
w("run is weighted by the time its result stood instead, not by its request")
w("count, which an outage or a hang collapses. `worst run` is kept")
w("beside it because a window ratio hides a short total outage, and the")
w("`window below target` column further down says how much of the week that")
w("was.")
w("")
if unevaluated:
    w("**%d headline cell(s) could not be evaluated** — %s. The series carry"
      % (len(unevaluated), ", ".join("`%s`" % c for c in unevaluated)))
    w("no finite value for that endpoint in that family, so the cell reads")
    w("n/a beside NOT PROVEN: an unmeasured cell is not a pass, and the")
    w("verdict is NOT PROVEN for the window while any such cell stands.")
    w("")
if uncovered:
    w("**%d endpoint(s) were not measured across the window** — %s. The"
      % (len(uncovered), ", ".join(uncovered_text(ep) for ep in sorted(uncovered))))
    w("figures in those rows describe only the part of the window the")
    w("endpoint's series covers, below the %.0f %% floor, so every cell in"
      % (min_coverage * 100.0))
    w("them reads NOT PROVEN whatever the number beside it says.")
    w("")
# A NaN/Inf sample count is not zero and must not be summed or truncated
# as one — filter every samples_* family through evaluable() before any
# arithmetic touches it, the same gate the headline cells use.
samples_avg_finite = [v for v in samples_avg.values() if evaluable(v)]
samples_min_finite = [v for v in by_endpoint("samples_min").values()
                       if evaluable(v)]
samples_max_finite = [v for v in by_endpoint("samples_max").values()
                       if evaluable(v)]
total_n = sum(samples_avg_finite) * (passing_runs or 0)
w("Sample size: **%s per endpoint per run** on average (min %s, max %s over"
  % ("%.0f" % (sum(samples_avg_finite) / len(samples_avg_finite))
     if samples_avg_finite else "n/a",
     "%.0f" % min(samples_min_finite) if samples_min_finite else "n/a",
     "%.0f" % max(samples_max_finite) if samples_max_finite else "n/a"))
w("the window), across at least **%d recorded passing runs** — on the order of"
  % int(passing_runs))
w("**%s requests across all %d endpoints** over %s. That is a real n, and it"
  % ("{:,}".format(int(total_n)), len(endpoints), human_duration(eff_secs)))
w("is also %s requests issued by one process from one vantage point, which is"
  % "{:,}".format(int(total_n)))
w("not the same evidence as the same count spread across real clients. Run")
w("sizes are not uniform, which is why nothing here is a simple average of")
w("per-run values.")
w("")
w("### Typical run — descriptive only")
w("")
w("The median of the per-run percentiles. This is a description of **the")
w("runs**, not a percentile of requests, and it is time-weighted: each run's")
w("value is held in the series until the next run overwrites it, and the")
w("timer carries up to 60 s of randomised delay, so runs are not weighted")
w("exactly equally. Read it as \"what a normal run looked like\"; do not")
w("quote it as a latency percentile.")
w("")
w("| Endpoint | worst-run p50 | median-run p95 | median-run p99 | best-run p95 | window over p95 target | window over p99 target | window below availability target |")
w("| --- | --- | --- | --- | --- | --- | --- | --- |")
p50_max = by_endpoint("p50_max")
p95_typ = by_endpoint("p95_typ")
p99_typ = by_endpoint("p99_typ")
p95_min = by_endpoint("p95_min")
p95_over = by_endpoint("p95_over_frac")
p99_over = by_endpoint("p99_over_frac")
avail_under = by_endpoint("avail_under_frac")
for ep in endpoints:
    w("| `%s` | %s | %s | %s | %s | %s | %s | %s |"
      % (ep, ms(p50_max.get(ep)),
         ms(p95_typ.get(ep)), ms(p99_typ.get(ep)), ms(p95_min.get(ep)),
         pct_frac(p95_over.get(ep), 3),
         pct_frac(p99_over.get(ep), 3),
         pct_frac(avail_under.get(ep), 3)))
w("")
w("`worst-run p50` is the largest per-run p50 in the window. It sits in the")
w("descriptive table rather than the headline one because ADR-0009 makes no")
w("median claim. `window over … target` is the fraction of the window during")
w("which the most recent run's percentile was above the target — a")
w("time-weighted reading of how much of the week a breach was the standing")
w("state, not a count of requests.")
w("")

fresh_max = by_endpoint("fresh_max")
fresh_typ = by_endpoint("fresh_typ")
if fresh_max:
    w("### Freshness — reported, not gated")
    w("")
    w("Only endpoints that return an `observed_at` carry this series.")
    w("`/price` serves the ADR-0015 closed bucket and is structurally 30–150 s")
    w("old by design; the 30 s pricing SLA is served and measured on")
    w("`/price/tip`.")
    w("")
    w("These rows carry no verdict, and that is deliberate. The deployed")
    w("freshness bound is enforced by `stellarindex_sla_probe_freshness_breach`")
    w("in `deploy/monitoring/rules/sla-probe.yml`, which requires the breach to")
    w("be **sustained for 30 minutes** — because a single run over bound is")
    w("in-contract: `computeTip` escalates its window and falls back to the")
    w("closed bucket, so a pair with no recent trade legitimately serves a")
    w("60–120 s `observed_at` (ADR-0018). Gating a worst-single-run value")
    w("against a threshold the live alert deliberately does not gate that way")
    w("would invent a stricter bar than the system asserts.")
    w("")
    w("| Endpoint | stated bound | worst-run freshness | median-run freshness |")
    w("| --- | --- | --- | --- |")
    for ep in sorted(fresh_max):
        bound = FRESHNESS_TARGET_SEC.get(ep)
        w("| `%s` | %s | %s | %s |"
          % (ep,
             ("≤ %g s" % bound) if bound else "no stated bound",
             secs(fresh_max.get(ep)), secs(fresh_typ.get(ep))))
    w("")

w("## What this report does and does not prove")
w("")
w("- It proves a **bound**, not a value. Where a row reads PROVEN the")
w("  pooled percentile for that endpoint over this window cannot have")
w("  exceeded the target. Where it reads NOT PROVEN the pooled percentile")
w("  may still have been inside the target — the bound simply cannot settle")
w("  it, and the per-run breach that produced it is named in the")
w("  `window over target` column above.")
if unevaluated:
    w("- Where NOT PROVEN sits beside an `n/a` there was no breach to name:")
    w("  the series carry nothing for that cell, and nothing is not a pass.")
if loopback:
    w("- It excludes the **edge**. DNS, TLS terminate, the reverse proxy and")
    w("  any CDN are outside the measured path entirely. ADR-0009 defines its")
    w("  budget as edge-to-client and allocates 5 ms + 15 ms to exactly those")
    w("  hops, so a client-observed p95 is strictly larger than every figure")
    w("  here and this report does not evidence the end-to-end claim.")
w("- It says nothing about **behaviour under load**. `test/load/scenarios/`")
w("  holds the k6 scenarios that would, including the canonical 300 rps ×")
w("  10 min soak; they compile on every PR and are one `workflow_dispatch`")
w("  away from running, and they have no production-shaped target to run")
w("  against. See docs/operations/sla-proof-procedure.md.")
w("- It gates every endpoint at the headline %g / %g ms. ADR-0009's"
  % (P95_TARGET_MS, P99_TARGET_MS))
w("  per-endpoint table is **tighter** for `/healthz`, `/readyz` and")
w("  `/version` (p95 ≤ 5 ms, p99 ≤ 20 ms) and states no budget at all for")
w("  `/assets`, `/issuers`, `/markets`, `/diagnostics/cursors` or")
w("  `/price/tip`. A PROVEN row for a smoke endpoint here is therefore not")
w("  a test of its tighter budget.")
w("- The availability figure is the probe's own 2xx rate over its own")
w("  requests. It is not an uptime SLO: a window in which the probe was")
w("  the only client is not a window in which users were served.")
if len(api_versions) > 1:
    w("- It is **not a measurement of one build.** %d API builds were live"
      % len(api_versions))
    w("  inside this window (`%s` … `%s`), so the numbers describe a moving"
      % (api_versions[0], api_versions[-1]))
    w("  target and every deploy restart inside the window is in them. \"Commit")
    w("  at render time\" names where the tree was when this document was")
    w("  generated, not a single build the whole window ran.")
else:
    w("- It is evidence about the build named in Provenance on the host named")
    w("  there. It does not transfer to a differently-shaped deployment.")
w("")
w("## Notes / caveats")
w("")
w(note if note else "None recorded for this run.")
w("")
w("## Reproduce")
w("")
w("```sh")
w("# On the probe host, or through a port-forward to its Prometheus.")
w("SLA_PROOF_PROBE_TARGET='%s' \\" % target)
w("  SLA_PROOF_PROBE_CONCURRENCY='%s' \\" % concurrency)
w("  SLA_PROOF_COMMIT=\"$(git rev-parse HEAD)\" \\")
w("  scripts/ops/sla-proof-from-probe.sh \\")
w("    --prom-url %s \\" % ex.get("prom_url", "http://127.0.0.1:9090"))
w("    --window %s \\" % ex.get("window_requested", "7d"))
w("    --extract-out sla-probe-extract.json")
w("```")
w("")
w("The extract is the exact set of query results this report was rendered")
w("from, including the promql of every query. Re-rendering it with")
w("`--extract sla-probe-extract.json` reproduces every number in this")
w("document with no network access at all; the only line that differs is the")
w("`Extract` row above, which records that the second pass was a re-render.")

body = "\n".join(out) + "\n"
digest = hashlib.sha256(body.encode("utf-8")).hexdigest()
digest_line = "digest: sha256:%s" % DIGEST_PLACEHOLDER
if body.count(digest_line) != 1:
    refuse("the digest placeholder line appears %d time(s) in the rendered "
           "body, expected exactly 1. Something upstream is emitting the "
           "literal placeholder text; the embedded digest would not be "
           "self-referential." % body.count(digest_line))
body = body.replace(digest_line, "digest: sha256:%s" % digest, 1)
with open(out_path, "w") as fh:
    fh.write(body)


# The machine-readable record beside the document. Release tooling
# (scripts/ci/sla-proof-release-gate.py) reads this, never the tables above.
def num(value):
    return value if evaluable(value) else None


def pct_of(frac):
    return frac * 100.0 if evaluable(frac) else None


def latency_row(ep, value, target, over):
    return {"worst_run_ms": num(value), "bound_ms": target,
            "pass": cell_verdict(ep, value, target) == "PROVEN",
            "window_over_target_pct": pct_of(over)}


record = {
    "schema_version": 1,
    "generator": "scripts/ops/sla-proof-from-probe.sh",
    "derivation": "rendered",
    "document": os.path.basename(out_path),
    "document_digest": "sha256:%s" % digest,
    "verdict": overall,
    "targets": {"p95_ms": P95_TARGET_MS, "p99_ms": P99_TARGET_MS,
                "availability_pct": AVAILABILITY_TARGET_PCT},
    "window": {
        "start": iso(first_ts), "end": iso(last_ts),
        "effective_seconds": eff_secs,
        "coverage": num(coverage), "min_coverage": min_coverage,
        "series_gaps": len(gaps),
        "no_pass_max_seconds": num(no_pass_max),
        "max_no_pass_seconds": max_no_pass_sec,
        "unit_failed_fraction": num(unit_failed_frac),
        "max_unit_failed_fraction": max_unit_failed_frac,
        "clean": window_clean,
    },
    "unevaluated": unevaluated,
    "uncovered": sorted(uncovered),
    "endpoints": {
        ep: {
            "p95": latency_row(ep, p95_max.get(ep), P95_TARGET_MS, p95_over.get(ep)),
            "p99": latency_row(ep, p99_max.get(ep), P99_TARGET_MS, p99_over.get(ep)),
            "availability": {
                "window_pct": num(avail_window.get(ep)),
                "bound_pct": AVAILABILITY_TARGET_PCT,
                "pass": cell_verdict(ep, avail_window.get(ep), AVAILABILITY_TARGET_PCT,
                                     False) == "PROVEN",
                "worst_run_pct": num(avail_min.get(ep)),
                "window_below_target_pct": pct_of(avail_under.get(ep)),
            },
        } for ep in endpoints
    },
}
with open(out_path[:-len(".md")] + ".json", "w") as fh:
    fh.write(json.dumps(record, sort_keys=True, indent=2, allow_nan=False) + "\n")

print("sla-proof-from-probe: %s — wrote %s (sha256 %s)"
      % (overall, out_path, digest[:16]))
if not_proven:
    print("sla-proof-from-probe: NOT PROVEN — %s" % ", ".join(not_proven))
if unevaluated:
    print("sla-proof-from-probe: unevaluable headline cell(s) — %s (no finite "
          "value in the series; an unmeasured cell is not a pass)"
          % ", ".join(unevaluated))
if uncovered:
    print("sla-proof-from-probe: endpoint(s) not measured across the window — %s"
          % ", ".join(uncovered_text(ep) for ep in sorted(uncovered)))
if not window_clean:
    print("sla-proof-from-probe: window not clean — coverage %.4f, %d gap(s)"
          % (coverage, len(gaps)))
print(out_path)
sys.exit(0 if overall == "PROVEN" else 1)
PY
rc=$?
set -e
exit "$rc"
