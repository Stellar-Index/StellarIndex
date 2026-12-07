---
title: Getting started with Stellar Index
last_verified: 2026-11-21
status: living doc
---

# Getting started

Stellar Index is a public API and protocol explorer for the Stellar
network — the ledger, contracts, and every asset (native XLM, classic
credit assets, and SEP-41 Soroban tokens) with complete history,
supply, and aggregated real-time and historical prices. This page
walks you from zero to your first authenticated request in under five
minutes.

> **Hosted endpoint:** `https://api.stellarindex.io`
> **Interactive explorer:** [`stellarindex.io`](https://stellarindex.io) — browse assets / markets / issuers / sources / diagnostics; every panel reveals the API call that produced it
> **Reference docs:** [`docs.stellarindex.io`](https://docs.stellarindex.io)
> **Status page:** [`stellarindex.io/status`](https://stellarindex.io/status)

## Quick start

```sh
# Current XLM/USD price — no auth required for the free tier.
curl -fsSL "https://api.stellarindex.io/v1/price?asset=native&quote=fiat:USD"

# 24-hour OHLC for XLM:
curl -fsSL "https://api.stellarindex.io/v1/ohlc?base=native&quote=fiat:USD&from=$(date -u -v-24H +%Y-%m-%dT%H:%M:%SZ)"

# Last-24h trade history for an asset:
curl -fsSL "https://api.stellarindex.io/v1/history?base=native&quote=fiat:USD&from=$(date -u -v-24H +%Y-%m-%dT%H:%M:%SZ)"
```

Every JSON response carries the same envelope:

```json
{
  "data":    { "...": "..." },
  "as_of":   "2026-04-28T12:00:00Z",
  "sources": ["sdex", "soroswap", "binance"],
  "flags": {
    "stale": false,
    "reduced_redundancy": false,
    "triangulated": false,
    "divergence_warning": false
  }
}
```

The `flags` block is the operational quality signal. The four shown
above (`stale`, `reduced_redundancy`, `triangulated`,
`divergence_warning`) are always present; the rest are `omitempty` and
appear only when true (or, for the paired `*_checked` flags, only when
that check actually ran) — see [envelope.go](../internal/api/v1/envelope.go)
for exactly which surfaces set which:

| Flag | Meaning |
|---|---|
| `stale` | Response degraded below the surface's documented contract (see [ADR-0018](adr/0018-api-consistency-surfaces.md) for the per-surface baseline) |
| `reduced_redundancy` | Cross-region archive completeness is degraded ([ADR-0017](adr/0017-archive-completeness-invariants.md)) |
| `triangulated` | The price was derived through a cross-rate route or a stablecoin-peg constituent rather than a single direct market ([ADR-0026](adr/0026-stablecoin-fiat-proxy-late-binding.md)); set by `/v1/price`, `/v1/price/at`, `/v1/ohlc`, `/v1/chart` |
| `divergence_warning` | Anomaly detection or cross-reference observed a meaningful divergence; treat with caution |
| `divergence_checked` | Whether the cross-reference check reached a verdict at all. When this is `false`, `divergence_warning: false` means **blind**, not "the sources agree" (CS-087) |
| `frozen` | Anomaly detection refused to publish the new bucket; this response carries the value held for the market, normally its last-known-good value ([ADR-0019](adr/0019-anomaly-response-and-confidence-scoring.md)); other routes can still quote the market and a per-window freeze can carry a current value, see [Frozen markets and other pricing routes](#frozen-markets-and-other-pricing-routes) |
| `single_source` | Only one source contributed; combined with `frozen` this is the manipulation signature |
| `outside_coverage` | The empty answer is a coverage statement, not a market one: the requested range ends at or before the envelope's `coverage_from`, so every instant asked for predates the history this deployment holds for the pair. Set by `/v1/ohlc`, `/v1/history`, `/v1/chart` and (as a problem-body extension member on its 404) `/v1/price/at` |

`coverage_from` sits beside `flags` on those same four surfaces: the
earliest instant this deployment holds price history at for what the
surface serves the pair from, so an empty series can be read as "quiet
market" or "before the history held" rather than either. For a
fiat-quoted pair that is the earliest of the USD-pegged constituents
the surface combines, walks or retries — not the literal pair alone;
`/v1/history` measures the requested orientation only, as its page read
does. Absent means unknown — never "from the beginning of time".

## Frozen markets and other pricing routes

A freeze applies to one market (one asset priced in one quote) on the
endpoints that publish its reference price. It is not a halt on the
asset: other routes keep quoting it. The main price routes are grouped
below; a route not named here should be assumed not to apply the freeze.

**Where a freeze applies.** `/v1/price`, `/v1/price/batch`,
`/v1/oracle/lastprice`, `/v1/oracle/x_last_price`, `/v1/oracle/prices`
and `/v1/price/stream`. They serve the value held for the freeze with
`flags.frozen: true`, or nothing (503 `price-unavailable`, an omitted
batch row, a `price_frozen` stream event with no value). They never
serve the refused bucket. Where a listing gate also refuses the held
value (listing, scam-issuer or source-exclusion gate), the single-price
endpoints answer 404 `price-withheld` instead of 503. The batch names
every omitted frozen row under `withheld`, gate or not. Price-alert webhooks
(`price.alert`) skip a frozen market for as long as it is held.
`/v1/oracle/board` reads its own price through `/v1/price`, so it shows
the held value, marked `stale`; it does not carry `frozen`.

**Routes that still quote a frozen market.**

| Route | What it returns while the market is frozen |
|---|---|
| `/v1/price/tip`, `/v1/observations` and their streams | The live rolling value and each source's latest trade, with no `frozen` flag ([ADR-0018](adr/0018-api-consistency-surfaces.md)). When the tip's rolling window holds no trades it falls back, with `window_seconds: 0`, to the newest closed bucket (during a freeze, the bucket the reference endpoints refused), then to the aggregated value (during a freeze, the held value), then to proxy and cross-rate values built from the newest buckets. None of these reads the freeze, and the tip response does not say which answered. |
| `/v1/assets`, `/v1/assets/{id}` price columns | The asset's listing price and change, which do not read the market's own freeze state; treat neither as freeze-protected. On the list (`/v1/assets`), prices anchored on XLM/USD leave out the minutes inside an XLM/USD freeze, so they show the last value before it and go unpriced once that is more than an hour old. The detail route's `price_usd` reads the newest closed bucket first, which during a freeze is the refused one. |
| Lending `price_usd` and the USD values derived from it | The newest closed bucket, which does not apply the freeze. |
| `/v1/history`, `/v1/chart`, `/v1/ohlc`, `/v1/vwap`, `/v1/twap`, `/v1/price/at`, `/v1/price/changes` | What traded, including buckets the reference endpoints refused to publish. Points carry no per-bucket freeze marker. `/v1/anomalies` returns the most recent freezes across all markets (100 by default, 500 at most, no market filter) with start, end and held value; it is not a complete history of freezes. |
| The same asset in a quote with its own traded market (for example `asset/XLM` while `asset/USD` is frozen) | That market's own price. Each market has its own freeze state. |
| The same asset in a quote derived from the frozen market (a fiat quote converted from the USD price, a crypto-quoted cross), on the endpoints where a freeze applies | The freeze is inherited: the held value converted at the rate, or 503. |
| A composite price with a frozen leg | If another route clears the trust checks, a price through that route with `flags.rerouted: true`. A market with trades of its own is priced from them. Otherwise the freeze is inherited. |
| Venue data: `/v1/markets`, `/v1/pairs`, `/v1/pools`, `/v1/sdex/orderbook`, trade lists | Each venue's own prints and state, unfiltered. |

**When the check could not run.** `flags.frozen_checked` is true only
when the freeze state was read. When it is absent or false and `frozen`
is false, the response is the ordinary bucket and `frozen: false` does
not mean "confirmed not frozen". A cross quote can report `frozen: true`
with `frozen_checked: false`: one leg is known frozen and the other
leg's state could not be read.

**Timeframes.** A freeze is held per aggregation window (5 minutes, 1
hour, 24 hours) and `/v1/price` reports `frozen` per market. After the
5-minute window has recovered while a longer window is still held,
`/v1/price` reports `frozen: true` with the value held for the
shortest window that is still frozen (`window_seconds: 3600` or
`86400`, and the `observed_at` of that held value).
A market frozen because a leg of its route is frozen is treated as
frozen in every window, so it can still report `frozen: true` with its
current 5-minute value.
`/v1/price/stream` reports the 5-minute, 1-hour and 24-hour windows
separately; its 60-second series follows the market-level state.

For a reference or settlement price, read `/v1/price` and honour
`flags.frozen` together with `flags.frozen_checked`. Tip, observations,
history and venue data describe the market as it traded.

## Authentication

Anonymous requests are supported on every public surface. A key
buys per-subject attribution, usage reporting, and access to the
private `/v1/account/*` surfaces. The key is accepted
on either the `X-API-Key` header or `Authorization: Bearer <key>`
(the Go SDK always sends `Authorization: Bearer <key>`; `X-API-Key`
is a convenience for hand-written curl calls).

### Open registration — the one-curl path

No email, no browser, no payment. `POST /v1/register` creates a
free-tier account and returns its first API key in one call —
the canonical path for agents and scripts (full walkthrough:
[agent-onboarding.md](agent-onboarding.md)):

```sh
curl -X POST https://api.stellarindex.io/v1/register \
    -H 'Content-Type: application/json'
```

The response carries `data.api_key` (shown **once**) plus the
account's free-tier limits (6,000 req/min, 1M req/month). Optional
`name` / `email` fields personalise the account; the email is
contact-only and never verified.

`POST /v1/signup` (the old email-keyed path) is retired and answers
`410 Gone`; use `POST /v1/register` above. Keys it minted earlier keep
working.

### Account-bound keys (SEP-10) — not available on the hosted API

> **This flow does not work against `api.stellarindex.io` today.**
> `/v1/auth/sep10/challenge` and `/v1/auth/sep10/token` both answer
> `404 sep10-unavailable` (unless `[api.sep10]` is configured): the verifier is implemented, but the hosted
> deployment has no SEP-10 signing seed provisioned. Use the API key
> flow above.
>
> A second constraint applies even where SEP-10 *is* configured: a
> deployment runs exactly one `auth_mode`, and a SEP-10 JWT is only
> honoured under `auth_mode = "sep10"` — which turns off `sip_*` API
> keys. Enabling SEP-10 is a deliberate swap of the deployment's
> credential type, not an addition alongside keys.

Under `auth_mode = "sep10"` the credential is the SEP-10 JWT itself,
scoped to a single Stellar account (G-strkey) whose signature
authorises it. A client obtains it through SEP-10 Web Auth and sends it
as `Authorization: Bearer <jwt>`. No API key is minted:
`POST /v1/account/keys` answers `403` (`key-mint-not-available`) for a
SEP-10 subject. A new credential is a fresh challenge.

Operators enabling it set `STELLARINDEX_SEP10_SEED` (server signing
S-strkey) and `STELLARINDEX_SEP10_JWT_SECRET` (≥32 bytes) — names
configurable via `[api.sep10] seed_env` / `jwt_secret_env` — on a
deployment that already has Redis, which the replay guard requires, and
a ClickHouse lake (`storage.clickhouse_addr`), from which the account's
signers and medium threshold are read.

For API-key accounts, `POST /v1/account/keys` mints a key under the
calling key and `DELETE /v1/account/keys/{keyID}` revokes a key with
every key minted from it. A key may revoke only itself and the keys
minted from it.

There is no rotate endpoint. Revoking a key revokes every key minted
from it, so a replacement minted from the key being replaced dies with
it. Replace a key like this:

- **A key you minted with `POST /v1/account/keys` (a child):** mint the
  replacement with its parent (a sibling of the old key), deploy it, then
  revoke the old key with `DELETE /v1/account/keys/{keyID}`, sent with
  the parent or with the old key itself.
- **A root key** (the one `/v1/register` returned, or a dashboard key):
  it has no parent, so mint an independent key first. With dashboard
  access, create one with `POST /v1/dashboard/keys` (signed-in session,
  or the dashboard's Keys page); deploy it, then revoke the old root
  with itself. A SEP-10 session cannot mint keys (`403`). An account
  that holds only its `/v1/register` key cannot mint an independent
  key for itself: register a new account with `POST /v1/register`,
  deploy its key, then revoke the old root with itself. The new key
  belongs to the new account, with its own quota and usage history.
  A key id (`kid_...`) is public and proves nothing about who holds the
  key, so it is never grounds for minting a replacement.
- **A leaked key:** revoke it now. It may revoke itself:
  `DELETE /v1/account/keys/{its keyID}` sent with the leaked key answers
  204, and the key and everything minted from it stop working. Then
  replace it as above. This works whatever the key's scopes: a key
  minted without `account` still reaches this one call for its own id,
  and nothing else under `/v1/account/*`. Its IP and Referer
  allowlists still apply, so send the revoke from an allowed client.
  A key minted with a permission list that does not allow this route
  still cannot revoke itself; revoke it from the dashboard or with a
  key that may. The self-revoke still counts against the account's
  monthly quota and per-minute rate limit: a holder who has spent either
  gets `429` until the minute rolls over or the quota resets on the
  1st, so a `/v1/register`-only account has no other way to revoke in
  that window.
- **Idle keys expire.** A key from `/v1/register` or minted by a key
  that sends no request for 90 days stops authenticating with a plain
  `401`; each successful request resets the window.

## Rate limits

| Tier | Hosted `api.stellarindex.io` | Self-hosted default |
|---|---|---|
| Anonymous (per IP) | 1 000 / min | 60 / min (`[api].anon_rate_limit_per_min`) |
| Free key (per account, shared by its keys) | 6 000 / min (stamped at mint) | 6 000 / min (stamped at mint) |
| Partner (per key) | staff-set, up to 100 000 / min | — |

On the hosted deployment a free key has six times an anonymous IP's
throughput, plus per-subject attribution, usage reporting and the
private surfaces. A free key's budget is **stamped on the key at mint time** and overrides the
deployment's default, so the two numbers move independently.

**The live limit is always the one in `X-RateLimit-Limit`** — read it
rather than hard-coding either number. Publicly cacheable responses
omit it, since a CDN would replay it to other callers; private
responses and rate-limited ones (a `429`, or a `400` past the limiter)
carry it:

```
X-RateLimit-Limit:     6000
X-RateLimit-Remaining: 5958
```

Exceeded limits return `429 Too Many Requests` with `Retry-After`.

A request costs one token unless its work scales. Some routes price by
parameter (a long window, a large batch), and an explorer read that must
compute a page nobody has requested recently (a contract, account or
holders list not in the server's cache) costs 5 more tokens per uncached
panel. Repeat reads of the same page cost one token. An uncached
`GET /v1/contracts/{contract_id}` makes three such reads and costs 16, so an
anonymous IP can open about 60 new contracts a minute. An asset page whose
issuer's account is uncached pays the same 5; when the budget cannot cover
it, the page is served without the live lookup and flagged stale rather
than refused.

On a Redis outage the rate limiter fails open for
`[api].rate_limit_dwell` (default 30 s), counting
`stellarindex_ratelimit_fail_open_total`, then fails closed with
`503` + `Retry-After` until Redis has been healthy for the dwell.

## Endpoint families

| Family | URL prefix | Surface (per [ADR-0018](adr/0018-api-consistency-surfaces.md)) |
|---|---|---|
| Asset catalogue | `/v1/assets`, `/v1/assets/{id}`, `/v1/assets/{id}/metadata` | closed-bucket |
| Current price | `/v1/price`, `/v1/price/batch` | closed-bucket |
| Tip price | `/v1/price/tip` | tip (no cross-region consistency) |
| Observations | `/v1/observations` | per-source raw |
| History | `/v1/history`, `/v1/history/since-inception` | closed-bucket |
| Aggregates | `/v1/ohlc`, `/v1/vwap`, `/v1/twap` | closed-bucket |
| Markets / pairs | `/v1/markets`, `/v1/pairs` | closed-bucket |
| Oracle (SEP-40) | `/v1/oracle/lastprice`, `/v1/oracle/x_last_price`, `/v1/oracle/prices`, `/v1/oracle/latest` | closed-bucket |
| Sources | `/v1/sources` | closed-bucket |
| Account | `/v1/account/me`, `/v1/account/usage`, `/v1/account/keys` (`GET`/`POST`, `DELETE /{keyID}`) | private |

The three consistency surfaces are not interchangeable. **Query
parameters never shift the surface** — pick the URL that matches
your needs (see [ADR-0018](adr/0018-api-consistency-surfaces.md)).

## SDKs

| Language | Package | Status |
|---|---|---|
| Go | `github.com/Stellar-Index/StellarIndex/pkg/client` | v0.x — public-launch hardening |
| TypeScript | (planned) | — |
| Python | (planned) | — |

The Go client is a thin layer over the v1 REST API:

```go
import "github.com/Stellar-Index/StellarIndex/pkg/client"

c := client.New(client.Options{
    BaseURL: "https://api.stellarindex.io",
    APIKey:  "sip_xxxxxxxx...", // optional; anonymous tier works without
})
env, err := c.Price(ctx, client.PriceQuery{
    Asset: "native",
    Quote: "fiat:USD", // optional; defaults to "fiat:USD" server-side
})
if err != nil {
    // *client.APIError carries Status, Title, Detail, RequestID
    log.Fatal(err)
}
fmt.Printf("%s = %s %s (as of %s)\n",
    env.Data.AssetID, env.Data.Price, env.Data.Quote, env.AsOf)
```

The SDK returns the full `Envelope[T]` shape so consumers can read
`env.Flags.Stale`, `env.Flags.DivergenceWarning`, etc. alongside
`env.Data`. See [`pkg/client/doc.go`](../pkg/client/doc.go) for the
full surface — 40-plus typed methods covering pricing (`Price`,
`PriceAt`, `PriceTip`, `PriceBatch`, `OHLC`, `History`,
`HistorySinceInception`, `VWAP`, `TWAP`), market data (`Markets`,
`Pair`, `Pools`), the asset catalogue (`Assets`, `Asset`,
`AssetMetadata`, `Issuers`, `SACWrappers`), and account
self-service (`Me`, `Usage`, `Keys`, `CreateKey`, `RevokeKey`).

## Errors

Errors follow [RFC 9457](https://www.rfc-editor.org/rfc/rfc9457.html)
(`application/problem+json`):

```json
{
  "type":    "https://api.stellarindex.io/errors/invalid-asset-id",
  "title":   "Invalid asset identifier",
  "status":  400,
  "detail":  "asset_id must match: native | <code>-<G-issuer> | <C-contract> | fiat:<CODE>",
  "instance": "/v1/assets/banana",
  "request_id": "abc123def456"
}
```

`request_id` echoes the `X-Request-ID` response header — include it
in support requests so the on-rotation engineer can correlate
without parsing logs.

## Operational integration

For oracle / on-chain integrations:

- **SEP-40 passthrough** — `/v1/oracle/lastprice` and friends
  return the same data shape Reflector / Redstone / Band oracles
  use on-chain. Use these when you want a drop-in replacement for
  an on-chain oracle's `lastprice()` call without contract
  invocations on every read.
- **SSE streams** — `/v1/price/tip/stream`, `/v1/observations/stream`,
  `/v1/price/stream` push closed-bucket events as they ship.
  Reconnect with `Last-Event-ID` to resume; heartbeats every 15 s.
- **Bulk lookup** — `/v1/price/batch` (GET, ≤ 100 assets) or
  POST (≤ 1000) for portfolios.

## Self-hosting

Stellar Index is Apache-2.0; the full stack runs locally with one
command:

```sh
git clone git@github.com:Stellar-Index/StellarIndex.git
cd StellarIndex
make dev    # docker-compose: TimescaleDB + Redis + MinIO (app binaries run on the host)
```

For a full end-to-end operator guide — architecture, hardware/disk
sizing (including a recent-window-only "light mode" that skips the
multi-TB history mirror), and step-by-step bring-up of the whole
stack — see
[`docs/operations/self-hosting.md`](operations/self-hosting.md). The
internal bring-up recipe it adapts is
[`docs/operations/archival-node-bringup.md`](operations/archival-node-bringup.md),
and the fastest path if you're comfortable with Ansible. The hosted
deployment runs **one** archival node today (R1, Hetzner FSN1); the
three-geographically-separated-validator shape is a target, not a
deployment — see [ADR-0004](adr/0004-tier1-validator-aspiration.md)
for the validator aspiration and
[ADR-0050](adr/0050-multi-region-ha-architecture.md) for the
multi-region architecture, whose implementation is deferred until
after v1.0.

## Help

- **Documentation:** [`docs/`](.) in this repo, or the rendered
  reference at [`docs.stellarindex.io`](https://docs.stellarindex.io).
- **Issues:** open one at
  [github.com/Stellar-Index/StellarIndex/issues](https://github.com/Stellar-Index/StellarIndex/issues).
- **Security:** `security@stellarindex.io` (do not open a public
  issue for security findings — see [SECURITY.md](../SECURITY.md)).

## What changed recently

See [CHANGELOG.md](../CHANGELOG.md) for the per-release detail or
[GitHub Releases](https://github.com/Stellar-Index/StellarIndex/releases)
for the operator-facing summaries.
