#!/usr/bin/env bash
# wait-build-warm.sh — wait until the API at $API_BASE reports its post-start
# warm of the explorer build's reads finished (/v1/readyz `warm` is done or
# off), so the explorer prerender dispatched next reads warm caches instead of
# filling them on the latency SLO. Never blocks the publish: on `incomplete`
# (the warm's budget ended short), past WAIT_MAX_SECONDS, or on a readyz with
# no `warm` field, it warns and exits 0.
#
# Run: API_BASE=https://api.stellarindex.io bash scripts/ci/wait-build-warm.sh
set -uo pipefail

: "${API_BASE:?API_BASE is required}"
max="${WAIT_MAX_SECONDS:-2400}"
interval="${WAIT_INTERVAL_SECONDS:-30}"
waited=0

while :; do
  warm="$(curl -sS --max-time 10 -A 'stellarindex-deploy-smoke' "${API_BASE}/v1/readyz" |
    jq -r '.data.warm // "absent"' 2>/dev/null)" || warm=""
  case "$warm" in
    done | off)
      echo "build warm: ${warm} after ${waited}s"
      exit 0
      ;;
    incomplete)
      echo "::warning::build warm ended incomplete after ${waited}s (see the API's 'explorer build warm finished' log); dispatching anyway"
      exit 0
      ;;
    absent)
      echo "::warning::${API_BASE}/v1/readyz has no warm field; dispatching without waiting"
      exit 0
      ;;
  esac
  if [ "$waited" -ge "$max" ]; then
    echo "::warning::build warm still '${warm:-unreadable}' after ${waited}s; dispatching anyway"
    exit 0
  fi
  sleep "$interval"
  waited=$((waited + interval))
done
