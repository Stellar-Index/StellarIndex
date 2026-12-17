#!/usr/bin/env bash
# Drives the shipped crawl-guard.py against generated journal lines.
# Run: bash configs/ansible/roles/archival-node/files/crawl-guard-test.sh
set -uo pipefail
cd "$(dirname "$0")" || exit 1
GUARD="$PWD/crawl-guard.py"
WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT
pass=0
fail=0
ok() { echo "ok: $1"; pass=$((pass + 1)); }
bad() { echo "FAIL: $1" >&2; fail=$((fail + 1)); }
check() { if [ "$2" = "$3" ]; then ok "$1"; else bad "$1: got '$2', want '$3'"; fi; }

NOW=1800000000

# gen <prefix> <addresses> <accounts> [age seconds] [suffix after the account]: one request per account, spread over the addresses.
gen() {
  python3 - "$1" "$2" "$3" "${4:-60}" "${5:-}" "$NOW" <<'PY'
import json, sys
prefix, addrs, accounts, age, suffix, now = sys.argv[1], int(sys.argv[2]), int(sys.argv[3]), int(sys.argv[4]), sys.argv[5], int(sys.argv[6])
for i in range(accounts):
    n = i % addrs + 1
    ip = prefix + format(n, "x") + "::1" if prefix.endswith("b:") else prefix + (format(n, "x") if ":" in prefix else str(n))
    msg = {"remote_ip": ip, "path": "/v1/accounts/G" + format(i, "055d") + suffix, "status": 200}
    print(json.dumps({"__REALTIME_TIMESTAMP": str((now - age) * 1000000), "MESSAGE": json.dumps(msg)}))
PY
}

# guard <case> [args...] reads journal lines on stdin; sets RC, and the case's dir holds snippets, metrics and command markers.
guard() {
  local c="$WORK/$1"
  shift
  mkdir -p "$c/d" "$c/t"
  python3 "$GUARD" --now "$NOW" --dir "$c/d" --textfile-dir "$c/t" \
    --validate-cmd "${VALIDATE:-touch $c/validated}" --reload-cmd "${RELOAD:-touch $c/reloaded}" "$@" > "$c/out" 2> "$c/err"
  RC=$?
}
metric() { awk -v m="stellarindex_crawl_guard_$2" '$1 == m { print $2 }' "$WORK/$1/t/crawl_guard.prom"; }
snippets() { find "$WORK/$1/d" -name 'auto-*.caddy' | wc -l | tr -d ' '; }

CRAWL="$WORK/crawl.jsonl"
{ gen 11.22.33. 30 300; gen 44.55.66. 1 3; gen 77.88.99. 2 5; } > "$CRAWL"

guard log < "$CRAWL"
check "log mode flags the crawling network" "$(metric log flagged_networks)" 1
check "log mode writes no entry" "$(snippets log)" 0
check "log mode does not reload the proxy" "$([ -e "$WORK/log/reloaded" ] && echo yes || echo no)" no
check "log mode reports not enforcing" "$(metric log enforcing)" 0
check "peak accounts is the crawler's" "$(metric log peak_accounts)" 300

guard enforce --mode enforce < "$CRAWL"
check "enforce writes one entry" "$(snippets enforce)" 1
check "the entry names the network" "$(grep -c 'client_ip 11.22.33.0/24' "$WORK/enforce/d/auto-11-22-33-0-24.caddy")" 1
check "the entry covers the per-item routes and spares the fixed ones" \
  "$(grep -cF 'path /v1/accounts/* /v1/contracts/* /v1/assets/* /v1/issuers/* /v1/ledgers/* /v1/tx/* /v1/lending/accounts/*' "$WORK/enforce/d/auto-11-22-33-0-24.caddy")-$(grep -c 'not path .*/v1/assets/verified' "$WORK/enforce/d/auto-11-22-33-0-24.caddy")" 1-1
check "enforce validates then reloads" "$([ -e "$WORK/enforce/validated" ] && [ -e "$WORK/enforce/reloaded" ] && echo yes || echo no)" yes
check "enforce counts the throttled network" "$(metric enforce throttled_networks)" 1

rm -f "$WORK/enforce/reloaded"
guard enforce --mode enforce < "$CRAWL"
check "a second run keeps the entry without reloading" "$(snippets enforce)-$([ -e "$WORK/enforce/reloaded" ] && echo yes || echo no)" 1-no

gen 11.22.33. 40 6 > "$WORK/wide.jsonl"
guard wide --mode enforce < "$WORK/wide.jsonl"
check "many addresses, few accounts is not flagged" "$(metric wide flagged_networks)-$(snippets wide)" 0-0

gen 11.22.33. 1 900 > "$WORK/single.jsonl"
guard single --mode enforce < "$WORK/single.jsonl"
check "one address, many accounts is not flagged" "$(metric single flagged_networks)" 0

gen 11.22.33. 30 300 700 > "$WORK/old.jsonl"
guard old --mode enforce < "$WORK/old.jsonl"
check "requests older than the window are ignored" "$(metric old flagged_networks)" 0

gen 11.22.33. 30 300 60 /activity > "$WORK/sub.jsonl"
guard sub < "$WORK/sub.jsonl"
check "sub-routes count toward the account" "$(metric sub flagged_networks)" 1

gen 2a01:aaaa:bbbb: 30 300 > "$WORK/v6.jsonl"
guard v6 --mode enforce < "$WORK/v6.jsonl"
check "IPv6 groups by /48" "$(grep -c 'client_ip 2a01:aaaa:bbbb::/48' "$WORK"/v6/d/auto-*.caddy)" 1

gen 2a01:aaaa:bbbb:2:: 30 300 > "$WORK/v6one.jsonl"
guard v6one --mode enforce < "$WORK/v6one.jsonl"
check "many IPv6 addresses inside one /64 are one source" "$(metric v6one flagged_networks)" 0

{ gen 11.22.33.2 1 900; gen 11.22.33.1 19 1; } > "$WORK/bystanders.jsonl"
guard bystanders --mode enforce < "$WORK/bystanders.jsonl"
check "one crawling address among single-account neighbours is not flagged" "$(metric bystanders flagged_networks)" 0

gen 11.22.33. 20 200 > "$WORK/edge.jsonl"
guard edge < "$WORK/edge.jsonl"
check "exactly 20 addresses and 200 accounts is flagged" "$(metric edge flagged_networks)" 1
gen 11.22.33. 19 200 > "$WORK/edge19.jsonl"
guard edge19 < "$WORK/edge19.jsonl"
gen 11.22.33. 20 199 > "$WORK/edge199.jsonl"
guard edge199 < "$WORK/edge199.jsonl"
check "19 addresses is not; 20 addresses short of 200 accounts, each reading its own, meet the lone rule as their /24" \
  "$(metric edge19 flagged_networks)-$(metric edge199 flagged_networks)-$(grep -c '11.22.33.0/24' "$WORK/edge199/out")" 0-1-1

# genw <addresses> <path of item i, as a python format of i> [first address index]: one request per address, the
# addresses spread over a /20's /24s.
genw() {
  python3 - "$1" "$2" "$NOW" "${3:-0}" <<'PY'
import json, sys
addrs, shape, now, start = int(sys.argv[1]), sys.argv[2], int(sys.argv[3]), int(sys.argv[4])
for i in range(start, start + addrs):
    msg = {"remote_ip": f"11.22.{i % 16}.{i // 16 + 1}", "path": shape.format(i=i), "status": 200}
    print(json.dumps({"__REALTIME_TIMESTAMP": str((now - 60) * 1000000), "MESSAGE": json.dumps(msg)}))
PY
}

genw 20 '/v1/contracts/C{i:055d}/interactions' > "$WORK/w20.jsonl"
guard w20 --mode enforce < "$WORK/w20.jsonl"
check "one item per address over a /20 is flagged and throttled as the /20" \
  "$(metric w20 flagged_networks)-$(grep -c 'client_ip 11.22.0.0/20' "$WORK"/w20/d/auto-*.caddy)" 1-1
genw 19 '/v1/contracts/C{i:055d}' > "$WORK/w19.jsonl"
guard w19 < "$WORK/w19.jsonl"
check "19 addresses over a /20 are not flagged" "$(metric w19 flagged_networks)" 0
{ genw 7 '/v1/assets/A{i}'; genw 20 '/v1/tx/{i:064x}' | tail -13; } > "$WORK/wmix.jsonl"
guard wmix < "$WORK/wmix.jsonl"
check "items of different kinds count together" "$(metric wmix flagged_networks)" 1
genw 40 '/v1/assets/USDC-GA5ZSEJYB37JRC5AVCIA5MOP4RHTM335X2KGX3IHOJAPP5RE34K4KZVN' > "$WORK/wsame.jsonl"
guard wsame < "$WORK/wsame.jsonl"
check "many addresses reading one item are not flagged" "$(metric wsame flagged_networks)" 0
{ genw 40 '/v1/assets/verified?n={i}'; genw 40 '/v1/contracts/stats'; genw 40 '/v1/assets?cursor={i}'; } > "$WORK/wfixed.jsonl"
guard wfixed < "$WORK/wfixed.jsonl"
check "fixed and list routes are not items" "$(metric wfixed flagged_networks)-$(metric wfixed peak_accounts)" 0-0
{ gen 11.22.3.9 1 900; genw 19 '/v1/accounts/GSAME'; } > "$WORK/wbusy.jsonl"
guard wbusy < "$WORK/wbusy.jsonl"
check "one busy address among neighbours reading one item is not flagged" "$(metric wbusy flagged_networks)" 0
{ gen 11.22.3.9 1 900; genw 18 '/v1/accounts/G{i:055d}'; } > "$WORK/wbusy2.jsonl"
guard wbusy2 < "$WORK/wbusy2.jsonl"
check "a busy address is one source however many items it reads" "$(metric wbusy2 flagged_networks)" 0
{ genw 19 '/v1/tx/{i:064x}'; genw 1 '/v1/tx/0000000000000000000000000000000000000000000000000000000000000000' 19; } > "$WORK/wpair.jsonl"
guard wpair < "$WORK/wpair.jsonl"
check "an item two addresses read counts for neither" "$(metric wpair flagged_networks)" 0
{ genw 20 '/v1/contracts/C{i:055d}'; genw 20 '/v1/assets/native'; genw 20 '/v1/assets/USDC-GA5ZSEJYB37JRC5AVCIA5MOP4RHTM335X2KGX3IHOJAPP5RE34K4KZVN'; genw 20 '/v1/accounts/GSHARED'; } > "$WORK/wshared.jsonl"
guard wshared < "$WORK/wshared.jsonl"
check "items every address shares do not hide the one each reads alone" "$(metric wshared flagged_networks)" 1
for k in 0 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15 16 17 18 19 20 21 22 23 24; do genw 20 "/v1/assets/TOK$k-GISSUER"; done > "$WORK/wlist.jsonl"
guard wlist < "$WORK/wlist.jsonl"
check "many addresses reading the same 25 items are not flagged" "$(metric wlist flagged_networks)" 0
{ genw 7 '/v1/accounts/GA{i}'; genw 7 '/v1/accounts/GB{i}'; genw 7 '/v1/accounts/GC{i}'; genw 13 '/v1/assets/native' 7; } > "$WORK/wfew.jsonl"
guard wfew < "$WORK/wfew.jsonl"
check "seven visitors with their own accounts among thirteen on a shared asset are not flagged" "$(metric wfew flagged_networks)" 0
{ gen 11.22.33. 20 20; printf '{"__REALTIME_TIMESTAMP":"%s","MESSAGE":"{\\"remote_ip\\":\\"11.22.40.5\\",\\"path\\":\\"/v1/accounts/GNEIGHBOUR\\"}"}\n' "$(((NOW - 60) * 1000000))"; } > "$WORK/wstray.jsonl"
guard wstray --mode enforce < "$WORK/wstray.jsonl"
check "a crawl inside one /24 stays that /24 when a neighbour in its /20 reads something" \
  "$(metric wstray flagged_networks)-$(snippets wstray)-$(grep -c 'client_ip 11.22.33.0/24' "$WORK"/wstray/d/auto-*.caddy)" 1-1-1
mkdir -p "$WORK/wdecay/d"
printf '# crawl-guard expires=%s cidr=11.22.33.0/24\n' "$((NOW + 600))" > "$WORK/wdecay/d/auto-11-22-33-0-24.caddy"
gen 11.22.33. 30 90 > "$WORK/wdecay.jsonl"
guard wdecay --mode enforce < "$WORK/wdecay.jsonl"
check "the last logged requests of a throttled network flag neither it again nor the /20 around it" "$(metric wdecay flagged_networks)-$(snippets wdecay)" 0-1
# v6 <address as a python format of i>: 20 IPv6 sources, one transaction each.
v6() {
  python3 - "$NOW" "$1" <<'PY'
import json, sys
for i in range(20):
    msg = {"remote_ip": sys.argv[2].format(i=i), "path": f"/v1/tx/{i:064x}", "status": 200}
    print(json.dumps({"__REALTIME_TIMESTAMP": str((int(sys.argv[1]) - 60) * 1000000), "MESSAGE": json.dumps(msg)}))
PY
}
v6 '2a01:aaaa:bb{i:02x}::1' > "$WORK/wv6.jsonl"
guard wv6 --mode enforce < "$WORK/wv6.jsonl"
check "IPv6 sources spread over many /48s are not flagged" "$(metric wv6 flagged_networks)-$(snippets wv6)" 0-0
v6 '2a01:aaaa:bbbb:{i:x}::1' > "$WORK/wv6n.jsonl"
guard wv6n --mode enforce < "$WORK/wv6n.jsonl"
check "IPv6 lone readers inside one /48 are throttled as the /48" "$(grep -c 'client_ip 2a01:aaaa:bbbb::/48' "$WORK"/wv6n/d/auto-*.caddy)" 1
# gen2 <addresses> <accounts>: every account read by two addresses of 11.22.33.0/24, so no item has a lone reader.
gen2() {
  python3 - "$1" "$2" "$NOW" <<'PY'
import json, sys
addrs, accounts, now = int(sys.argv[1]), int(sys.argv[2]), int(sys.argv[3])
for i in range(accounts):
    for n in (i % addrs, (i + 7) % addrs):
        msg = {"remote_ip": f"11.22.33.{n + 1}", "path": "/v1/accounts/G" + format(i, "055d"), "status": 200}
        print(json.dumps({"__REALTIME_TIMESTAMP": str((now - 60) * 1000000), "MESSAGE": json.dumps(msg)}))
PY
}
gen2 20 200 > "$WORK/rep.jsonl"
guard rep --mode enforce < "$WORK/rep.jsonl"
gen2 19 200 > "$WORK/rep19.jsonl"
guard rep19 < "$WORK/rep19.jsonl"
gen2 20 199 > "$WORK/rep199.jsonl"
guard rep199 < "$WORK/rep199.jsonl"
check "accounts each read by two addresses meet only the repeat rule, at 20 addresses and 200 accounts exactly" \
  "$(metric rep flagged_networks)-$(grep -c 'client_ip 11.22.33.0/24' "$WORK"/rep/d/auto-*.caddy)-$(metric rep19 flagged_networks)-$(metric rep199 flagged_networks)" 1-1-0-0
{ gen 11.22.33. 19 19; printf '{"__REALTIME_TIMESTAMP":"%s","MESSAGE":"{\\"remote_ip\\":\\"11.22.40.5\\",\\"path\\":\\"/v1/accounts/GNEIGHBOUR\\"}"}\n' "$(((NOW - 60) * 1000000))"; } > "$WORK/wramp.jsonl"
guard wramp --mode enforce < "$WORK/wramp.jsonl"
check "a crawl still one address short in its /24 does not flag the /20 through a neighbour" "$(metric wramp flagged_networks)-$(snippets wramp)" 0-0
python3 - "$NOW" > "$WORK/wfour.jsonl" <<'PY'
import json, sys
for i in range(24):
    msg = {"remote_ip": f"11.22.{i // 6}.{i % 6 + 1}", "path": f"/v1/contracts/C{i:055d}", "status": 200}
    print(json.dumps({"__REALTIME_TIMESTAMP": str((int(sys.argv[1]) - 60) * 1000000), "MESSAGE": json.dumps(msg)}))
PY
guard wfour < "$WORK/wfour.jsonl"
sed -e 's/"11\.22\.3\./"11.22.2.1/' "$WORK/wfour.jsonl" > "$WORK/wthree.jsonl"
guard wthree < "$WORK/wthree.jsonl"
check "a /24 adds at most five sources to its /20: 24 addresses in four /24s flag, in three they do not" \
  "$(metric wfour flagged_networks)-$(grep -c '11.22.0.0/20' "$WORK/wfour/out")-$(metric wthree flagged_networks)" 1-1-0
genw 40 '/v1/ledgers/{i}/transactions' > "$WORK/wledger.jsonl"
guard wledger < "$WORK/wledger.jsonl"
check "many addresses each reading a different ledger are not flagged" "$(metric wledger flagged_networks)" 0
mkdir -p "$WORK/wmanual/d"
printf '# crawl-guard expires=%s cidr=11.22.3.0/24\n' "$((NOW + 600))" > "$WORK/wmanual/d/manual-keep.caddy"
{ genw 20 '/v1/contracts/C{i:055d}'; python3 -c "
import json
for i in range(8):
    print(json.dumps({'__REALTIME_TIMESTAMP': str(($NOW - 60) * 1000000), 'MESSAGE': json.dumps({'remote_ip': f'11.22.3.{i + 50}', 'path': f'/v1/tx/{i:064x}'})}))"; } > "$WORK/wmanual.jsonl"
guard wmanual < "$WORK/wmanual.jsonl"
check "sources inside a hand-written entry do not count toward the /20" "$(metric wmanual flagged_networks)" 0
genw 20 '/v1/contracts/C{i:055d}' > "$WORK/wex.jsonl"
guard wex --mode enforce --exempt 11.22.9.0/28 < "$WORK/wex.jsonl"
check "a /20 that holds an exempt range is not throttled" "$(metric wex flagged_networks)-$(snippets wex)" 0-0
{ gen 11.22.33. 30 300; genw 20 '/v1/contracts/C{i:055d}' | tail -4; } > "$WORK/wnarrow.jsonl"
guard wnarrow < "$WORK/wnarrow.jsonl"
check "a crawl the narrow rule explains does not also flag its /20" "$(metric wnarrow flagged_networks)-$(grep -c '11.22.33.0/24' "$WORK/wnarrow/out")" 1-1

guard exempt --mode enforce --exempt 11.22.33.0/24 < "$CRAWL"
check "an exempt range is never flagged" "$(metric exempt flagged_networks)" 0

{ gen 10.0.0. 30 300; gen 127.0.0. 30 300; } > "$WORK/local.jsonl"
guard local --mode enforce < "$WORK/local.jsonl"
check "non-global addresses are never flagged" "$(metric local flagged_networks)" 0

{ gen 11.22.33. 30 300; gen 44.55.66. 30 300; } > "$WORK/two.jsonl"
guard cap --mode enforce --max-auto 1 < "$WORK/two.jsonl"
check "the entry limit stops a second entry" "$(metric cap flagged_networks)-$(snippets cap)" 2-1

RELOAD=false guard retry --mode enforce < "$CRAWL"
check "a failed reload fails the run and publishes no metrics" "$RC-$([ -e "$WORK/retry/t/crawl_guard.prom" ] && echo yes || echo no)" 1-no
guard retry --mode enforce < "$CRAWL"
check "the next run retries the reload" "$RC-$(snippets retry)-$([ -e "$WORK/retry/reloaded" ] && echo yes || echo no)" 0-1-yes

mkdir -p "$WORK/unexpire/d"
printf '# crawl-guard expires=%s cidr=11.22.33.0/24\n' "$((NOW - 1))" > "$WORK/unexpire/d/auto-11-22-33-0-24.caddy"
printf loaded-with-the-entry > "$WORK/unexpire/d/.loaded"
RELOAD=false guard unexpire < /dev/null
guard unexpire < /dev/null
check "a removal whose reload failed is reloaded on the next run" "$RC-$(snippets unexpire)-$([ -e "$WORK/unexpire/reloaded" ] && echo yes || echo no)" 0-0-yes

check "the entry leaves keyed requests and pre-flights to the API" \
  "$(grep -c 'not vars_regexp {http.request.header.X-API-Key} \|not vars_regexp {http.request.header.Authorization} (?i)^bearer\\x20\|not method OPTIONS' "$WORK/enforce/d/auto-11-22-33-0-24.caddy")" 3

# With a caddy binary present, serve the entry and prove which requests it answers.
if command -v caddy >/dev/null 2>&1 && command -v curl >/dev/null 2>&1; then
  PORT=$((20000 + RANDOM % 20000))
  mkdir -p "$WORK/live"
  sed 's#client_ip 11.22.33.0/24#client_ip 127.0.0.0/8#' "$WORK/enforce/d/auto-11-22-33-0-24.caddy" > "$WORK/live/entry.caddy"
  printf '{\n\tadmin off\n\tauto_https off\n}\nhttp://127.0.0.1:%s {\n\troute {\n\t\timport %s\n\t\trespond "upstream" 200\n\t}\n}\n' "$PORT" "$WORK/live/entry.caddy" > "$WORK/live/Caddyfile"
  caddy run --adapter caddyfile --config "$WORK/live/Caddyfile" >"$WORK/live/log" 2>&1 &
  CADDY_PID=$!
  for _ in 1 2 3 4 5 6 7 8 9 10; do curl -s -o /dev/null "http://127.0.0.1:$PORT/" && break; sleep 0.3; done
  code() { curl -s -o /dev/null -w '%{http_code}' "$@" "http://127.0.0.1:$PORT/v1/accounts/G"; }
  check "live: no key is throttled" "$(code)" 429
  check "live: a non-Bearer Authorization is throttled" "$(code -H 'Authorization: Basic eDp4')" 429
  check "live: Bearer with no token is throttled" "$(code -H 'Authorization: Bearer ')" 429
  check "live: Bearer split by a tab is throttled" "$(code -H "$(printf 'Authorization: Bearer\tabc')")" 429
  check "live: an empty X-API-Key is throttled" "$(code -H 'X-API-Key;')" 429
  check "live: a decoy first Authorization before a Bearer one is throttled" "$(code -H 'Authorization: Basic x' -H 'Authorization: Bearer abc')" 429
  check "live: a Bearer token of only a no-break space is throttled" "$(code -H "$(printf 'Authorization: Bearer \302\240')")" 429
  check "live: an X-API-Key of only an em space is throttled" "$(code -H "$(printf 'X-API-Key: \342\200\203')")" 429
  check "live: a Bearer token passes" "$(code -H 'Authorization: bearer abc')" 200
  check "live: an X-API-Key passes" "$(code -H 'X-API-Key: abc')" 200
  check "live: a pre-flight passes" "$(code -X OPTIONS)" 200
  check "live: another route passes" "$(curl -s -o /dev/null -w '%{http_code}' "http://127.0.0.1:$PORT/v1/status")" 200
  check "live: a contract route is throttled" "$(curl -s -o /dev/null -w '%{http_code}' "http://127.0.0.1:$PORT/v1/contracts/C/wasm")" 429
  check "live: a fixed route beside the items passes" "$(curl -s -o /dev/null -w '%{http_code}' "http://127.0.0.1:$PORT/v1/assets/verified?limit=5")" 200
  check "live: a list route passes" "$(curl -s -o /dev/null -w '%{http_code}' "http://127.0.0.1:$PORT/v1/assets?limit=5")" 200
  kill "$CADDY_PID" 2>/dev/null
  wait "$CADDY_PID" 2>/dev/null || true
else
  echo "skip: live entry checks need caddy and curl"
fi
check "the entry answers in the API's problem format, readable cross-origin" \
  "$(grep -c 'application/problem+json\|Access-Control-Allow-Origin\|errors/rate-limited' "$WORK/enforce/d/auto-11-22-33-0-24.caddy")" 3

VALIDATE=false guard invalid --mode enforce < "$CRAWL"
check "a failed validation withdraws the entry and fails" "$RC-$(snippets invalid)-$([ -e "$WORK/invalid/reloaded" ] && echo yes || echo no)" 1-0-no

mkdir -p "$WORK/expire/d"
printf '# crawl-guard expires=%s cidr=11.22.33.0/24\n' "$((NOW - 1))" > "$WORK/expire/d/auto-11-22-33-0-24.caddy"
printf '# crawl-guard expires=%s cidr=44.55.66.0/24\n' "$((NOW + 60))" > "$WORK/expire/d/auto-44-55-66-0-24.caddy"
printf '# kept by hand\n' > "$WORK/expire/d/manual-keep.caddy"
printf 'no expiry line\n' > "$WORK/expire/d/auto-odd.caddy"
guard expire < /dev/null
check "an expired entry is removed, in log mode too" "$([ -e "$WORK/expire/d/auto-11-22-33-0-24.caddy" ] && echo kept || echo gone)" gone
check "an unexpired entry is kept" "$([ -e "$WORK/expire/d/auto-44-55-66-0-24.caddy" ] && echo kept || echo gone)" kept
check "a hand-made entry is never touched" "$([ -e "$WORK/expire/d/manual-keep.caddy" ] && echo kept || echo gone)" kept
check "an entry without an expiry is left alone" "$([ -e "$WORK/expire/d/auto-odd.caddy" ] && echo kept || echo gone)" kept
check "removing an entry reloads the proxy" "$([ -e "$WORK/expire/reloaded" ] && echo yes || echo no)" yes
check "empty input still publishes metrics" "$(metric expire last_run_unix)" "$NOW"

echo "crawl-guard-test: $pass passed, $fail failed"
[ "$fail" -eq 0 ]
