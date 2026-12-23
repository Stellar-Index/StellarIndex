#!/usr/bin/env bash
# check-change-class-test.sh — fixture tests for the CI path-filter
# decision core (scripts/ci/check-change-class.sh, mirrors ci.yml's
# `preflight` job's path-filter rules).
#
# The two load-bearing cases: a docs-only diff
# must classify as "skip the integration shards" and an
# internal/storage diff must classify as "do not skip" — get the second
# one wrong and the shard matrix (the only real coverage for the
# sponsors/markets/blend regression class) silently stops
# running on the changes that need it most.
#
# Run: bash scripts/ci/check-change-class-test.sh
set -uo pipefail

cd "$(dirname "$0")/../.." || exit 1
CHECK="$PWD/scripts/ci/check-change-class.sh"

pass=0
fail=0
asserts=0

# run <class> <file> [<file> ...] — via argv (no stdin involved)
# argv cases detach stdin: the script drains any non-tty stdin, which an
# inherited open pipe never closes.
run() {
  local class="$1"; shift
  OUT="$(bash "$CHECK" "$class" "$@" 2>&1 </dev/null)"
  RC=$?
}

# run_stdin <class> <newline-separated files>
run_stdin() {
  local class="$1" files="$2"
  OUT="$(printf '%s\n' "$files" | bash "$CHECK" "$class" 2>&1)"
  RC=$?
}

expect() {
  local name="$1" want_rc="$2"
  asserts=$((asserts + 1))
  if [ "$RC" -eq "$want_rc" ]; then
    echo "ok: $name"
    pass=$((pass + 1))
  else
    echo "FAIL: $name — exit $RC, want $want_rc" >&2
    printf '%s\n' "$OUT" | sed 's/^/    /' >&2
    fail=$((fail + 1))
  fi
}

# ── The two named scenarios ─────────────────────────────────────────

run integration "docs/architecture/lexicon.md" "CHANGELOG.md" "docs/contributing/local-verification.md"
expect "docs-only diff: integration class does NOT match (shards may be skipped)" 1

run integration "internal/storage/pricebook.go"
expect "internal/storage diff: integration class MATCHES (shards must run)" 0

# ── Every listed integration-triggering location ────────────────────

run integration "internal/pipeline/router.go"
expect "internal/pipeline/** does not trigger integration (nightly covers it)" 1

run integration "internal/sources/kraken/decode.go"
expect "internal/sources/** does not trigger integration (nightly covers it)" 1

# The served API surface runs the shards, subpackages included.
run integration "internal/api/v1/handlers.go"
expect "API handler change triggers integration" 0
run integration "internal/api/v1/middleware/cors.go"
expect "internal/api/v1 subpackage change triggers integration" 0
run go "internal/api/v1/handlers.go"
expect "API handler change runs the go class" 0

run integration "internal/api/streaming/redispub/publisher.go"
expect "internal/api outside v1 does not trigger integration (nightly covers it)" 1

# A test-only change to a nightly-only package runs its unit tests, not Docker.
run integration "internal/auth/keys_test.go"
expect "test-only change outside the class does not trigger integration" 1
run go "internal/auth/keys_test.go"
expect "test-only change runs the go class" 0

run integration "docs/contributing/local-verification.md"
expect "docs-only change does not trigger integration" 1
run go "docs/contributing/local-verification.md"
expect "docs-only change does not run the go class" 1

run integration "migrations/0160_add_column.up.sql"
expect "migrations/** triggers integration" 0

run integration "test/integration/markets_test.go"
expect "test/integration/** triggers integration" 0

run integration "go.mod"
expect "go.mod triggers integration" 0

# The other INT_TEST_PKGS directories. A package the Docker suite BUILDS but
# whose directory no classifier names has its `//go:build integration` tests
# compiled by the unconditional compile gate and executed by nothing for a
# diff confined to it — scripts/ops/fx-history-backfill (the money
# invariant), cmd/stellarindex-ops and
# internal/ops/archive were that same hole, found one package at a time.

run integration "scripts/ops/fx-history-backfill/main.go"
expect "scripts/ops/** triggers integration (INT_TEST_PKGS member)" 0

run integration "cmd/stellarindex-ops/main.go"
expect "cmd/stellarindex-ops/** triggers integration (INT_TEST_PKGS member)" 0

# test/integration drives the ClickHouse derives through chops.Run.
run integration "internal/ops/chops/ch_cap67_movements.go"
expect "internal/ops/chops/** triggers integration (driven by test/integration)" 0

run integration "internal/lendinginterest/fold.go"
expect "internal/lendinginterest/** triggers integration (its end-to-end test is in test/integration)" 0

run integration "internal/aggregate/collateraljump/detector.go"
expect "internal/aggregate/collateraljump/** triggers integration (its end-to-end test is in test/integration)" 0

run integration "internal/aggregate/oraclestreams/registry.go"
expect "internal/aggregate/oraclestreams/** triggers integration (its end-to-end test is in test/integration)" 0

run integration "internal/aggregate/orchestrator/window_coverage.go"
expect "internal/aggregate/orchestrator/** triggers integration (INT_TEST_PKGS member)" 0

run integration "internal/ops/archive/reader.go"
expect "internal/ops/archive/** triggers integration (INT_TEST_PKGS member)" 0

run integration "test/harness/timescale.go"
expect "test/harness/** triggers integration (INT_TEST_PKGS member)" 0

# Precision on the widened prefixes: scripts/ OUTSIDE ops/ must stay out of
# the class — widening to the parent would pay the Docker round-trip for
# every CI-script edit. internal/ is matched as a whole: the
# integration suite's transitive dependency closure covers 40+ of the ~53
# top-level internal/ packages, and enumerating a hand-picked subset is what
# let internal/projector and internal/dispatcher drift out of this
# classifier while prepush's kept them.

run integration "internal/ops/runbook.go"
expect "internal/ops outside archive/ does not trigger integration" 1

for f in go.sum Makefile scripts/ci/integration-shard.sh .github/workflows/ci.yml \
  deploy/clickhouse/account_activity.sql deploy/clickhouse/lake-slice-check.sh configs/ansible/roles/redis-sentinel/templates/users.acl.j2; do
  run integration "$f"
  expect "$f triggers integration (shard script / integration test input)" 0
done

run integration "scripts/ci/check-change-class.sh"
expect "scripts/ci (not scripts/ops) does NOT trigger integration" 1

# ── Precision: a .go file inside internal/ but outside the historically
# enumerated subtrees must trigger BOTH classes — internal/** is matched as
# a whole for `integration`, not just storage/pipeline/sources/api.
run integration "internal/platform/logging.go"
expect "internal/platform outside postgresstore/ does not trigger integration" 1

run go "internal/platform/logging.go"
expect "internal/platform DOES trigger the go class" 0

run go "cmd/stellarindex-api/main.go"
expect "cmd/**/*.go triggers the go class" 0

run go "go.sum"
expect "go.sum triggers the go class" 0

# The trigger-class guard runs only in the go-gated test job and reads these.
run go "Makefile"
expect "a Makefile-only diff (INT_TEST_PKGS edit) triggers the go class" 0

run go ".github/workflows/ci.yml"
expect "a ci.yml-only diff triggers the go class" 0

run go "scripts/ci/check-change-class.sh"
expect "a check-change-class.sh-only diff triggers the go class" 0

run go "scripts/ci/prepush-integration-required.sh"
expect "a prepush-integration-required.sh-only diff triggers the go class" 0

run go "scripts/dev/third-party-notices.py"
expect "a third-party-notices.py-only diff triggers the go class" 0

run go "scripts/dev/docs-api.sh"
expect "another scripts/dev script does NOT trigger the go class" 1

run go "scripts/ci/lint-docs.sh"
expect "another scripts/ci script does NOT trigger the go class" 1

run go "docs/architecture/lexicon.md"
expect "a markdown file does NOT trigger the go class" 1

# go:embed inputs and testdata/ fixtures are not *.go files but Go tests
# read them; a diff confined to one must still run the test job.
run go "internal/sources/external/binance/pairs.yaml"
expect "binance pairs.yaml (go:embed input) triggers the go class" 0

run go "internal/sources/external/forex/circulation_data.csv"
expect "forex circulation_data.csv (go:embed input) triggers the go class" 0

run go "internal/currency/data/seed.yaml"
expect "currency seed.yaml (go:embed input) triggers the go class" 0

run go "internal/incidents/data/2026-05-06-postgres-lock-table-full.md"
expect "internal/incidents/data/** (go:embed input) triggers the go class" 0

run go "internal/protocolincidents/data/2026-08-25-comet-pool-exploit.json"
expect "internal/protocolincidents/data/** (go:embed input) triggers the go class" 0

run web "internal/protocolincidents/data/2026-08-25-comet-pool-exploit.json"
expect "internal/protocolincidents/data/** (read by the explorer build) triggers the web class" 0

run go "internal/storage/clickhouse/testdata/contract_register.wasm"
expect "a nested testdata/** fixture triggers the go class" 0

run go "internal/sources/external/binance/README.md"
expect "a non-embedded sibling of an embed input does NOT trigger the go class" 1

# ── web / ansible classes ────────────────────────────────────────────

run web "web/explorer/src/app/page.tsx"
expect "web/** triggers the web class" 0

run web "openapi/stellar-index.v1.yaml"
expect "openapi/** triggers the web class" 0

run web "docs/reference/api/README.md"
expect "docs/reference/api (not web/ or openapi/) does NOT trigger the web class" 1

# Files outside web/ that explorer tests, its build or its postbuild read.
for f in CHANGELOG.md docs/adr/0001-x.md docs/architecture/overview.md \
  docs/blog/post.md docs/operations/api-explorer-coverage.md \
  internal/incidents/data/2026-01-01-x.md internal/storage/timescale/cursors.go \
  scripts/ci/explorer-file-budget.sh scripts/ci/explorer-seo-lint.sh \
  scripts/ci/explorer-openapi-check.sh scripts/ci/explorer-shell-fallback-check.sh \
  scripts/ci/check-redirects-cap.sh .github/workflows/ci.yml; do
  run web "$f"
  expect "$f (read by the explorer) triggers the web class" 0
done

# The docs loaders read top-level files only.
for f in docs/operations/runbooks/x.md docs/architecture/sub/x.md \
  scripts/ci/explorer-seo-lint-test.sh internal/storage/timescale/other.go; do
  run web "$f"
  expect "$f does NOT trigger the web class" 1
done

run ansible "configs/ansible/roles/monitoring/tasks/main.yml"
expect "configs/ansible/** triggers the ansible class" 0

# clickhouse-exporter-test.sh (ansible-check job) reads the scrape config
# and both rule trees, so those trigger the class too.
run ansible "configs/prometheus/rules.r1/alerts.yml"
expect "configs/prometheus/** triggers the ansible class" 0

run ansible "deploy/monitoring/rules/clickhouse.yml"
expect "deploy/monitoring/** triggers the ansible class" 0

# ansible-usd-peg-network-gate-test.sh byte-compares the role's render against this fixture.
run ansible "internal/config/testdata/ansible-pubnet-pegs.toml"
expect "the pubnet peg render fixture triggers the ansible class" 0

run ansible "configs/alertmanager/alertmanager.yml"
expect "configs/alertmanager (not ansible/prometheus) does NOT trigger the ansible class" 1

run ansible "deploy/clickhouse/tier1_schema.sql"
expect "deploy/ outside monitoring/ does NOT trigger the ansible class" 1

# ── Class matrix: a docs-only, web-only, ansible-only and mixed diff
# each trigger exactly the classes whose jobs can be affected ─────────

matrix() { # <label> <expected go,integration,web,ansible as 0/1 exit codes> <files...>
  local label="$1" eg="$2" ei="$3" ew="$4" ea="$5"; shift 5
  run go "$@"; expect "$label: go" "$eg"
  run integration "$@"; expect "$label: integration" "$ei"
  run web "$@"; expect "$label: web" "$ew"
  run ansible "$@"; expect "$label: ansible" "$ea"
}
matrix "docs-only" 1 1 1 1 docs/contributing/x.md README.md
matrix "web-only" 1 1 0 1 web/explorer/src/app/page.tsx
matrix "ansible-only" 1 1 1 0 configs/ansible/roles/a/tasks/main.yml
matrix "docs + go (mixed) must run go and integration" 0 0 1 1 docs/x.md internal/storage/timescale/h.go
matrix "openapi runs go and web, not integration" 0 1 0 1 openapi/stellar-index.v1.yaml

# Non-Go inputs the integration suite reads at run time.
run integration "configs/ansible/roles/archival-node/tasks/10-observability.yml"
expect "10-observability.yml (pg_migrations_test runs its probe SQL) triggers integration" 0
run integration "scripts/ci/lint-migrations.sh"
expect "lint-migrations.sh (TestMoneyColumnsAreNumeric reads its stems) triggers integration" 0
run integration "test/fixtures/reflector/v6/x.json"
expect "test/fixtures/** (completeness_test reads it) triggers integration" 0

# ── ci.yml's resolve step: go_pkgs must not hang off the go class ───
# Go tests read migrations/, configs/ and docs/ too, so a diff that sets
# go=false must still ask the selector. Runs the step's own script with a
# stub selector.
resolve_go_pkgs() { # <FILTER_GO> → RESOLVED_GO_PKGS
  local tmp
  tmp="$(mktemp -d)"
  awk '
    /^      - name: Resolve preflight outputs$/ { in_step = 1; next }
    in_step && /^        run: \|$/ { in_run = 1; next }
    in_run && /^[[:space:]]*$/ { print ""; next }
    in_run && !/^          / { exit }
    in_run { sub(/^          /, ""); print }
  ' .github/workflows/ci.yml >"$tmp/resolve.sh"
  printf '#!/bin/sh\necho ./...\n' >"$tmp/go"
  chmod +x "$tmp/go"
  : >"$tmp/out"
  PATH="$tmp:$PATH" GITHUB_OUTPUT="$tmp/out" RESOLVED="$(git rev-parse HEAD)" \
    FILTER_INTEGRATION=false FILTER_GO="$1" FILTER_WEB=false FILTER_ANSIBLE=false \
    bash "$tmp/resolve.sh" >/dev/null 2>&1 </dev/null
  RC=$?
  RESOLVED_GO_PKGS="$(sed -n 's/^go_pkgs=//p' "$tmp/out")"
  OUT="script lines: $(wc -l <"$tmp/resolve.sh"); go_pkgs='${RESOLVED_GO_PKGS}'"
  rm -rf "$tmp"
}
resolve_go_pkgs false
[ "$RC" -eq 0 ] && [ "$RESOLVED_GO_PKGS" = "./..." ] && RC=0 || RC=1
expect "resolve step: go=false (a migrations/configs/docs-only diff) still sets go_pkgs from the selector" 0

# ── stdin path (the real `git diff --name-only | check-change-class.sh`
# call shape used in ci.yml) ─────────────────────────────────────────

run_stdin integration "$(printf 'CHANGELOG.md\ndocs/foo.md\n')"
expect "stdin: docs-only diff does not trigger integration" 1

run_stdin integration "$(printf 'internal/storage/x.go\ninternal/platform/y.go\n')"
expect "stdin: a mixed diff containing one storage file DOES trigger integration" 0

# ── Fail-closed on malformed calls ──────────────────────────────────

OUT="$(bash "$CHECK" 2>&1 </dev/null)"; RC=$?
expect "no class argument at all → usage error, not a silent skip" 2

OUT="$(bash "$CHECK" not-a-real-class "internal/storage/x.go" 2>&1 </dev/null)"; RC=$?
expect "unknown class name → usage error" 2

OUT="$(: | bash "$CHECK" integration 2>&1)"; RC=$?
expect "empty diff (zero files) → usage error, never read as 'nothing changed, skip'" 2

echo
echo "check-change-class-test: ${pass} passed, ${fail} failed, ${asserts} assertions requested"
if [ "$asserts" -lt 100 ]; then
  echo "check-change-class-test: FAIL — only ${asserts} assertions ran; cases have been lost" >&2
  exit 1
fi
[ "$fail" -eq 0 ] || exit 1
