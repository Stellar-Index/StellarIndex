---
adr: 0025
title: Caddy trusts Cloudflare for client-IP signal via CIDR-pinned static list
status: Accepted
date: 2026-05-10
supersedes: []
superseded_by: null
---

# ADR-0025: Caddy trusts Cloudflare for client-IP signal via CIDR-pinned static list

## Context

Traffic is Cloudflare edge, then Caddy, then the API. Forwarding the TCP peer as `X-Forwarded-For` made every client look like a Cloudflare POP, which broke per-IP rate limits and access logs. Trusting `CF-Connecting-IP` unconditionally lets anyone who reaches the origin directly spoof their IP.

## Decision

Caddy's global `servers` block sets `trusted_proxies static <Cloudflare IPv4 and IPv6 CIDRs>` and `client_ip_headers CF-Connecting-IP X-Forwarded-For`. `reverse_proxy` sends `X-Forwarded-For {client_ip}`, never `{remote_host}`. The API still trusts only Caddy as a proxy (`api.trusted_proxy_cidrs`, `127.0.0.1/32` on r1).

The CIDR list is committed in the Caddyfile and refreshed by hand each quarter, or when Cloudflare announces a range change. The third-party auto-refresh plugin is not used because it needs an `xcaddy` build.

## Invariant

A listener that is reachable without Cloudflare in front must not carry the `trusted_proxies` block. Cloudflare's published ranges are the only trusted peers. No automated check enforces either rule; `configs/caddy/README.md` documents them.

## Consequences

- Per-IP rate limits and logs use the real client IP; the same Caddyfile shape serves r2 and r3.
- A stale CIDR list degrades rate-limit accuracy for the affected edge only. It breaks nothing else.
- Quarterly operator task: fetch `https://www.cloudflare.com/ips-v4` and `ips-v6`, diff, update, deploy.
- Status note: the invariant holds only where the origin lock is on. `http_origin_lock_enabled` (archival-node role) firewalls the HTTP ports to Cloudflare's ranges plus internal CIDRs and defaults to `false` (it is safe only once certificates no longer need non-Cloudflare ACME validators); a host left at the default serves the `trusted_proxies` listener to direct connections, bypassing Cloudflare's WAF, edge rate rules and DDoS absorption. A peer outside the trusted ranges is logged by its TCP address, but a script running on Cloudflare's network reaches a DNS-only origin from inside them and sets `CF-Connecting-IP` itself, so the block is rendered only where `caddy_trust_cloudflare_client_ip` is true: a host whose API hostname Cloudflare proxies. Turning the lock on does not close the WAF bypass either: Cloudflare's ranges are shared by every Cloudflare customer, so anyone can point their own zone at the origin and skip this zone's WAF and rate rules. Binding the origin to this zone needs Authenticated Origin Pulls or a Cloudflare Tunnel, which the role configures neither of (`docs/operations/pre-launch-hardening.md`, step 5).

## Evidence

- `configs/caddy/Caddyfile.api` (`trusted_proxies`, `client_ip_headers`, `{client_ip}`).
- `configs/caddy/README.md` (refresh procedure); `configs/ansible/roles/archival-node/templates/Caddyfile.j2` carries the same block.
