#!/usr/bin/env bash
# Refuses an `export_run_id` that status-page.yml would publish unless the run
# is an explorer-deploy.yml dispatch of this repository that has not failed,
# and, for production, ran on main. The explorer run dispatches the status
# deploy from its own last job, so it is normally still in progress here.
# Needs GH_TOKEN (actions: read) and REPO; reads `gh api`.
set -euo pipefail
usage='usage: status-export-provenance.sh <run id> <production|preview>'
id="${1:?$usage}"
env="${2:?$usage}"
die() { echo "::error::export_run_id $id: $*" >&2; exit 1; }
[[ "$id" =~ ^[0-9]+$ ]] || die "not a run id"
run="$(gh api "repos/$REPO/actions/runs/$id")" || die "run not readable in $REPO"
field() { jq -r "$1 // \"\"" <<<"$run"; }

[ "$(field .path)" = .github/workflows/explorer-deploy.yml ] || die "is a run of '$(field .path)', not explorer-deploy.yml"
[ "$(field .event)" = workflow_dispatch ] || die "was triggered by '$(field .event)', not workflow_dispatch"
[ "$(field .repository.full_name)" = "$REPO" ] || die "belongs to '$(field .repository.full_name)'"
[ "$(field .head_repository.full_name)" = "$REPO" ] || die "ran code from '$(field .head_repository.full_name)'"
case "$(field .status)/$(field .conclusion)" in
  in_progress/ | completed/success) ;;
  *) die "is $(field .status)/$(field .conclusion); want in_progress or completed/success" ;;
esac
if [ "$env" = production ] && [ "$(field .head_branch)" != main ]; then
  die "ran on '$(field .head_branch)'; production publishes only exports built from main"
fi
echo "export_run_id $id: explorer-deploy.yml on $(field .head_branch) @ $(field .head_sha)"
