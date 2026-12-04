#!/usr/bin/env python3
"""Throttle a network that crawls account routes from many addresses at once.

Reads the API unit's journal (journalctl -o json) on stdin. A network (IPv4 /24, IPv6 /48) is
flagged when, inside the window, at least --min-addrs of its addresses requested at least
--min-accounts distinct accounts between them. In enforce mode each flagged network gets a
Caddy snippet in --dir answering 429 on /v1/accounts/* until it expires; log mode only reports.
Only auto-*.caddy files are managed; anything else in --dir is left alone.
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

ACCOUNT = re.compile(r"^/v1/accounts/([GC][A-Z0-9]{55})(?:/|$)")
EXPIRES = re.compile(r"^# crawl-guard expires=(\d+) ")
SNIPPET = """# crawl-guard expires={expires} cidr={cidr}
@{name} {{
	client_ip {cidr}
	path /v1/accounts/*
}}
handle @{name} {{
	header Retry-After "3600"
	header Content-Type "application/problem+json"
	header Cache-Control "no-store"
	header Access-Control-Allow-Origin "*"
	respond `{{"type":"https://api.stellarindex.io/errors/rate-limited","title":"Rate limit exceeded","status":429,"detail":"Account routes are temporarily limited for this network"}}` 429
}}
"""


def network_of(addr):
    return ipaddress.ip_network(f"{addr}/{24 if addr.version == 4 else 48}", strict=False)


def observe(lines, since):
    """Return {network: (addresses, accounts)} for account requests at or after `since`."""
    seen = collections.defaultdict(lambda: (set(), set()))
    for line in lines:
        try:
            entry = json.loads(line)
            if int(entry["__REALTIME_TIMESTAMP"]) / 1e6 < since:
                continue
            msg = json.loads(entry["MESSAGE"])
            match = ACCOUNT.match(str(msg["path"]))
            addr = ipaddress.ip_address(str(msg["remote_ip"]))
        except (ValueError, KeyError, TypeError):
            continue
        if not match or not addr.is_global:
            continue
        addrs, accounts = seen[network_of(addr)]
        addrs.add(addr)
        accounts.add(match.group(1))
    return seen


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
    p.add_argument("--ttl", type=int, default=6 * 3600)
    p.add_argument("--max-auto", type=int, default=50)
    p.add_argument("--validate-cmd", default="caddy validate --adapter caddyfile --config /etc/caddy/Caddyfile")
    p.add_argument("--reload-cmd", default="systemctl reload caddy")
    a = p.parse_args()
    now = a.now if a.now is not None else int(time.time())

    seen = observe(sys.stdin, now - a.window)
    flagged = sorted((n for n, (addrs, accts) in seen.items() if len(addrs) >= a.min_addrs and len(accts) >= a.min_accounts), key=str)
    peak = max((len(accts) for _, accts in seen.values()), default=0)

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
        addrs, accts = seen[net]
        path = snippet_path(a.dir, net)
        state = "already throttled" if path in active else ("throttling" if a.mode == "enforce" else "would throttle")
        if a.mode == "enforce" and path not in active and len(active) >= a.max_auto:
            state = "NOT throttled: auto entry limit reached"
        print(f"crawl-guard: {net} {len(addrs)} addresses, {len(accts)} accounts in {a.window}s: {state}")
        if state != "throttling":
            continue
        name = "cg_" + re.sub(r"[^0-9a-f]+", "_", str(net))
        write_atomic(path, SNIPPET.format(expires=now + a.ttl, cidr=net, name=name))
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
        ("stellarindex_crawl_guard_peak_accounts", "Most distinct accounts requested by one network in the last window.", peak),
        ("stellarindex_crawl_guard_enforcing", "1 when flagged networks are throttled, 0 when only reported.", int(a.mode == "enforce")),
        ("stellarindex_crawl_guard_last_run_unix", "Unix time of the last run that left the proxy in step.", now),
    )
    body = "".join(f"# HELP {k} {h}\n# TYPE {k} gauge\n{k} {v}\n" for k, h, v in metrics)
    write_atomic(os.path.join(a.textfile_dir, "crawl_guard.prom"), body)
    return 0


if __name__ == "__main__":
    sys.exit(main())
