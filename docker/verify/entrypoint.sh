#!/usr/bin/env bash
set -euo pipefail

cd /workspace
git config --global --add safe.directory /workspace
git config --global --add safe.directory /history
# On a Linux Docker host the bind mounts keep the host owner, not this container's. A self-test that isolates git from the
# global and system config still has to read /workspace, and the environment is the one scope that isolation leaves in place.
export GIT_CONFIG_COUNT=2 GIT_CONFIG_KEY_0=safe.directory GIT_CONFIG_VALUE_0=/workspace GIT_CONFIG_KEY_1=safe.directory GIT_CONFIG_VALUE_1=/history
export ANSIBLE_LOCAL_TEMP=/tmp/ansible-local
export ANSIBLE_REMOTE_TEMP=/tmp/ansible-remote
# ansible.cfg names a vault_password_file that ansible-playbook opens even for
# --list-hosts; stub it as ci.yml does, never over a real one.
mkdir -p ~/.ansible
if [[ ! -e ~/.ansible/r1_vault_pass ]]; then
  printf '%s\n' 'ci-syntax-only' > ~/.ansible/r1_vault_pass
  chmod 600 ~/.ansible/r1_vault_pass
fi
BASE_SHA="$(git rev-parse HEAD)"
export BASE_SHA
export VERIFY_FAIL_ON_SKIP=1

echo "=== Pinned verifier toolchain ==="
printf 'go=%s node=%s pnpm=%s golangci-lint=%s\n' \
  "$(go version | awk '{print $3}')" "$(node --version)" "$(pnpm --version)" "$(golangci-lint version --short 2>/dev/null || golangci-lint version | awk 'NR == 1')"

echo "=== Install locked frontend dependencies ==="
# The store location arrives as npm_config_store_dir from verify-container.sh.
# Both node_modules trees live in named volumes that outlive the container, so
# a store path that differs from the one recorded in an existing tree makes
# pnpm 10 ask before purging it, and with no TTY that question aborts the run
# with ERR_PNPM_ABORTED_REMOVE_MODULES_DIR_NO_TTY. Answer it up front.
pnpm config set confirm-modules-purge false
if [[ -f web/explorer/pnpm-lock.yaml ]]; then
  pnpm --dir web/explorer install --frozen-lockfile
fi

echo "=== Workflow security ==="
zizmor --min-confidence medium .github/workflows/

echo "=== Secrets (real committed history) ==="
gitleaks detect --source /history --no-banner --redact --config /workspace/.gitleaks.toml

make verify

if ! git diff --exit-code --stat; then
  echo "verify-container: FAIL: a formatter or generator changed committed HEAD" >&2
  exit 1
fi

echo "verify-container: ALL LINUX CHECKS PASSED"
