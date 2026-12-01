#!/usr/bin/env bash
# site-crawl-check-test.sh — fixture tests for scripts/ci/site-crawl-check.sh.
#
# The target script talks straight to production over `curl` and runs
# read-only against a live site, so it's never exercised on a PR — the
# only place these defects are provable is a fake `curl` on PATH that
# answers from a fixture manifest instead of the network.
#
# An unfetchable/unparseable issuer listing left KEYS empty, the
# closure loop ran zero times, and the script printed ALL CHECKS PASSED
# instead of failing.
# The sitemap/hub sample can never reach a CF Pages
# shell-fallback Function's long-tail branch (sitemap.ts excludes those
# URLs by design) or the og image Function, so a broken one went unnoticed.
# Nothing compared the deployed BUILD_SHA against main or measured
# its wall-clock age.
# Listing->detail closure probed only the API issuer endpoint —
# never the site pages the listings link to, and never the asset listing.
#
# Run: bash scripts/ci/site-crawl-check-test.sh
set -uo pipefail

cd "$(dirname "$0")/../.." || exit 1
CHECK="$PWD/scripts/ci/site-crawl-check.sh"

TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

mkdir -p "$TMP/bin"

pass=0
fail=0

SITE="https://example-site.test"
API="https://example-api.test"
STATUS_SITE="https://status.example-site.test"

# A 40-hex-char commit SHA fixture — not a credential, just satisfies the
# git-SHA shape the build badge parser looks for.
FRESH_SHA="abc1234567890abc1234567890abc1234567890a" # gitleaks:allow — fake git SHA, not a secret

# Fake curl: reads a JSON fixture manifest ($MANIFEST) and answers by URL
# instead of hitting the network. Mirrors the three call shapes
# site-crawl-check.sh actually uses: a plain body fetch (`-sfL`), an
# http_code probe (`-w %{http_code}`), and a content-type probe
# (`-w %{content_type}`).
cat >"$TMP/bin/curl" <<'PYEOF'
#!/usr/bin/env python3
import json, os, sys

args = sys.argv[1:]
url = args[-1]
with open(os.environ["MANIFEST"]) as f:
    manifest = json.load(f)

entry = next((m for m in manifest["exact"] if m["url"] == url), None)
if entry is None:
    entry = next((m for m in manifest["contains"] if m["match"] in url), None)
if entry is None:
    entry = manifest["default"]

mode = "body"
if "-w" in args:
    w = args[args.index("-w") + 1]
    if "http_code" in w:
        mode = "code"
    elif "content_type" in w:
        mode = "ctype"

status = entry.get("status", 200)
if mode == "code":
    sys.stdout.write(str(status))
elif mode == "ctype":
    sys.stdout.write(entry.get("content_type", "text/html"))
else:
    sys.stdout.write(entry.get("body", ""))
    if status >= 400 and "-f" in args:
        sys.exit(22)
sys.exit(0)
PYEOF
chmod +x "$TMP/bin/curl"

# build_manifest — writes $TMP/manifest.json, defaulting to a fully
# healthy fixture set for anything a test case didn't override. Every
# default fills in below in Python so bash never has to embed JSON
# literals in a parameter expansion.
build_manifest() {
  SITE="$SITE" API="$API" FRESH_SHA="$FRESH_SHA" STATUS_SITE="$STATUS_SITE" \
    STATUS_SHA="${STATUS_SHA-}" \
    STATUS_COMPARE_BODY="${STATUS_COMPARE_BODY-}" \
    SITEMAP_BODY="${SITEMAP_BODY-}" \
    ISSUERS_BODY="${ISSUERS_BODY-}" \
    ASSETS_BODY="${ASSETS_BODY-}" \
    OG_STATUS="${OG_STATUS-}" \
    OG_CONTENT_TYPE="${OG_CONTENT_TYPE-}" \
    HOME_BADGE_TIME="${HOME_BADGE_TIME-}" \
    COMPARE_BODY="${COMPARE_BODY-}" \
    PROBE_OVERRIDE_MATCH="${PROBE_OVERRIDE_MATCH-}" \
    PROBE_OVERRIDE_STATUS="${PROBE_OVERRIDE_STATUS-}" \
    MANIFEST="$TMP/manifest.json" \
    python3 - <<'PYEOF'
import datetime, json, os

SITE = os.environ["SITE"]
API = os.environ["API"]
sha = os.environ["FRESH_SHA"]
time = os.environ["HOME_BADGE_TIME"] or datetime.datetime.now(
    datetime.timezone.utc
).strftime("%Y-%m-%dT%H:%M:%SZ")

assets_rows = [{"asset_id": f"a{i}", "slug": f"asset{i}"} for i in range(60)]
issuers_default = json.dumps(
    {"data": [{"g_strkey": "GISSUERONEXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXX"}]}
)
def badge_html(commit):
    return (
        "<html><head><title>Stellar Index</title></head><body>"
        f'<footer><a title="Built {time} from commit {commit}" '
        f'href="https://github.com/x/commit/{commit}">build {commit[:8]}</a></footer>'
        "</body></html>"
    )


home_html = badge_html(sha)
status_sha = os.environ["STATUS_SHA"] or sha
compare_default = json.dumps({"status": "identical", "ahead_by": 0})

exact = [
    {
        "url": f"{SITE}/sitemap.xml",
        "body": os.environ["SITEMAP_BODY"]
        or f"<urlset><url><loc>{SITE}/assets/</loc></url></urlset>",
    },
    {"url": f"{SITE}/", "body": home_html},
    {"url": f"{os.environ['STATUS_SITE']}/", "body": badge_html(status_sha)},
    {
        "url": f"{API}/v1/assets?asset_class=all&limit=100",
        "body": os.environ["ASSETS_BODY"] or json.dumps({"data": assets_rows}),
    },
    {
        "url": f"{API}/v1/issuers?limit=20",
        "body": os.environ["ISSUERS_BODY"] or issuers_default,
    },
    {
        "url": f"{SITE}/og/assets/native",
        "status": int(os.environ["OG_STATUS"] or "200"),
        "content_type": os.environ["OG_CONTENT_TYPE"] or "image/png",
    },
]

contains = []
if os.environ["PROBE_OVERRIDE_MATCH"]:
    contains.append(
        {
            "match": os.environ["PROBE_OVERRIDE_MATCH"],
            "status": int(os.environ["PROBE_OVERRIDE_STATUS"] or "404"),
            "body": "",
        }
    )
contains += [
    {"match": f"{API}/v1/issuers/", "status": 200, "body": "{}"},
    {
        "match": f"/compare/{status_sha}...{sha}",
        "status": 200,
        "body": os.environ["STATUS_COMPARE_BODY"] or compare_default,
    },
    {
        "match": "api.github.com/repos/Stellar-Index/StellarIndex/compare/",
        "status": 200,
        "body": os.environ["COMPARE_BODY"] or compare_default,
    },
]

manifest = {
    "exact": exact,
    "contains": contains,
    "default": {
        "status": 200,
        "content_type": "text/html",
        "body": "<html><title>ok</title></html>",
    },
}

with open(os.environ["MANIFEST"], "w") as f:
    json.dump(manifest, f)
PYEOF
}

# run — invoke the real script against the fixture manifest.
run() {
  build_manifest
  OUT="$(PATH="$TMP/bin:$PATH" MANIFEST="$TMP/manifest.json" SITE="$SITE" API="$API" STATUS_SITE="$STATUS_SITE" bash "$CHECK" 2>&1)"
  RC=$?
}

expect_pass() {
  local name="$1"
  if [ "$RC" -eq 0 ] && grep -q 'ALL CHECKS PASSED' <<<"$OUT"; then
    echo "ok: $name"
    pass=$((pass + 1))
  else
    echo "FAIL: $name — exit $RC" >&2
    printf '%s\n' "$OUT" | sed 's/^/    /' >&2
    fail=$((fail + 1))
  fi
}

expect_fail() {
  local name="$1" want_sub="$2"
  if [ "$RC" -ne 0 ] && grep -q -- "$want_sub" <<<"$OUT"; then
    echo "ok: $name"
    pass=$((pass + 1))
  else
    echo "FAIL: $name — exit $RC, wanted a failure mentioning '$want_sub'" >&2
    printf '%s\n' "$OUT" | sed 's/^/    /' >&2
    fail=$((fail + 1))
  fi
}

# --- happy path: every section (including the new 6/7/8) passes clean ---
unset ISSUERS_BODY ASSETS_BODY OG_STATUS OG_CONTENT_TYPE COMPARE_BODY PROBE_OVERRIDE_MATCH PROBE_OVERRIDE_STATUS HOME_BADGE_TIME
run
expect_pass "healthy site: ALL CHECKS PASSED"

# --- pipefail regression: a sitemap family whose own <loc> has no /family/
# sub-path (so the section-1 URL lookup legitimately matches nothing) must
# still fall back to "$SITE/$family/", not abort the whole crawl. Without
# `|| true` on that lookup, `grep -oE` returning 1 on "no match"
# fails the assignment under `set -euo pipefail` and kills the script
# before its own `[ -z "$URL" ]` fallback runs. ---
SITEMAP_BODY="<urlset><url><loc>$SITE/bare</loc></url></urlset>" run
expect_pass "pipefail: a family with no matching sub-URL falls back, not aborts"

# --- An empty/unparseable issuer listing must FAIL, not silently
# skip the closure loop ---
ISSUERS_BODY="not json" run
expect_fail "F136: unparseable issuer listing fails the check" \
  "issuer listing unfetchable or unparseable"
unset ISSUERS_BODY

# --- The issuer page the /issuers listing links to must resolve on
# the SITE, not only its API detail endpoint ---
PROBE_OVERRIDE_MATCH="$SITE/issuers/GISSUERONE" PROBE_OVERRIDE_STATUS=404 run
expect_fail "T331: a dead site issuer page for a listed issuer is caught" \
  "listed issuer GISSUERONE[A-Z]* → site page HTTP 404"
unset PROBE_OVERRIDE_MATCH PROBE_OVERRIDE_STATUS

# --- A listed asset whose detail endpoint is dead is caught. The
# probe key is the row's slug (what the explorer links), not asset_id. ---
PROBE_OVERRIDE_MATCH="$API/v1/assets/asset3" PROBE_OVERRIDE_STATUS=404 run
expect_fail "T331: a dead API asset detail for a listed asset is caught" \
  "listed asset asset3 → detail HTTP 404"
unset PROBE_OVERRIDE_MATCH PROBE_OVERRIDE_STATUS

# --- A listed asset whose site page is dead is caught ---
PROBE_OVERRIDE_MATCH="$SITE/assets/asset7" PROBE_OVERRIDE_STATUS=404 run
expect_fail "T331: a dead site asset page for a listed asset is caught" \
  "listed asset asset7 → site page HTTP 404"
unset PROBE_OVERRIDE_MATCH PROBE_OVERRIDE_STATUS

# --- A row with no slug is linked by asset_id, so that is the key ---
ASSETS_BODY='{"data":[{"asset_id":"CODE-GNOSLUGISSUER","slug":null}]}' \
  PROBE_OVERRIDE_MATCH="$API/v1/assets/CODE-GNOSLUGISSUER" PROBE_OVERRIDE_STATUS=404 run
expect_fail "T331: a slug-less row is probed by its asset_id" \
  "listed asset CODE-GNOSLUGISSUER → detail HTTP 404"
unset ASSETS_BODY PROBE_OVERRIDE_MATCH PROBE_OVERRIDE_STATUS

# --- An unparseable asset listing fails the closure check rather
# than silently iterating zero rows ---
ASSETS_BODY="not json" run
expect_fail "T331: unparseable asset listing fails the closure check" \
  "asset listing unfetchable or unparseable"
unset ASSETS_BODY

# --- A broken long-tail shell (CF Pages Function fallback)
# must be caught — the sitemap/hub sample structurally cannot reach it ---
PROBE_OVERRIDE_MATCH="/accounts/G" PROBE_OVERRIDE_STATUS=404 run
expect_fail "T328: a 404 long-tail shell fallback is caught" \
  "CF Pages Function fallback broken"
unset PROBE_OVERRIDE_MATCH PROBE_OVERRIDE_STATUS

# --- The og image Function returning non-image content is caught ---
OG_CONTENT_TYPE="text/html" run
expect_fail "T300: a non-image og response is caught" \
  "is not an image"
unset OG_CONTENT_TYPE

# --- A deploy far behind main is caught ---
COMPARE_BODY='{"status":"ahead","ahead_by":9001}' run
expect_fail "Q225: a deploy far behind main is caught" \
  "commit(s) behind main"
unset COMPARE_BODY

# --- A stale (wall-clock-old) deploy is caught even when the
# commit itself still resolves cleanly against main ---
HOME_BADGE_TIME="2020-01-01T00:00:00Z" run
expect_fail "Q225: a wall-clock-stale deploy is caught" \
  "freshness budget"
unset HOME_BADGE_TIME

# --- The status host left on an older commit than the site is caught; a
# newer hand-built status deploy is not ---
OLD_SHA="def4567890abcdef4567890abcdef4567890abcd" # gitleaks:allow — fake git SHA, not a secret
STATUS_SHA="$OLD_SHA" STATUS_COMPARE_BODY='{"status":"ahead","ahead_by":3}' run
expect_fail "a status host behind the site is caught" \
  "status deploy after the last explorer deploy failed or never ran"
STATUS_SHA="$OLD_SHA" STATUS_COMPARE_BODY='{"status":"behind","ahead_by":0}' run
expect_pass "a status host newer than the site passes"
STATUS_SHA="dev" run
expect_fail "a status host without a commit badge is caught" \
  "can't verify the status host is current"
unset STATUS_SHA STATUS_COMPARE_BODY

echo
echo "site-crawl-check-test: ${pass} passed, ${fail} failed"
[ "$fail" -eq 0 ] || exit 1
