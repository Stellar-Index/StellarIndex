#!/usr/bin/env python3
"""Throttle a network that crawls per-item routes from many addresses at once.

Reads the API unit's journal (journalctl -o json) on stdin. An item is one account, contract,
asset, issuer, ledger, transaction or lending account; a source is an IPv4 address or an IPv6 /64.
Two rules flag a network inside the window:
- repeat: a narrow network (IPv4 /24, IPv6 /48) where at least --min-addrs sources each requested
  at least --min-each items and at least --min-accounts between them;
- lone: a network where at least --lone-min-addrs sources each requested an item no other source
  of the network requested, which is a crawl that takes one item per address. It is tried on the
  narrow network first and then, for IPv4 only, on the /20 over the sources no flagged or
  throttled network holds, where one /24 supplies at most a quarter of the sources needed: a /20
  is flagged for a crawl spread over it, never for one /24 and a neighbour. Ledgers are not lone
  items, since every reader of the latest ledger reads a different one. Items several sources
  read never count, but twenty visitors who each read only their own account do.
In enforce mode each flagged network gets a Caddy snippet in --dir answering 429 on the per-item
routes to requests that carry no API key, until it expires; log mode only reports. Only
auto-*.caddy files are managed; anything else in --dir is left alone.
"""
import argparse
import collections
import hashlib
import ipaddress
import json
import os
import re
import shlex
import subprocess
import sys
import tempfile
import time

FAMILIES = ("accounts", "contracts", "assets", "issuers", "ledgers", "tx", "lending/accounts")
ITEM = re.compile(r"^/v1/(" + "|".join(FAMILIES) + r")/([^/?]+)")
# Fixed routes that sit beside the per-item ones: never counted, never throttled.
FIXED = ("/v1/accounts/creators", "/v1/accounts/sponsors", "/v1/accounts/stats", "/v1/assets/verified", "/v1/contracts/stats", "/v1/ledgers/at")
NARROW, WIDE = (24, 48), (20, 40)
EXPIRES = re.compile(r"^# crawl-guard expires=(\d+) ")
ENTRY = re.compile(r"^# crawl-guard expires=(\d+) cidr=(\S+)")
# A request passes the entry only with a key the API would read: a header that is merely present is served anonymously.
# The key must start with a visible ASCII character: the API trims Unicode whitespace, which \s does not cover.
SNIPPET = """# crawl-guard expires={expires} cidr={cidr}
@{name} {{
	client_ip {cidr}
	path {routes}
	not path {fixed}
	not vars_regexp {{http.request.header.Authorization}} (?i)^bearer\\x20\\s*[!-+\\--~]
	not vars_regexp {{http.request.header.X-API-Key}} ^\\s*[!-+\\--~]
	not method OPTIONS
}}
handle @{name} {{
	header Retry-After "3600"
	header Content-Type "application/problem+json"
	header Cache-Control "no-store"
	header Access-Control-Allow-Origin "*"
	header Access-Control-Expose-Headers "Retry-After"
	respond `{{"type":"https://api.stellarindex.io/errors/rate-limited","title":"Rate limit exceeded","status":429,"detail":"This network is reading many items without an API key, so its keyless per-item requests are limited for a few hours. Requests that carry an API key are not limited here: see https://docs.stellarindex.io"}}` 429
}}
"""


def network_of(addr, prefixes):
    return ipaddress.ip_network(f"{addr}/{prefixes[0] if addr.version == 4 else prefixes[1]}", strict=False)


def observe(lines, since, exempt):
    """Return {prefixes: {network: {source: items}}} for per-item requests at or after `since`; a source is an IPv4 address or an IPv6 /64."""
    seen = {p: collections.defaultdict(lambda: collections.defaultdict(set)) for p in (NARROW, WIDE)}
    for line in lines:
        try:
            entry = json.loads(line)
            if int(entry["__REALTIME_TIMESTAMP"]) / 1e6 < since:
                continue
            msg = json.loads(entry["MESSAGE"])
            path = str(msg["path"])
            match = ITEM.match(path)
            addr = ipaddress.ip_address(str(msg["remote_ip"]))
        except (ValueError, KeyError, TypeError):
            continue
        if not match or not addr.is_global or path.split("?")[0].rstrip("/") in FIXED:
            continue
        if any(addr.version == net.version and addr in net for net in exempt):
            continue
        source = addr if addr.version == 4 else ipaddress.ip_network(f"{addr}/64", strict=False)
        for prefixes, nets in seen.items():
            nets[network_of(addr, prefixes)][source].add(match.groups())
    return seen


def crawl_size(sources, min_each):
    """Sources that each requested at least min_each items, and how many items those sources requested between them."""
    accounts = frozenset()
    crawling = 0
    for accts in sources.values():
        if len(accts) >= min_each:
            crawling += 1
            accounts |= accts
    return crawling, len(accounts)


def lone_readers(sources, covered, per_narrow=None):
    """Sources outside the `covered` networks that requested an item none of the others did, and how many such items.

    With per_narrow, one narrow network adds at most that many sources to the count.
    """
    readers = collections.Counter()
    kept = {}
    for source, wanted in sources.items():
        first = source if isinstance(source, ipaddress.IPv4Address) else source.network_address
        if not any(first.version == net.version and first in net for net in covered):
            kept[first] = {item for item in wanted if item[0] != "ledgers"}
            readers.update(kept[first])
    inside = collections.Counter()
    items = 0
    for first, wanted in kept.items():
        alone = sum(1 for item in wanted if readers[item] == 1)
        if alone:
            inside[network_of(first, NARROW)] += 1
            items += alone
    return sum(min(n, per_narrow or n) for n in inside.values()), items


def throttled_networks(directory, now):
    """Networks with an unexpired entry, automatic or by hand: their requests are answered before the API can log them."""
    nets = set()
    for name in sorted(os.listdir(directory)) if os.path.isdir(directory) else []:
        if name.endswith(".caddy"):
            match = ENTRY.match(read_text(os.path.join(directory, name)).split("\n")[0])
            if match and int(match.group(1)) > now:
                try:
                    nets.add(ipaddress.ip_network(match.group(2), strict=False))
                except ValueError:
                    pass
    return nets


def snippet_path(directory, net):
    return os.path.join(directory, "auto-" + re.sub(r"[^0-9a-f]+", "-", str(net)) + ".caddy")


def read_expiry(path):
    try:
        with open(path, encoding="utf-8") as f:
            match = EXPIRES.match(f.readline())
    except OSError:
        return None
    return int(match.group(1)) if match else None


def write_atomic(path, text):
    fd, tmp = tempfile.mkstemp(dir=os.path.dirname(path), prefix=".crawl-guard.")
    with os.fdopen(fd, "w", encoding="utf-8") as f:
        f.write(text)
    os.chmod(tmp, 0o644)
    os.replace(tmp, path)


def entries_digest(directory):
    """Digest of every snippet Caddy imports from the directory; empty when there is none."""
    digest = hashlib.sha256()
    names = sorted(n for n in os.listdir(directory) if n.endswith(".caddy")) if os.path.isdir(directory) else []
    for name in names:
        with open(os.path.join(directory, name), "rb") as f:
            digest.update(name.encode() + b"\0" + f.read() + b"\0")
    return digest.hexdigest() if names else ""


def read_text(path):
    try:
        with open(path, encoding="utf-8") as f:
            return f.read()
    except OSError:
        return ""


def run(cmd):
    return subprocess.run(shlex.split(cmd), stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, check=False).returncode == 0


def main():
    p = argparse.ArgumentParser()
    p.add_argument("--mode", choices=("log", "enforce"), default="log")
    p.add_argument("--dir", default="/etc/caddy/throttle.d")
    p.add_argument("--textfile-dir", default="/var/lib/node_exporter/textfile_collector")
    p.add_argument("--now", type=int, default=None)
    p.add_argument("--window", type=int, default=600)
    p.add_argument("--min-addrs", type=int, default=20)
    p.add_argument("--min-accounts", type=int, default=200)
    p.add_argument("--min-each", type=int, default=2)
    p.add_argument("--lone-min-addrs", type=int, default=20)
    p.add_argument("--exempt", action="append", default=[])
    p.add_argument("--ttl", type=int, default=6 * 3600)
    p.add_argument("--max-auto", type=int, default=50)
    p.add_argument("--validate-cmd", default="caddy validate --adapter caddyfile --config /etc/caddy/Caddyfile")
    p.add_argument("--reload-cmd", default="systemctl reload caddy")
    a = p.parse_args()
    now = a.now if a.now is not None else int(time.time())

    exempt = [ipaddress.ip_network(c, strict=False) for c in a.exempt]
    seen = observe(sys.stdin, now - a.window, exempt)
    sizes = {net: crawl_size(sources, a.min_each) for net, sources in seen[NARROW].items()}
    flagged = {n for n, (srcs, accts) in sizes.items() if srcs >= a.min_addrs and accts >= a.min_accounts}
    # A throttled network's sources stop reaching the log, so without this its last logged requests would flag the
    # network around it as its own count decays.
    covered = set(flagged) | throttled_networks(a.dir, now)
    for prefixes in (NARROW, WIDE):
        found = {}
        for net, sources in seen[prefixes].items():
            wide = prefixes is WIDE
            # A wide entry must not reach into an exempt range, which a /24 inside a /22 never could.
            if net in covered or (wide and (net.version == 6 or any(net.version == e.version and net.overlaps(e) for e in exempt))):
                continue
            size = lone_readers(sources, covered, max(1, a.lone_min_addrs // 4) if wide else None)
            if size[0] >= a.lone_min_addrs:
                found[net] = size
        sizes.update(found)
        flagged.update(found)
        covered.update(found)
    flagged = sorted(flagged, key=str)
    peak = max((accts for _, accts in sizes.values()), default=0)

    active, removed, added = {}, [], []
    if os.path.isdir(a.dir):
        for name in sorted(os.listdir(a.dir)):
            if not (name.startswith("auto-") and name.endswith(".caddy")):
                continue
            path = os.path.join(a.dir, name)
            expires = read_expiry(path)
            if expires is None:
                print(f"crawl-guard: {path} has no expiry line; leaving it", file=sys.stderr)
            elif expires <= now:
                os.remove(path)
                removed.append(path)
                continue
            active[path] = expires

    for net in flagged:
        addrs, accts = sizes[net]
        path = snippet_path(a.dir, net)
        state = "already throttled" if path in active else ("throttling" if a.mode == "enforce" else "would throttle")
        if a.mode == "enforce" and path not in active and len(active) >= a.max_auto:
            state = "NOT throttled: auto entry limit reached"
        print(f"crawl-guard: {net} {addrs} addresses, {accts} items in {a.window}s: {state}")
        if state != "throttling":
            continue
        name = "cg_" + re.sub(r"[^0-9a-f]+", "_", str(net))
        write_atomic(path, SNIPPET.format(expires=now + a.ttl, cidr=net, name=name, routes=" ".join(f"/v1/{f}/*" for f in FAMILIES), fixed=" ".join(FIXED)))
        active[path] = now + a.ttl
        added.append(path)

    # Reload whenever the snippets differ from what Caddy last loaded, not only when this run changed them: a reload
    # that failed must be retried, or the proxy and the directory disagree until something else reloads it.
    loaded = os.path.join(a.dir, ".loaded")
    ok = True
    if entries_digest(a.dir) != read_text(loaded):
        if not run(a.validate_cmd):
            for path in added:
                os.remove(path)
                del active[path]
            print("crawl-guard: proxy config did not validate; new entries withdrawn, proxy not reloaded", file=sys.stderr)
            ok = False
        elif not run(a.reload_cmd):
            print("crawl-guard: proxy reload failed; retrying next run", file=sys.stderr)
            ok = False
        else:
            write_atomic(loaded, entries_digest(a.dir))
    if not ok:
        return 1  # metrics stay as the last good run wrote them, so the stale alert sees a failing guard

    metrics = (
        ("stellarindex_crawl_guard_flagged_networks", "Networks meeting the crawl rule in the last window.", len(flagged)),
        ("stellarindex_crawl_guard_throttled_networks", "Networks with an unexpired automatic throttle entry.", len(active)),
        ("stellarindex_crawl_guard_peak_accounts", "Most distinct items requested by one network in the last window.", peak),
        ("stellarindex_crawl_guard_enforcing", "1 when flagged networks are throttled, 0 when only reported.", int(a.mode == "enforce")),
        ("stellarindex_crawl_guard_last_run_unix", "Unix time of the last run that left the proxy in step.", now),
    )
    body = "".join(f"# HELP {k} {h}\n# TYPE {k} gauge\n{k} {v}\n" for k, h, v in metrics)
    write_atomic(os.path.join(a.textfile_dir, "crawl_guard.prom"), body)
    return 0


if __name__ == "__main__":
    sys.exit(main())
