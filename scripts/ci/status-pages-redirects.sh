#!/usr/bin/env bash
# Turns an explorer static export into the status-hostname build: only the
# status surface is kept, `/` serves /status/ (200, not a redirect), and every
# other path 301s to the same path and query on the site origin.
# Used by status-page.yml and the stellarindex-status Pages project build.
#
# Cloudflare Pages applies a `_redirects` rule even when an asset exists at
# the path, so each kept path needs a 200 rule to itself above the catch-all.
set -euo pipefail

# Top-level export entries the status pages load; everything else is deleted.
KEEP_DIRS=(status _next .well-known)
KEEP_FILES=(404.html favicon.ico icon.svg apple-icon.png icon-192.png icon-512.png manifest.webmanifest robots.txt _headers)
MAX_STATIC=2000
MAX_DYNAMIC=100

die() { echo "status-pages-redirects: $*" >&2; exit 1; }

is_kept() {
  local e
  for e in "${KEEP_DIRS[@]}" "${KEEP_FILES[@]}"; do [ "$1" = "$e" ] && return 0; done
  return 1
}

# write_rules <out> <site origin>: static rules first, as Pages requires.
write_rules() {
  local out="$1" site="$2" f d
  {
    printf '/  /status/  200\n'
    printf '/status  /status/  301\n'
    for f in "${KEEP_FILES[@]}"; do
      case "$f" in _* | 404.html) continue ;; esac
      [ -f "$out/$f" ] && printf '/%s  /%s  200\n' "$f" "$f"
    done
    for d in "${KEEP_DIRS[@]}"; do printf '/%s/*  /%s/:splat  200\n' "$d" "$d"; done
    printf '/incident/*  /status/incident/:splat  301\n'
    printf '/*  %s/:splat  301\n' "$site"
  } >"$out/_redirects"
}

# check_redirects <out>: fails on a rule-limit overrun or on a kept file whose
# first matching rule (exact static match, then dynamic in file order) does not
# serve that same file.
check_redirects() {
  local out="$1" from to code static=0 dynamic=0 p rel i hit target
  local -a froms=() tos=() codes=()
  while read -r from to code; do
    [ -z "$from" ] && continue
    froms+=("$from"); tos+=("$to"); codes+=("$code")
    if [[ "$from" == *[*:]* ]]; then dynamic=$((dynamic + 1)); else static=$((static + 1)); fi
  done <"$out/_redirects"
  [ "$static" -le "$MAX_STATIC" ] || die "$static static rules (limit $MAX_STATIC)"
  [ "$dynamic" -le "$MAX_DYNAMIC" ] || die "$dynamic dynamic rules (limit $MAX_DYNAMIC)"
  while IFS= read -r rel; do
    p="/$rel"
    case "$p" in /_headers | /_redirects | /_routes.json | /404.html) continue ;; esac
    hit=-1
    for i in "${!froms[@]}"; do
      [[ "${froms[$i]}" != *[*:]* && "$p" == "${froms[$i]}" ]] && { hit=$i; break; }
    done
    if [ "$hit" -lt 0 ]; then
      for i in "${!froms[@]}"; do
        # shellcheck disable=SC2053 # the rule source is the glob
        [[ "${froms[$i]}" == *[*:]* && "$p" == ${froms[$i]} ]] && { hit=$i; break; }
      done
    fi
    [ "$hit" -ge 0 ] || continue
    target="${tos[$hit]/:splat/${p#"${froms[$hit]%\*}"}}"
    [ "${codes[$hit]}" = 200 ] && [ "$target" = "$p" ] ||
      die "kept file $p is shadowed by rule '${froms[$hit]} ${tos[$hit]} ${codes[$hit]}'"
  done < <(cd "$out" && find . -type f | sed 's#^\./##')
}

main() {
  local usage='usage: status-pages-redirects.sh <explorer out dir> <site origin>'
  local out="${1:?$usage}" site="${2:?$usage}" e
  [[ "$site" =~ ^https://[A-Za-z0-9.-]+$ ]] || die "site origin '$site' is not a bare https origin"
  [ -f "$out/status/index.html" ] || die "$out/status/index.html missing"
  while IFS= read -r e; do is_kept "${e##*/}" || rm -rf "$e"; done < <(find "$out" -mindepth 1 -maxdepth 1)
  # The status host publishes no sitemap: its pages canonicalise to the site.
  printf 'User-agent: *\nAllow: /\n' >"$out/robots.txt"
  # functions/ deploys with the project; only the error beacon RouteError
  # posts from these pages stays a Function, so `_redirects` covers the rest.
  printf '{"version":1,"include":["/client-errors"],"exclude":[]}\n' >"$out/_routes.json"
  write_rules "$out" "$site"
  check_redirects "$out"
}

if [ "${BASH_SOURCE[0]}" = "$0" ]; then main "$@"; fi
