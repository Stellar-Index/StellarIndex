# Caddy reverse proxy — configs

## Files

- `Caddyfile.api` — fronts `api.stellarindex.io` → `localhost:3000`. Auto-HTTPS via Let's Encrypt's tls-alpn-01 challenge. Used on R1 today.

## Why Caddy (vs HAProxy / Nginx / Cloudflare)

For r1's pre-multi-region shape:

- **Auto-HTTPS out of the box.** No certbot cron, no renewal scripts, no "the cert expired and nobody noticed" postmortem.
- **Single static binary, single config file.** Operator hand-off is one paste.
- **HTTP/3 + HTTP/2 + TLS 1.3** without per-feature flags.
- **Active health-checks** on the upstream — drops `localhost:3000` from rotation if `/v1/healthz` starts returning non-200, which is the right signal for the wedged-listener-but-systemd-active failure mode.

When we add R2 / R3, Cloudflare in front of all three regions becomes the right layer for **DDoS protection + WAF + multi-region GeoIP routing**. Caddy stays as the per-region origin TLS terminator — Cloudflare → Caddy → API. The Caddy global `servers { trusted_proxies static <CF CIDRs>; client_ip_headers CF-Connecting-IP X-Forwarded-For }` block resolves the real client IP at Caddy and forwards it downstream as the only thing the API sees. The API's `trusted_proxy_cidrs = ["127.0.0.1/32"]` config STAYS THE SAME — Caddy is still the only proxy the API trusts; what changes is what Caddy puts in `X-Forwarded-For` (real client IP after CF resolution, not a CF edge IP). See ADR-0025 for the full rationale; F-1270 (2026-05-13) corrected an earlier version of this paragraph that described an API-side trust expansion that ADR-0025 explicitly rejects.

## Operator install (R1)

Caddy install + config are now managed by ansible:
[`configs/ansible/roles/archival-node/tasks/19-caddy.yml`](../ansible/roles/archival-node/tasks/19-caddy.yml)
installs the package from the official apt repo and templates
[`Caddyfile.j2`](../ansible/roles/archival-node/templates/Caddyfile.j2)
to `/etc/caddy/Caddyfile` (validated via `caddy validate --adapter caddyfile`,
reloaded on change). `Caddyfile.api` in this directory is the
reference/manual-recovery copy the template is derived from — run the
role rather than hand-copying it:

```sh
ansible-playbook -i inventory/r1.yml playbooks/archival-node.yml --tags caddy
```

Manual recovery only (role unavailable):

```sh
cp configs/caddy/Caddyfile.api /etc/caddy/Caddyfile
caddy validate --config /etc/caddy/Caddyfile
systemctl reload caddy
```

## API-side wiring

The API needs `trusted_proxy_cidrs = ["127.0.0.1/32"]` in `/etc/stellarindex.toml`'s `[api]` section so it honours Caddy's `X-Forwarded-*` headers (without that, request-logger + rate-limit middleware key on `127.0.0.1` for every request — a real correctness bug for per-client rate limiting). R1 has this set as of 2026-05-05.

## Real client IP under Cloudflare

On a host whose API hostname Cloudflare proxies (`caddy_trust_cloudflare_client_ip: true`), the Caddyfile's global `servers { trusted_proxies static <CF CIDRs>; client_ip_headers CF-Connecting-IP X-Forwarded-For }` block resolves the real client IP from CF's edge headers and propagates it down to the API as `X-Forwarded-For: {client_ip}`. This is mandatory for any CF-fronted deployment — without it, every request looks like it's coming from a CF edge POP, breaking per-IP rate-limit buckets and access logs (a single CF edge hitting the burst threshold blocks every customer behind it).

The `trusted_proxies static <list>` form needs the CF IP ranges baked into the Caddyfile because we don't have the third-party `caddy-cloudflare-ip` plugin installed (would require an `xcaddy` rebuild). CF's published ranges change rarely; refresh on quarterly audits or when CF publishes a notice via:

```sh
curl -sS https://www.cloudflare.com/ips-v4 https://www.cloudflare.com/ips-v6
```

The `trusted_proxies` block belongs only on a host whose API hostname Cloudflare proxies; the role renders it when `caddy_trust_cloudflare_client_ip` is true. On a DNS-only hostname a script running on Cloudflare's network reaches the origin from the trusted ranges and sets `CF-Connecting-IP` itself, choosing the address its rate limit is counted against.

## DNS prerequisites for HTTPS

Auto-HTTPS via Let's Encrypt requires:

1. `api.stellarindex.io` A record → `136.243.90.96` (or AAAA for IPv6)
2. Ports 80 and 443 reachable from the public internet
3. The DNS lookup completes globally (≤ 1 hour after creation; usually faster)

Until the A record exists, Caddy retries acquisition every few minutes and logs `NXDOMAIN looking up A for api.stellarindex.io`. The `:443` listener is up and Caddy serves a self-signed fallback cert for testing on the IP directly. Once the DNS lands, the next ACME retry succeeds and the cert is auto-served from then on (Caddy renews automatically at 1/3-of-lifetime).

## Smoke tests

After deploy + DNS landing:

```sh
# Public TLS
curl -sf https://api.stellarindex.io/v1/healthz             # 200
curl -sI https://api.stellarindex.io/v1/healthz | grep -i strict-transport
# Should see: Strict-Transport-Security: max-age=31536000; includeSubDomains

# HTTP redirects to HTTPS
curl -sI http://api.stellarindex.io/v1/healthz | head -1
# Should see: HTTP/1.1 308 Permanent Redirect

# Active health-check working — kill the API and curl should 502
sudo systemctl stop stellarindex-api
sleep 15
curl -sI https://api.stellarindex.io/v1/healthz | head -1   # 502
sudo systemctl start stellarindex-api
```

## Future: showcase

The `Caddyfile.api` ships a commented-out `stellarindex.io` block ready to serve the static Next.js export from `/var/www/showcase` if/when the showcase moves off Cloudflare Pages. Today the showcase is Cloudflare Pages so the block stays inert.
