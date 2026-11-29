#!/usr/bin/env bash
# ansible-api-trusted-proxy-test.sh — an inventory that binds the API off
# loopback is fronted by a proxy on another address, and must name that
# address as trusted. With the role default (loopback) the API ignores
# X-Forwarded-For from it, every client resolves to the proxy's address, and
# all of them share one rate-limit bucket.
#
# Structural only (grep over the real files): no hosts, no ansible run.
set -uo pipefail

cd "$(dirname "$0")/../.." || exit 1
TEMPLATE="configs/ansible/roles/archival-node/templates/stellarindex.toml.j2"
DEFAULTS="configs/ansible/roles/archival-node/defaults/main.yml"
VAR=stellarindex_api_trusted_proxy_cidrs

pass=0; fail=0
ok()  { pass=$((pass + 1)); echo "  ok   — $1"; }
bad() { fail=$((fail + 1)); echo "  FAIL — $1"; }

if grep -qE "^trusted_proxy_cidrs[[:space:]]*=[[:space:]]*\{\{[[:space:]]*${VAR}[[:space:]]*\|[[:space:]]*to_json" "$TEMPLATE"; then
  ok "$TEMPLATE: trusted_proxy_cidrs derives from $VAR"
else
  bad "$TEMPLATE: trusted_proxy_cidrs is not templated from $VAR — an inventory cannot name its proxy"
fi

if grep -qE "^${VAR}:[[:space:]]*\[\"127\.0\.0\.1/32\"\]" "$DEFAULTS"; then
  ok "$DEFAULTS: $VAR defaults to loopback"
else
  bad "$DEFAULTS: $VAR is missing or does not default to loopback only"
fi

seen=0
for inv in configs/ansible/inventory/*.example.yml; do
  [ -e "$inv" ] || continue
  grep -qE '^[[:space:]]*stellarindex_api_listen_addr:[[:space:]]*"?0\.0\.0\.0:' "$inv" || continue
  seen=$((seen + 1))
  if grep -qE "^[[:space:]]*${VAR}:[[:space:]]*\[\"[0-9]" "$inv"; then
    ok "$inv: binds the API off loopback and names its proxy"
  else
    bad "$inv: binds the API on 0.0.0.0 but does not set $VAR"
  fi
done
if [ "$seen" -gt 0 ]; then
  ok "$seen example inventor(ies) bind the API off loopback"
else
  bad "no example inventory binds the API off loopback — the check above tested nothing"
fi

# 01-preflight.yml's assert, run for real (ansible-playbook -c local) against the role defaults.
PREFLIGHT="configs/ansible/roles/archival-node/tasks/01-preflight.yml"
TASK_NAME="Verify the API trusts the proxy that actually fronts it"
if ! command -v ansible-playbook >/dev/null; then
  bad "ansible-playbook not on PATH (this test must not pass vacuously)"
else
  TMP="$(mktemp -d)"; trap 'rm -rf "$TMP"' EXIT
  R="$TMP/roles/archival-node"
  mkdir -p "$R/tasks" "$R/defaults"
  cp "$DEFAULTS" "$R/defaults/"
  awk -v n="- name: $TASK_NAME" '$0 == n {p=1} p && /^$/ {exit} p' "$PREFLIGHT" > "$R/tasks/main.yml"
  if grep -q 'ansible.builtin.assert' "$R/tasks/main.yml"; then
    printf -- '- hosts: localhost\n  connection: local\n  gather_facts: false\n  roles: [archival-node]\n' > "$TMP/play.yml"
    assert_rc() { # <extra-vars...> -> ansible-playbook exit code, output in $OUT
      OUT="$(ANSIBLE_ROLES_PATH="$TMP/roles" ANSIBLE_LOCALHOST_WARNING=false ANSIBLE_INVENTORY_UNPARSED_WARNING=false \
        ansible-playbook -i localhost, "$TMP/play.yml" "$@" 2>&1)"
    }
    passes() { # <name> <extra-vars...>
      local name="$1"; shift
      if assert_rc "$@"; then ok "$name passes the assert"; else bad "$name failed the assert: $OUT"; fi
    }
    passes "role defaults (loopback bind, loopback proxy)"
    assert_rc -e 'stellarindex_api_listen_addr=0.0.0.0:3000'; rc=$?
    if [ $rc -ne 0 ] && grep -q 'names only loopback' <<<"$OUT"; then
      ok "a 0.0.0.0 bind with loopback-only trusted proxies fails the play"
    else
      bad "a 0.0.0.0 bind with loopback-only trusted proxies did not fail (rc=$rc): $OUT"
    fi
    passes "a 0.0.0.0 bind with a named proxy" \
      -e 'stellarindex_api_listen_addr=0.0.0.0:3000' -e '{"stellarindex_api_trusted_proxy_cidrs":["10.0.0.1/32"]}'
    passes "an IPv6 loopback bind with loopback-only trusted proxies" -e 'stellarindex_api_listen_addr=[::1]:3000'
    passes "a 0.0.0.0 bind on a host without the stellarindex services" \
      -e 'stellarindex_api_listen_addr=0.0.0.0:3000' -e 'run_stellarindex=false'
  else
    bad "no '$TASK_NAME' assert in $PREFLIGHT"
  fi
fi

echo "ansible-api-trusted-proxy-test: $pass passed, $fail failed"
[ "$fail" -eq 0 ]
