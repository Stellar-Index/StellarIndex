#!/usr/bin/env bash
# wait-build-warm-test.sh — scripts/ci/wait-build-warm.sh returns once readyz
# reports the build warm done or off, keeps polling while it runs or readyz is
# unreadable, and warns but never fails past its cap or on an API without the
# field. Also pins that deploy.yml's explorer job runs it before dispatching
# the prerender. No network: `curl` and `sleep` are stubs on PATH.
#
# Run: bash scripts/ci/wait-build-warm-test.sh
set -uo pipefail

cd "$(dirname "$0")/../.." || exit 1
SCRIPT="${WAIT_BUILD_WARM_SCRIPT:-$PWD/scripts/ci/wait-build-warm.sh}"
WORKFLOW="${WORKFLOW:-.github/workflows/deploy.yml}"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

pass=0; fail=0
ok()  { pass=$((pass + 1)); echo "  ok   — $1"; }
bad() { fail=$((fail + 1)); echo "  FAIL — $1"; }

mkdir -p "$TMP/bin"
# curl stub: pops the next line of $STUB/seq (the last repeats). "rc=N" exits N
# with no body; anything else is printed as the readyz body.
cat >"$TMP/bin/curl" <<'EOF'
#!/usr/bin/env bash
echo x >>"$STUB/polls"
line="$(head -1 "$STUB/seq")"
if [ "$(wc -l <"$STUB/seq")" -gt 1 ]; then sed 1d "$STUB/seq" >"$STUB/seq.n"; mv "$STUB/seq.n" "$STUB/seq"; fi
case "$line" in rc=*) exit "${line#rc=}" ;; esac
printf '%s\n' "$line"
EOF
cat >"$TMP/bin/sleep" <<'EOF'
#!/usr/bin/env bash
echo "$1" >>"$STUB/sleeps"
EOF
chmod +x "$TMP/bin/curl" "$TMP/bin/sleep"

body() { printf '{"data":{"status":"ok"%s}}' "${1:+,\"warm\":\"$1\"}"; }

# run_case <name> <seq lines...>; sets RC, OUT, POLLS.
run_case() {
  local name="$1"; shift
  export STUB="$TMP/$name"
  mkdir -p "$STUB"
  printf '%s\n' "$@" >"$STUB/seq"
  : >"$STUB/polls"; : >"$STUB/sleeps"
  OUT="$(env PATH="$TMP/bin:$PATH" API_BASE=https://api.example.invalid WAIT_MAX_SECONDS=60 \
    WAIT_INTERVAL_SECONDS=30 bash "$SCRIPT" 2>&1)"
  RC=$?
  POLLS="$(wc -l <"$STUB/polls" | tr -d ' ')"
}

run_case finished "$(body running)" "$(body running)" "$(body 'done')"
if [ "$RC" -eq 0 ] && [ "$POLLS" -eq 3 ] && [[ "$OUT" == *"build warm: done after 60s"* ]]; then
  ok "waits while running, returns on done"
else bad "done (rc=$RC polls=$POLLS out=$OUT)"; fi

run_case off "$(body off)"
if [ "$RC" -eq 0 ] && [ "$POLLS" -eq 1 ]; then ok "off returns at once"
else bad "off (rc=$RC polls=$POLLS)"; fi

run_case unreadable "rc=7" "not json" "$(body 'done')"
if [ "$RC" -eq 0 ] && [ "$POLLS" -eq 3 ]; then ok "an unreachable or unparsable readyz keeps polling"
else bad "unreadable (rc=$RC polls=$POLLS out=$OUT)"; fi

run_case capped "$(body running)"
if [ "$RC" -eq 0 ] && [ "$POLLS" -eq 3 ] && [[ "$OUT" == *"::warning::build warm still 'running' after 60s"* ]]; then
  ok "past the cap it warns and proceeds"
else bad "capped (rc=$RC polls=$POLLS out=$OUT)"; fi

run_case incomplete "$(body running)" "$(body incomplete)"
if [ "$RC" -eq 0 ] && [ "$POLLS" -eq 2 ] && [[ "$OUT" == *"::warning::build warm ended incomplete"* ]]; then
  ok "incomplete warns and proceeds at once, like a timeout"
else bad "incomplete (rc=$RC polls=$POLLS out=$OUT)"; fi

run_case absent "$(body)"
if [ "$RC" -eq 0 ] && [ "$POLLS" -eq 1 ] && [[ "$OUT" == *"::warning::"*"no warm field"* ]]; then
  ok "an API without the field is not waited on"
else bad "absent (rc=$RC polls=$POLLS out=$OUT)"; fi

# deploy.yml: the explorer job waits on the warm before it dispatches.
if python3 - "$WORKFLOW" <<'PY'; then ok "deploy.yml explorer job waits before dispatching"; else bad "deploy.yml explorer job does not run wait-build-warm.sh before gh workflow run"; fi
import sys, yaml
steps = yaml.safe_load(open(sys.argv[1]))["jobs"]["explorer"]["steps"]
runs = [s.get("run", "") for s in steps]
wait = next((i for i, r in enumerate(runs) if "scripts/ci/wait-build-warm.sh" in r), None)
dispatch = next((i for i, r in enumerate(runs) if "gh workflow run explorer-deploy.yml" in r), None)
sys.exit(0 if wait is not None and dispatch is not None and wait < dispatch else 1)
PY

echo "wait-build-warm-test: ${pass} passed, ${fail} failed"
[ "$fail" -eq 0 ]
