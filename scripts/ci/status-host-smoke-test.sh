#!/usr/bin/env bash
# status-host-smoke-test.sh — scripts/ci/status-host-smoke.sh passes a deploy
# that serves the status surface and redirects the rest, and fails when an
# asset is redirected, the catch-all drops the query, the root is not the
# status page, or the beacon Function is bypassed. `curl` and `sleep` are
# stubs on PATH answering from a table.
#
# Run: bash scripts/ci/status-host-smoke-test.sh
set -uo pipefail

cd "$(dirname "$0")/../.." || exit 1
SCRIPT="$PWD/scripts/ci/status-host-smoke.sh"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

pass=0
fail=0
# shellcheck source=scripts/ci/lib/test-expect.sh
. "$PWD/scripts/ci/lib/test-expect.sh"

D=https://abc.status.pages.example
S=https://site.example
mkdir -p "$TMP/bin" "$TMP/out/status"
printf '<script src="/_next/static/chunks/a1.js"></script>\n' >"$TMP/out/status/index.html"

# curl stub: looks the URL up in $TABLE ("<url> <code> <redirect|-> <body|->").
cat >"$TMP/bin/curl" <<'EOF'
#!/usr/bin/env bash
out=/dev/null
while [ $# -gt 1 ]; do [ "$1" = -o ] && out="$2"; shift; done
line="$(awk -v u="$1" '$1 == u' "$TABLE")"
[ -n "$line" ] || { printf '000 '; exit 7; }
read -r _ code redirect page <<<"$line"
[ "$page" = - ] && page=""
[ "$redirect" = - ] && redirect=""
printf '%s' "${page//_/ }" >"$out"
printf '%s %s' "$code" "$redirect"
EOF
printf '#!/usr/bin/env bash\n' >"$TMP/bin/sleep"
chmod +x "$TMP/bin/curl" "$TMP/bin/sleep"

healthy() {
  cat <<EOF
$D/ 200 - <title>Status_·_Stellar_Index</title>
$D/_next/static/chunks/a1.js 200 - -
$D/status 301 $D/status/ -
$D/incident/x 301 $D/status/incident/x -
$D/assets/?a=1 301 $S/assets/?a=1 -
$D/client-errors 405 - -
EOF
}
# run <sed edit to the healthy table>
run() {
  healthy | sed "${1:-}" >"$TMP/table"
  OUT="$(env PATH="$TMP/bin:$PATH" TABLE="$TMP/table" bash "$SCRIPT" "$D/" "$S" "$TMP/out" 2>&1)"
  RC=$?
}

run
expect "a healthy deploy passes" 0 "status-host-smoke: OK"
run "s#^$D/_next/static/chunks/a1.js 200 -#$D/_next/static/chunks/a1.js 301 $S/_next/static/chunks/a1.js#"
expect "a redirected asset fails" 1 "a1.js answered '301"
run "s#$S/assets/?a=1#$S/assets/#"
expect "a dropped query fails" 1 "/assets/?a=1 answered"
run "s#<title>Status_#<title>Assets_#"
expect "a root that is not the status page fails" 1 "without the status page title"
run "s#^$D/client-errors 405#$D/client-errors 301#"
expect "a bypassed beacon Function fails" 1 "/client-errors answered '301"
run "\\#^$D/status 301#d"
expect "an unreachable path fails" 1 "/status answered '000"
expect "  ... and only that path" 1 "1 failure(s)"

echo "status-host-smoke-test: $pass passed, $fail failed"
[ "$fail" -eq 0 ]
