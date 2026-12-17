---
title: Runbook — api-security alerts
last_verified: 2026-10-05
status: draft
---
# API security alerts

Alerts from `configs/prometheus/rules.r1/api-security.yml` (mirror: `deploy/monitoring/rules/api-security.yml`).

## At a glance

- [`stellarindex_api_cors_wildcard_in_prod`](#stellarindex_api_cors_wildcard_in_prod)
- [`stellarindex_apikey_lineage_write_failures`](#stellarindex_apikey_lineage_write_failures)
- [`stellarindex_account_crawl_detected`](#stellarindex_account_crawl_detected)
- [`stellarindex_account_request_flood`](#stellarindex_account_request_flood)
- [`stellarindex_crawl_guard_stale`](#stellarindex_crawl_guard_stale)

## stellarindex_api_cors_wildcard_in_prod

**Severity** P3 (ticket). MTTR 10-30 min (config change + redeploy).
**Trigger** `sum(increase(stellarindex_api_cors_decisions_total{outcome="allowed_wildcard"}[15m])) > 0` for 5m. `STELLARINDEX_ALLOWED_ORIGINS=*` is set on the api instance the alert's `instance` label names and is matching real cross-origin requests; the rule file is shared by every deployment, so check whether that host is production. If `auth_mode` is credentialed, any origin can read authenticated responses. Outcomes: `no_origin`, `allowed_origin`, `allowed_wildcard`, `denied`. Boot-time twin: `warnOpenCORS` in `cmd/stellarindex-api/main.go`; decision code in `internal/api/v1/middleware/cors.go`.

**Diagnose**

```sh
# Confirm the running config
curl -fs http://localhost:9464/debug/config 2>/dev/null | grep -i allowed_origins || true
echo "$STELLARINDEX_ALLOWED_ORIGINS"

# Confirm which outcome is firing and at what rate
curl -fs http://localhost:9464/metrics | grep stellarindex_api_cors_decisions_total
```

**Fix**

1. If credentials (cookies / API keys tied to a session) are in play for browser traffic, replace the wildcard with an explicit allow-list of the known frontend origin(s) and redeploy.
2. If the API is meant to be publicly, anonymously readable with no credentialed cross-origin flow, the wildcard may be intentional. Downgrade to an acknowledged exception by adjusting the alert's severity/routing; do not silence it or widen `.gitleaksignore`-style suppression lists.
3. Verify: `allowed_wildcard` stops incrementing and (if origins were pinned) `allowed_origin` picks up the same traffic.

## stellarindex_apikey_lineage_write_failures

**Severity** P3 (ticket). MTTR 10-30 min (apply one role).
**Trigger** `sum by (op) (increase(stellarindex_apikey_lineage_write_failures_total[90m])) >= 3` for 30m. Lineage writes for `op` (`mint`, `slide` or `delete`) have kept failing. No request fails and no authentication decision changes, but [lineage records](#lineage-records-step-2) go unwritten (mint, slide) or undeleted (delete). Code: `internal/auth/apikey_lineage_record.go`.

**Diagnose**

Check first that the ACL grant was applied. The usual cause is a binary deployed without the `redis-sentinel` role run after it, so every lineage write is NOPERM. Run as the admin user (prints key patterns only):

```sh
redis-cli ACL GETUSER stellarindex | grep -F 'apikey-lineage'
```

If the grant is there, look for Redis refusing writes (`used_memory` against `maxmemory`, OOM errors in the API log) or timing out.

**Fix**

1. Grant missing: apply the `redis-sentinel` role to the host.
2. Then run `stellarindex-ops apikey-lineage-backfill -config /etc/stellarindex.toml -dry-run` and `-write` as in [Lineage records](#lineage-records-step-2): it creates the records the failed mints and slides missed, and deletes the records and the `apikey-lineage:owner:` sets that failed deletes left (an owner set goes once none of its members has a lineage record or a credential).
3. Verify: the counter stops increasing and the alert resolves within 90 minutes.

## stellarindex_account_crawl_detected

**Severity** P3 (ticket).
**Trigger** `stellarindex_crawl_guard_flagged_networks > 0`. `crawl-guard` (a two-minute timer on the API host) found a network crawling per-item routes in ten minutes. An item is one account, contract, asset, issuer, ledger, transaction or lending account; the fixed routes beside them (`/v1/assets/verified`, `/v1/accounts/stats` and the like) and list routes are not items. A source is an IPv4 address or an IPv6 /64. Two rules flag. Repeat: an IPv4 /24 or IPv6 /48 where at least 20 sources each requested two or more items, and at least 200 distinct items between them. Lone: a network where at least 20 sources each requested an item no other source of that network requested, which is the shape of a crawl taking one item per address; it is tried on the /24 (or /48) first and then, for IPv4 only, on the /20 over the sources no flagged or throttled network holds, where one /24 supplies at most five of the twenty, so a /20 is flagged for a crawl spread over it and never for one /24 and a neighbour. A /20 that holds an exempt range is not flagged. Ledgers are not lone items. Items several sources read never count and a busy address is one source, but twenty visitors of one network who each read only their own account inside ten minutes would meet the rule; a hand-written entry carrying the `# crawl-guard expires=… cidr=…` first line is treated as throttled like an automatic one. The log line does not say whether a request carried a key, so keyed requests count toward both rules even though the throttle never answers them. Cloudflare's ranges are never counted.

`crawl_guard_mode` (archival-node role) decides what happens next. `log` only reports. `enforce` writes `/etc/caddy/throttle.d/auto-<network>.caddy`, which answers that network's requests without an API key 429 on the per-item routes (not the fixed or list routes) for six hours, with a body that says keyed requests are not limited (a request carrying a key the API would read, `Authorization: Bearer <token>` or a non-empty `X-API-Key`, goes to the API and its own limits), and reloads Caddy; the alert then clears as the crawl stops reaching the API.

**Diagnose**

```sh
journalctl -u crawl-guard --since -30min --no-pager | grep 'crawl-guard:'   # network, addresses, items, action
ls -l /etc/caddy/throttle.d/                                                # entries in force
curl -fs http://localhost:9100/metrics | grep stellarindex_crawl_guard_
```

**Fix**

1. In `enforce` mode nothing is needed: confirm an `auto-` entry exists for the network and that 5xx and lake load fall.
2. In `log` mode, throttle by hand if the crawl is hurting other readers: copy the snippet shape from `crawl-guard.py` into `/etc/caddy/throttle.d/manual-<name>.caddy`, naming its matcher `@manual_<name>` (an automatic entry for the same network uses `@cg_…`, and a matcher defined twice fails validation), run `caddy validate --adapter caddyfile --config /etc/caddy/Caddyfile`, then `systemctl reload caddy`. The guard never touches a file that is not `auto-*.caddy`.
3. A wrongly throttled network: first set `crawl_guard_mode: "log"` and re-apply `--tags caddy` (for ten minutes the log window still holds the requests that tripped the rule, so the guard would write the entry again), then delete its `auto-` file; the next run reloads Caddy. Switching to `log` alone does not lift entries already written: they stay until they expire or are deleted.

## stellarindex_account_request_flood

**Severity** P3 (ticket).
**Trigger** `sum(rate(http_requests_total{route=~"/v1/accounts/.*"}[10m])) > 3` for 10m. A normal week peaks near 0.5 a second. This is the signal for a crawl spread across too many networks for the per-network rule.

**Diagnose**

```sh
# Which account routes, and how they are answered
curl -fs http://localhost:9090/api/v1/query --data-urlencode \
  'query=sum by (route, status) (rate(http_requests_total{route=~"/v1/accounts/.*"}[10m])) > 0.05'
journalctl -u crawl-guard --since -30min --no-pager | grep 'crawl-guard:'
```

**Fix**

1. If `stellarindex_account_crawl_detected` is also firing, follow that section.
2. Otherwise group the API access log by network and by client string to find the shared trait, and throttle by hand as in step 2 above.
3. If the traffic is legitimate (a launch, a link from a large site), no action; raise the threshold if it becomes the norm.

## stellarindex_crawl_guard_stale

**Severity** P3 (ticket).
**Trigger** `time() - stellarindex_crawl_guard_last_run_unix > 900` for 10m. Also fires where `crawl-guard.timer` is installed and the metric has been absent for 30 minutes.

**Diagnose**

```sh
systemctl status crawl-guard.timer crawl-guard.service --no-pager -n 20
```

**Fix**

1. A run that fails to validate or reload publishes no metrics, so this alert covers a failing guard as well as a stopped one, and each run retries the reload. A failed run names its cause on stderr: a Caddy config that does not validate (a hand-made file in `/etc/caddy/throttle.d/` is the usual cause), or a failed reload.
2. Re-apply `--tags caddy` if the timer or script is missing.

## Operator-issued API keys

Mint a key for a partner, or change a key's rate limit. Both write an audit log row and need a `-reason`. The customer's plaintext key keeps working after an upgrade; the new budget applies on the next request.

```sh
stellarindex-ops mint-key -config /etc/stellarindex.toml -identifier <id> -label <label> -reason "<why>" -rate-limit-per-min <N> -write
stellarindex-ops upgrade-key -config /etc/stellarindex.toml -key-id <kid> -rate-limit-per-min <N> -reason "<why>" -write
```

Record every delegated key's ancestor chain before deploying a release that enforces lineage. The release that ships `apikey-lineage-backfill` does not enforce lineage yet, and it does not keep ancestors alive: using a child refreshes only the child's idle window. An unused middle key still idles out after 90 days, and the backfill reports its subtree as orphaned. Review the orphaned KeyIDs the dry run lists: enforcement will refuse them, and the account owner may need a fresh key.

Order, per host:

1. Run `-write` only once every host runs the new binary. An older binary rewrites a record without the ancestor hashes, so a backfill written before it is gone loses them again.
2. Run `-dry-run` again just before deploying the enforcement release. It must report 0 newly resolved records (`would record the chain of 0 keys`); any other count means a record lost its chain since the write, so run `-write` again and repeat this step.

```sh
stellarindex-ops apikey-lineage-backfill -config /etc/stellarindex.toml -dry-run
stellarindex-ops apikey-lineage-backfill -config /etc/stellarindex.toml -write
```

### Lineage records (step 2)

Each key also has an `apikey-lineage:<hash>` record (KeyID and owner only, no key material). A key's own use and its descendants' use slide it, at most once an hour per key per API process, to the 90-day idle window plus 2 hours, so an ancestor nobody calls directly still stands while its children are in use. Only an EXPIRE that cannot create a record slides it. No authentication decision reads it yet. The ancestor's credential record still idles out on its own use, as before. A write that fails is counted in `stellarindex_apikey_lineage_write_failures_total{op}` and changes nothing else: a mint still succeeds, and the backfill writes the missing record later.

When a lineage record is deleted:

- A revoke deletes the lineage records of the revoked key, of every key it removes, and of idled-out keys between them, read from the removed keys' stored chains. An erasure deletes those of the account's keys, of their idled-out ancestors, and of every key in the account's `apikey-lineage:owner:<sha256>` set, so it reaches an account with no credential left. Only records naming the same account are deleted, and never while the key's own credential exists, so a revoke that fails part-way keeps the records of the keys it left live.
- These deletes are best-effort and run after the credential delete. A failed one never fails the revoke or the erasure, and is counted as `op="delete"`; `account-erase` also prints `some api-key lineage records were not deleted`. What it leaves expires at most 2 hours after its own and every descendant's credential have idled out. A persistent key's record never expires, nor does its account's owner set (its name derives from the account identifier); `apikey-lineage-backfill -write` deletes both.
- A record no revoke reaches expires the same way: an idled-out key revoked with no live descendant, for example.
- A revoke or an erasure run by a binary older than this one deletes no lineage record, and one left for a persistent key never expires. Before enforcement ships, run the backfill after the last old binary is gone. It reports `would delete N orphaned lineage records` (no credential, no live descendant), and `-write` deletes them.

Order, per host. Do not ship lineage enforcement until the last step passes:

1. Deploy the binary.
2. Apply the `redis-sentinel` role, which grants the app user `~apikey-lineage:*`. Until then every lineage write is NOPERM. Check the grant (prints key patterns only): `redis-cli ACL GETUSER stellarindex | grep -F 'apikey-lineage'`, run as the admin user.
3. Run `apikey-lineage-backfill -dry-run`. It prints `would create the lineage record of N keys`. If it says `not checked, the Redis ACL denies apikey-lineage:*` and exits non-zero, go back to step 2.
4. Run `apikey-lineage-backfill -write`.
5. Run `-dry-run` again. It must print `would create the lineage record of 0 keys`, `would delete 0 orphaned lineage records` and `would delete 0 orphaned lineage owner sets`.

## Related

- [api](api.md): API-side alerts.
