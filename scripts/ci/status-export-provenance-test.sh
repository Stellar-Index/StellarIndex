#!/usr/bin/env bash
# status-export-provenance-test.sh — canned `gh api` run records for
# scripts/ci/status-export-provenance.sh: an in-progress or successful
# explorer-deploy.yml dispatch on main passes; any other workflow, event,
# repository, failed run, or a non-main production export is refused.
#
# Run: bash scripts/ci/status-export-provenance-test.sh
set -uo pipefail

cd "$(dirname "$0")/../.." || exit 1
SCRIPT="$PWD/scripts/ci/status-export-provenance.sh"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

pass=0
fail=0
# shellcheck source=scripts/ci/lib/test-expect.sh
. "$PWD/scripts/ci/lib/test-expect.sh"

mkdir -p "$TMP/bin"
# gh stub: prints $TMP/run.json for `gh api repos/<REPO>/actions/runs/<id>`.
# shellcheck disable=SC2016 # expands in the stub, not here
printf '#!/usr/bin/env bash\n[ "$2" = "repos/$REPO/actions/runs/42" ] || exit 1\ncat "%s/run.json"\n' "$TMP" >"$TMP/bin/gh"
chmod +x "$TMP/bin/gh"

# record <jq edits>: the canned run is a healthy in-progress dispatch on main.
record() {
  jq -n '{path: ".github/workflows/explorer-deploy.yml", event: "workflow_dispatch",
    status: "in_progress", conclusion: null, head_branch: "main", head_sha: "abc",
    repository: {full_name: "org/repo"}, head_repository: {full_name: "org/repo"}}' |
    jq "${1:-.}" >"$TMP/run.json"
}
run() { OUT="$(env PATH="$TMP/bin:$PATH" REPO=org/repo bash "$SCRIPT" "$@" 2>&1)"; RC=$?; }

record; run 42 production
expect "in-progress dispatch on main passes" 0 "explorer-deploy.yml on main"
record '.status = "completed" | .conclusion = "success"'; run 42 production
expect "completed successful run passes" 0
record '.head_branch = "topic"'; run 42 preview
expect "preview may publish a branch export" 0
record '.head_branch = "topic"'; run 42 production
expect "production refuses a non-main export" 1 "production publishes only exports built from main"
record '.path = ".github/workflows/ci.yml"'; run 42 production
expect "another workflow's run is refused" 1 "not explorer-deploy.yml"
record '.event = "push"'; run 42 production
expect "a non-dispatch run is refused" 1 "not workflow_dispatch"
record '.head_repository.full_name = "fork/repo"'; run 42 production
expect "a fork's code is refused" 1 "ran code from 'fork/repo'"
record '.repository.full_name = "other/repo"'; run 42 production
expect "another repository's run is refused" 1 "belongs to 'other/repo'"
record '.status = "completed" | .conclusion = "failure"'; run 42 production
expect "a failed run is refused" 1 "completed/failure"
record '.status = "queued"'; run 42 production
expect "a queued run is refused" 1 "queued/"
record; run 43 production
expect "an unreadable run is refused" 1 "run not readable"
run 4x2 production
expect "a non-numeric id is refused" 1 "not a run id"

echo "status-export-provenance-test: $pass passed, $fail failed"
[ "$fail" -eq 0 ]
