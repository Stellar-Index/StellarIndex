#!/usr/bin/env bash
# resolve-pages-branch-test.sh — scripts/ci/resolve-pages-branch.sh labels
# production `main` (plus the reserved candidate label) only from
# refs/heads/main, labels a preview with its ref, and refuses a preview
# labelled `main`, the reserved candidate label, or an off-allowlist name.
#
# Run: bash scripts/ci/resolve-pages-branch-test.sh
set -uo pipefail

cd "$(dirname "$0")/../.." || exit 1
SCRIPT="$PWD/scripts/ci/resolve-pages-branch.sh"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

pass=0
fail=0
# shellcheck source=scripts/ci/lib/test-expect.sh
. "$PWD/scripts/ci/lib/test-expect.sh"

# run <environment> <ref name>; ENVOUT holds what it wrote to GITHUB_ENV.
run() {
  : >"$TMP/env"
  OUT="$(env DEPLOY_ENVIRONMENT="$1" GITHUB_REF="refs/heads/$2" GITHUB_REF_NAME="$2" \
    GITHUB_ENV="$TMP/env" bash "$SCRIPT" 2>&1)"
  RC=$?
  ENVOUT="$(cat "$TMP/env")"
}
has_env() {
  if [ "$ENVOUT" = "$2" ]; then echo "ok: $1"; pass=$((pass + 1)); else
    echo "FAIL: $1 — GITHUB_ENV was '$ENVOUT'" >&2; fail=$((fail + 1)); fi
}

run production main
expect "production from main" 0
has_env "production exports main and the candidate label" "CANDIDATE_BRANCH=status-candidate
BRANCH=main"
run production topic
expect "production from another ref is refused" 1 "Refusing a production deploy"
run preview topic/x
expect "preview from a branch" 0
has_env "preview is labelled with its ref" "BRANCH=topic/x"
run preview main
expect "preview labelled main is refused" 1 "publishes that label as production"
run preview status-candidate
expect "preview labelled with the candidate label is refused" 1 "reserved for the production candidate"
run preview 'a;b'
expect "an off-allowlist label is refused" 1 "outside"

echo "resolve-pages-branch-test: $pass passed, $fail failed"
[ "$fail" -eq 0 ]
