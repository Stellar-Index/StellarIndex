#!/usr/bin/env bash
# Probes a status-hostname deploy (production or preview URL) after
# status-page.yml publishes it: the status surface answers 200 from the
# deploy, every other path 301s to the site with path and query intact, and
# the error beacon still reaches its Function. Exits non-zero on any miss.
set -euo pipefail
usage='usage: status-host-smoke.sh <deploy url> <site origin> <status build dir>'
base="${1:?$usage}"
base="${base%/}"
site="${2:?$usage}"
out="${3:?$usage}"
fails=0
body="$(mktemp)"
trap 'rm -f "$body"' EXIT

bad() { echo "::error::status smoke: $*" >&2; fails=$((fails + 1)); }
# probe <path> → "<code> <redirect url>", body in $body; no redirect following.
probe() { curl -s -o "$body" -w '%{http_code} %{redirect_url}' --max-time 30 "$base$1" || true; }
# want <path> <code> [redirect url]
want() {
  local got
  got="$(probe "$1")"
  [ "$got" = "$2 ${3:-}" ] || bad "$1 answered '$got', want '$2 ${3:-}'"
}

# A fresh deploy can take a few seconds to answer everywhere.
for _ in 1 2 3 4 5 6; do
  got="$(probe /)"
  [ "$got" = "200 " ] && grep -q '<title>Status · ' "$body" && break
  sleep 10
done
if [ "$got" != "200 " ] || ! grep -q '<title>Status · ' "$body"; then
  bad "/ answered '$got' without the status page title"
fi

asset="$(grep -oE '/_next/static/[^"]+\.js' "$out/status/index.html" | awk 'NR==1')"
if [ -z "$asset" ]; then bad "no /_next/static script in $out/status/index.html"; else want "$asset" 200; fi
want /status 301 "$base/status/"
want /incident/x 301 "$base/status/incident/x"
want '/assets/?a=1' 301 "$site/assets/?a=1"
want /client-errors 405

[ "$fails" -eq 0 ] || { echo "status-host-smoke: $fails failure(s) against $base" >&2; exit 1; }
echo "status-host-smoke: OK against $base"
