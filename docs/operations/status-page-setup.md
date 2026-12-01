---
title: Public status page at `status.stellarindex.io`
last_verified: 2026-12-01
status: operator runbook
---

# Public status page setup

The live page is `https://stellarindex.io/status`: an explorer route,
[`web/explorer/src/app/status/`](../../web/explorer/src/app/status/)
(`StatusPageClient.tsx` + `incident/[slug]`), published with the rest of
`stellarindex.io` (Cloudflare git integration on push to `main`;
`.github/workflows/explorer-deploy.yml` is the `workflow_dispatch` fallback).
`status.stellarindex.io` (Pages project `stellarindex-status`, [README](../../deploy/status-page/README.md))
serves the status surface and nothing else: `/` (the status page, 200),
`/status/…`, `/incident/*` (301 to `/status/incident/…`) and the assets those
pages load. Every other path 301s to the same path and query on
`stellarindex.io`, so site navigation from the status page lands on the main
site. [`scripts/ci/status-pages-redirects.sh`](../../scripts/ci/status-pages-redirects.sh)
reduces an explorer export to that surface and writes the `_redirects`.
The Upptime and cstate predecessors (`deploy/status-page/cstate/`) no longer exist.

## Architecture (current)

```
internal/incidents/data/      ← canonical incident corpus
  _template.md                  ← required frontmatter shape
  YYYY-MM-DD-<slug>.md          ← one Markdown file per incident
internal/incidents/incidents.go ← go:embed loader behind /v1/incidents
web/explorer/src/app/status/   ← the live page
  StatusPageClient.tsx           ← polls the live API at runtime
  incident/[slug]/               ← per-incident postmortem pages
  src/lib/incidents.ts           ← build-time loader of the same data/*.md
```

The page is **NOT independent of the API.** `StatusPageClient.tsx` fetches
`API_BASE_URL` from the visitor's browser: `/v1/status` (polled),
`/v1/status/notices`, `/v1/incidents`, `/v1/diagnostics/ingestion`,
`/v1/diagnostics/backups`, the `/v1/ledger/stream` SSE feed, and each row's own
probe. During an API outage the static shell and build-time incident history
still render (Cloudflare Pages is a different provider stack from the
Hetzner/AWS/Vultr origins), but every live panel degrades to stale/unreachable.

## Posting an incident

1. Copy `internal/incidents/data/_template.md` to a new file
   `internal/incidents/data/<YYYY-MM-DD>-<slug>.md` and fill in
   the YAML frontmatter (`title`, `severity`, `status`,
   `started_at`, `affected_components`).
2. Append the customer-facing body (Identification → Impact →
   Timeline → What we did) per the template.
3. Commit + push to `main`, then publish the standalone page with
   `gh workflow run status-page.yml --ref main`. The explorer redeploys its
   page within ~2 minutes; once the API binary is also redeployed, webhook
   subscribers receive `incident.sev1` / `incident.resolved` via
   `stellarindex-ops emit-incident`.

The binding runbook for SEV-1 / SEV-2 updates is
[`runbooks/sev-status-page-update.md`](runbooks/sev-status-page-update.md).

## Component status states

`/v1/status` uses four states, computed by `rollupOverall` in
`internal/api/v1/status.go`:

- **ok** — every declared service heartbeat is fresh, the metrics
  backend answered, no page-severity alert is firing and the latency
  SLO holds.
- **degraded** — the API is serving but at least one signal is
  unhealthy: a service reports degraded, the metrics backend is
  unreachable, a page-severity alert is firing, the latency SLO is
  breached, or only some services could be observed.
- **down** — at least one service's heartbeat is older than its
  staleness threshold. A missing heartbeat is `unknown`, not `down`.
- **unknown** — no service could be observed at all. The page also
  shows this locally before its first successful poll.

Each entry in `services[]` is `ok`, `down` or `unknown` on the same
heartbeat rule. The incidents block carries its own `incidents_status`
(`ok`, `degraded`, `unknown`); `unknown` means the alerts query failed
and the counts must not be read as zero.

## Programmatic incident sources

The page has two incident feeds, and only one is editorial:

- **Firing alerts — automatic, no editorial gate.** `/v1/status`
  (`PrometheusStatusBackend.Incidents` in `internal/api/v1/status.go`)
  queries `ALERTS{alertstate="firing"}` (minus the dead-man's switch)
  and publishes up to 16 alerts verbatim: the raw `alertname`, its
  severity (normalised to `page|ticket|informational|unknown`) and a
  `runbook_url` read from the `ALERTS` series labels. The repo's rules carry
  `runbook_url` as an annotation, which `ALERTS` does not carry, so the field
  is empty today. Any alert that fires reaches customers on the next poll
  (30 s, behind a 10 s edge cache), including alerts whose firing state
  means a protection is failing open (`*_fail_open`, `*_failing_open`):
  treat every alert name as public text.
- **Declared incidents — editorial.** SEV declarations go through the
  SEV playbook to the on-call, who writes the incident file
  (`internal/incidents/data/`) that `/v1/incidents` serves as the
  incident history. That feed carries the customer-facing wording.

## CI / deploy

`ci.yml`'s `web/explorer` job runs `pnpm typecheck`, `pnpm lint`, `pnpm test` and
a trivy scan of `pnpm-lock.yaml` on every PR/push touching `web/explorer/`; the
status route is covered there, and `repo-gates` runs the self-tests of the
three scripts below.

`.github/workflows/status-page.yml` deploys the `stellarindex-status` project.
Every mainnet run of `explorer-deploy.yml` (including the one `deploy.yml`
dispatches after an r1 release) reduces a copy of its export to the status
surface, uploads it as `status-export` (kept 7 days, so a deploy waiting on
approval still finds it) and dispatches `status-page.yml` with
`export_run_id`. `scripts/ci/status-export-provenance.sh` refuses that run id
unless it is an `explorer-deploy.yml` dispatch of this repository that has not
failed and, for production, ran on `main`; `api_base_url` cannot be combined
with it. A failed reduction or upload does not fail the explorer `deploy` job;
the `status` job fails instead and names the miss. Run by hand without
`export_run_id`, `status-page.yml` builds its own export with
`EXPLORER_BUILD_OFFLINE=1` (no build-time API call, so it publishes during an
outage). Both paths assert the `status-<environment>` approval gate. A manual
dispatch with the id of an older successful `main` run republishes that older
build: it still needs the environment approval, and the daily site crawl
flags the status host as behind the site.

`stellarindex-status` must have no git-connected build in the Cloudflare
dashboard: one would be a second, ungated writer. Confirm under the project's
Settings → Builds that automatic deployments are paused or disconnected
(`scripts/ops/cf-pages-bootstrap.sh` would configure one on a new zone).

### Verifying a deploy

A production run deploys the build twice: first under the reserved
`status-candidate` label (`resolve-pages-branch.sh` refuses it for previews),
smoked there, and only then under `main`, smoked again. A preview deploys once.
`scripts/ci/status-host-smoke.sh` probes each deployment's own URL and fails
the job unless `/` answers 200 with the status page title, a `/_next/static/` script
of the build answers 200, `/status` and `/incident/x` 301 within the host,
`/assets/?a=1` 301s to `https://stellarindex.io/assets/?a=1`, and `GET
/client-errors` reaches its Function (405). To check a preview by hand before
production, run `status-page.yml` with `environment=preview` and
`bash scripts/ci/status-host-smoke.sh <preview url> https://stellarindex.io <status build dir>`
with a local reduced build, or read the job log.

Freshness: the footer build badge carries the commit. The verify step fails
without one, and `scripts/ci/site-crawl-check.sh` (daily `site-crawl.yml`)
fails when the status host's badge is older than the site's, so a failed,
skipped or unapproved status deploy shows up as the site-crawl issue.

Next prefetches the site links on the status page; they hit the catch-all
redirect and fail cross-origin (console noise only, clicks still navigate).
The shared nav has no prefetch switch, so this is left as is.

Cloudflare Pages applies a `_redirects` rule even where an asset exists, so
the generated file lists 200 rules for every kept path above the catch-all
`/*  https://stellarindex.io/:splat  301`, and the script fails if a kept file
would be shadowed or a rule limit (2,000 static, 100 dynamic) exceeded. Pages
Functions bypass `_redirects`, so the build's `_routes.json` routes only
`/client-errors` (the error beacon) to Functions. `robots.txt` names no sitemap.
