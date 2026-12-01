#!/usr/bin/env bash
# status-pages-redirects-test.sh — fixture tests for
# scripts/ci/status-pages-redirects.sh: a fixture export keeps only the status
# surface, `_redirects` serves `/` from /status/ and sends every other path to
# the site origin, and the generator fails on a missing status page, a bad
# origin, a rule-limit overrun or a kept file shadowed by a redirect. Also pins
# that explorer-deploy.yml publishes the status build after the explorer.
#
# Run: bash scripts/ci/status-pages-redirects-test.sh
set -uo pipefail

cd "$(dirname "$0")/../.." || exit 1
SCRIPT="$PWD/scripts/ci/status-pages-redirects.sh"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

pass=0
fail=0
# shellcheck source=scripts/ci/lib/test-expect.sh
. "$PWD/scripts/ci/lib/test-expect.sh"

# same <name> <want> <got>
same() {
  if [ "$2" = "$3" ]; then
    echo "ok: $1"; pass=$((pass + 1))
  else
    echo "FAIL: $1" >&2; diff <(printf '%s\n' "$2") <(printf '%s\n' "$3") | sed 's/^/    /' >&2
    fail=$((fail + 1))
  fi
}

fixture() {
  rm -rf "$TMP/out"
  local f
  for f in status/index.html status/index.txt status/incident/a/index.html \
    _next/static/chunks/app.js index.html index.txt 404.html favicon.ico icon.svg \
    manifest.webmanifest sitemap.xml llms.txt og.png _headers .well-known/security.txt .hidden \
    assets/index.html assets/XLM/index.html divergences/index.html; do
    mkdir -p "$(dirname "$TMP/out/$f")"; echo x >"$TMP/out/$f"
  done
  printf 'User-agent: *\nSitemap: https://site.example/sitemap.xml\n' >"$TMP/out/robots.txt"
  printf '/coins  /assets  301\n' >"$TMP/out/_redirects"
  printf '{"version":1,"include":["/accounts/*"],"exclude":[]}\n' >"$TMP/out/_routes.json"
}

run() { OUT="$(bash "$SCRIPT" "$@" 2>&1)"; RC=$?; }

# 1. The status surface is all that remains, and `_redirects` routes the rest.
fixture
run "$TMP/out" https://site.example
expect "generator succeeds on a full export" 0
same "only the status surface is kept" "$(printf '%s\n' .well-known/security.txt 404.html _headers _next/static/chunks/app.js \
  _redirects _routes.json favicon.ico icon.svg manifest.webmanifest robots.txt \
  status/incident/a/index.html status/index.html status/index.txt | sort)" \
  "$(cd "$TMP/out" && find . -type f | sed 's#^\./##' | sort)"
same "_redirects: status rules first, catch-all last" "/  /status/  200
/status  /status/  301
/favicon.ico  /favicon.ico  200
/icon.svg  /icon.svg  200
/manifest.webmanifest  /manifest.webmanifest  200
/robots.txt  /robots.txt  200
/status/*  /status/:splat  200
/_next/*  /_next/:splat  200
/.well-known/*  /.well-known/:splat  200
/incident/*  /status/incident/:splat  301
/*  https://site.example/:splat  301" "$(cat "$TMP/out/_redirects")"
same "robots.txt publishes no sitemap" "User-agent: *
Allow: /" "$(cat "$TMP/out/robots.txt")"
same "only the error beacon stays a Function" '{"version":1,"include":["/client-errors"],"exclude":[]}' \
  "$(cat "$TMP/out/_routes.json")"

# status-page.yml reduces a downloaded, already-reduced build again.
before="$(cd "$TMP/out" && find . -type f | sort && cat _redirects robots.txt _routes.json)"
run "$TMP/out" https://site.example
expect "a second reduction succeeds" 0
same "a second reduction changes nothing" "$before" \
  "$(cd "$TMP/out" && find . -type f | sort && cat _redirects robots.txt _routes.json)"

# 2. Refusals.
fixture; rm "$TMP/out/status/index.html"
run "$TMP/out" https://site.example
expect "missing status page fails" 1 "status/index.html missing"
fixture
run "$TMP/out" https://site.example/path
expect "origin with a path fails" 1 "not a bare https origin"
run "$TMP/out"
expect "missing origin fails" 1 "usage"

# 3. check_redirects on hand-written rule sets.
# shellcheck source=scripts/ci/status-pages-redirects.sh
check() { OUT="$( (. "$SCRIPT"; check_redirects "$TMP/out") 2>&1)"; RC=$?; }
fixture; run "$TMP/out" https://site.example
printf '/  /status/  200\n/*  https://site.example/:splat  301\n/status/*  /status/:splat  200\n' >"$TMP/out/_redirects"
check
expect "catch-all above a kept path fails" 1 "https://site.example/:splat 301'"
printf '/status/*  /elsewhere/:splat  200\n/_next/*  /_next/:splat  200\n/favicon.ico  /favicon.ico  200\n' >"$TMP/out/_redirects"
printf '/icon.svg  /icon.svg  200\n/manifest.webmanifest  /manifest.webmanifest  200\n/robots.txt  /robots.txt  200\n' >>"$TMP/out/_redirects"
check
expect "200 rule to another path fails" 1 "/elsewhere/:splat 200'"
: >"$TMP/out/_redirects"
for i in $(seq 1 101); do printf '/d%s/*  /x  301\n' "$i" >>"$TMP/out/_redirects"; done
check
expect "101 dynamic rules fail" 1 "101 dynamic rules (limit 100)"
: >"$TMP/out/_redirects"
for i in $(seq 1 2001); do printf '/s%s  /x  301\n' "$i" >>"$TMP/out/_redirects"; done
check
expect "2001 static rules fail" 1 "2001 static rules (limit 2000)"

# 4. Wiring: the explorer deploy publishes the status build from its own export.
# shellcheck disable=SC2016 # literal workflow text
if grep -q 'gh workflow run status-page.yml .*-f export_run_id="$RUN_ID"' .github/workflows/explorer-deploy.yml &&
  grep -q 'run-id: ${{ inputs.export_run_id }}' .github/workflows/status-page.yml &&
  grep -q 'name: status-export' .github/workflows/explorer-deploy.yml &&
  grep -q 'name: status-export' .github/workflows/status-page.yml; then
  echo "ok: explorer-deploy.yml hands its export to status-page.yml"; pass=$((pass + 1))
else
  echo "FAIL: explorer-deploy.yml no longer hands its export to status-page.yml" >&2; fail=$((fail + 1))
fi

echo "status-pages-redirects-test: $pass passed, $fail failed"
[ "$fail" -eq 0 ]
