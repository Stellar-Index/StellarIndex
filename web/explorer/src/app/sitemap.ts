import type { MetadataRoute } from 'next';

import { buildFetchData, requireRows } from '@/lib/buildFetch';
import { loadADRs } from '@/lib/adr';
import { routeAvailable } from '@/lib/network-routes';
import { CURRENT_NETWORK } from '@/lib/networks';
import { loadArchitectureDocs } from '@/lib/architecture';
import { loadOperationsDocs } from '@/lib/operations';
import { loadIncidents } from '@/lib/incidents';
import { incidentHref, loadProtocolIncidents } from '@/lib/protocolIncidents';
import { hrefFor } from '@/lib/hrefFor';
import { fiatSlugFor } from '@/lib/fiat-slugs';
import { CONTRACT_ID_RE } from '@/lib/preload/manifest';
import { PROTOCOLS } from './protocols/registry';
import {
  buildAssetConvertParams,
  buildConvertParams,
  convertAssets,
} from '@/lib/convert-params';
import { CEX_INFO } from './exchanges/registry';
import { DEX_INFO } from './dexes/registry';

// Required for `output: 'export'` — sitemap is generated at build
// time and emitted as a static file. Same applies to robots.ts.
export const dynamic = 'force-static';

// Per-network origin. This was hardcoded to stellarindex.io, so a test-net
// build emitted a sitemap listing MAINNET urls — pointing crawlers at the
// production site from the test-net origin, and describing pages this
// deployment does not serve. Same hardcode class as the /network page
// reporting "Pubnet" on testnet.
const SITE_URL = CURRENT_NETWORK.explorerUrl;

/**
 * Build a sitemap URL that matches the canonical form the explorer
 * actually serves. With `trailingSlash: true` in next.config.js,
 * Next.js 308-redirects every non-trailing-slash URL to its
 * trailing-slash form. A sitemap full of redirect-targets is bad
 * SEO — Google penalises sitemaps that send crawlers through 308
 * hops, and the canonical form is already the trailing-slash one.
 *
 * `path` is the URL path relative to SITE_URL. Empty string is the
 * home page (`/`). Helper appends a `/` only when the path doesn't
 * already end with one (so a caller passing `/foo/` stays idempotent).
 */
function siteURL(path: string): string {
  if (path === '' || path === '/') return `${SITE_URL}/`;
  return path.endsWith('/') ? `${SITE_URL}${path}` : `${SITE_URL}${path}/`;
}

/**
 * sitemap.xml — generated at build time. Static pages are
 * enumerated explicitly; dynamic /assets/[slug] entries mirror
 * generateStaticParams: live API only, no seed fallback. The
 * status page now lives on this site at /status (+ per-incident
 * /status/incident/[slug] pages) and IS enumerated below; only the
 * /docs reference lives on a separate docs.stellarindex.io subdomain.
 */
export default async function sitemap(): Promise<MetadataRoute.Sitemap> {
  const now = new Date().toISOString();

  const staticPages: MetadataRoute.Sitemap = [
    '',
    '/assets',
    '/rwa',
    '/markets',
    '/issuers',
    // Chain-explorer hubs (ADR-0038). Each is indexable,
    // canonical-tagged and content-rich, yet all seven were orphaned
    // from the sitemap — reachable only from the nav rail, so the whole
    // explorer half of the site was undiscoverable to a crawler that
    // started at sitemap.xml. Their per-entity children stay out on
    // purpose: those are unbounded long tails served as noindex shells.
    '/network',
    '/ledgers',
    '/transactions',
    '/operations',
    '/accounts',
    '/contracts',
    '/protocols',
    '/sources',
    '/diagnostics',
    '/dexes',
    '/lending',
    '/lending/rates',
    '/lending/blend',
    '/lending/blnt',
    '/amm',
    '/yield',
    '/convert',
    '/sdex',
    '/liquidity-pools',
    '/aggregators',
    '/oracles',
    // Same category-hub family as the entries above (a CategoryHub over
    // /v1/protocols), and indexable and canonical-tagged like them, but it
    // was the one member never added here. routeAvailable drops it on the
    // test nets, where there are no bridge deployments to list.
    '/bridges',
    '/research',
    '/methodology',
    '/docs',
    '/widgets',
    '/sdk',
    '/contact',
    '/changelog',
    '/insights',
    '/insights/creators',
    '/insights/sponsors',
    '/anomalies',
    '/divergences',
    '/mev',
    '/exchanges',
    // The external-asset hub. Its per-currency children are enumerated
    // below (currencyPages) and the rail links it beside /exchanges, but
    // the hub itself was never listed — so the one page that indexes the
    // whole external set was the only part of it a crawler never saw.
    '/external/assets',
    '/pricing',
    '/company',
    '/careers',
    '/status',
    '/sla',
    // The two research index pages. /research cards the individual
    // narratives and runbooks but never linked its own indexes, so both
    // were crawl-dark as well as click-dark.
    '/research/architecture',
    '/research/operations',
    '/terms',
    '/privacy',
    // NOTE: auth/app routes (/signin, /signup, /account) are deliberately
    // NOT listed — they're robots:noindex (no SEO value / private), and a
    // noindex URL in the sitemap is a Search Console error
    // ("Submitted URL marked 'noindex'").
    //
    // Filtered through the per-network route table before emission.
    // A test net's sitemap would otherwise submit /markets, /anomalies,
    // /divergences, /mev and the rest of the pricing surface to Search
    // Console under the TEST NET's own canonical origin — pages that are
    // structurally empty there, i.e. thin content, indexed on purpose.
  ]
    .filter((path) => routeAvailable(path === '' ? '/' : path))
    .map((path) => ({
      url: siteURL(path),
      lastModified: now,
      changeFrequency: path === '' ? 'daily' : ('weekly' as const),
      priority: path === '' ? 1 : 0.7,
    }));

  // Research pages: ADRs + curated architecture narratives. Both
  // surfaces are static-export pre-rendered and stable enough to
  // be worth indexing — they are cited from /methodology and from
  // every PR description.
  const adrPages: MetadataRoute.Sitemap = loadADRs().map((adr) => ({
    url: siteURL(`/research/adr/${adr.id}`),
    lastModified: now,
    changeFrequency: 'monthly',
    priority: 0.5,
  }));
  const archPages: MetadataRoute.Sitemap = loadArchitectureDocs().map((d) => ({
    url: siteURL(`/research/architecture/${d.slug}`),
    lastModified: now,
    changeFrequency: 'monthly',
    priority: 0.6,
  }));
  const opsPages: MetadataRoute.Sitemap = loadOperationsDocs().map((d) => ({
    url: siteURL(`/research/operations/${d.slug}`),
    lastModified: now,
    changeFrequency: 'monthly',
    priority: 0.5,
  }));
  // Incident postmortems — one permanent page each under /status.
  const incidentPages: MetadataRoute.Sitemap = loadIncidents().map((inc) => ({
    url: siteURL(`/status/incident/${encodeURIComponent(inc.slug)}`),
    lastModified: now,
    changeFrequency: 'monthly',
    priority: 0.4,
  }));
  const protocolIncidentPages: MetadataRoute.Sitemap =
    loadProtocolIncidents().map((inc) => ({
      url: siteURL(incidentHref(inc.id)),
      lastModified: now,
      changeFrequency: 'monthly',
      priority: 0.5,
    }));
  // Per-protocol verification pages — pre-rendered from the static PROTOCOLS
  // registry (generateStaticParams in protocols/[name]). These were orphaned
  // from the sitemap despite being indexable, content-rich hubs.
  // sdex's canonical surface is /sdex (already in staticPages);
  // /protocols/sdex 308-redirects there and must not be sitemapped.
  const protocolPages: MetadataRoute.Sitemap = PROTOCOLS.filter(
    (p) => p.name !== 'sdex',
  ).map((p) => ({
    url: siteURL(hrefFor.protocol(p.name)),
    lastModified: now,
    changeFrequency: 'daily',
    priority: 0.7,
  }));

  const [
    assetSlugs,
    issuerKeys,
    verifiedRows,
    marketPairs,
    sources,
    lendingPools,
  ] = await Promise.all([
    fetchCoinSlugs(),
    fetchIssuerKeys(),
    fetchVerifiedRows(),
    fetchMarketPairs(),
    fetchSources(),
    fetchLendingPools(),
  ]);
  const currencyTickers = verifiedRows
    .filter((row) => row.class === 'fiat')
    .map((row) => row.ticker);
  // Numeric-only asset codes ("9", "818") are legal on Stellar but
  // read as junk results in a search index — keep the pages, drop
  // them from the sitemap (they also render noindex).
  const indexableAssetSlugs = assetSlugs.filter((s) => !/^\d+$/.test(s));
  const assetPages: MetadataRoute.Sitemap = indexableAssetSlugs.map((slug) => ({
    url: siteURL(`/assets/${slug}`),
    lastModified: now,
    changeFrequency: 'daily',
    priority: 0.6,
  }));
  const issuerPages: MetadataRoute.Sitemap = issuerKeys.map((g) => ({
    url: siteURL(`/issuers/${g}`),
    lastModified: now,
    changeFrequency: 'weekly',
    priority: 0.5,
  }));
  // Per-currency detail pages live under /external/assets/{friendly-slug}
  // (/assets/{fiat} does not export and 301s there). One entry per ticker — friendly form (us-dollar, …).
  const currencyPages: MetadataRoute.Sitemap = currencyTickers.map(
    (ticker) => ({
      url: siteURL(`/external/assets/${fiatSlugFor(ticker)}`),
      lastModified: now,
      changeFrequency: 'daily',
      priority: 0.7,
    }),
  );

  // Convert pages — high-intent "X to Y" queries, pre-rendered as the same
  // hub-and-spoke matrix the route builds (shared buildConvertParams over the
  // same fiat ticker set, so the sitemap can't list a pair that 404s). These
  // were orphaned from the sitemap despite being indexed.
  const convertPages: MetadataRoute.Sitemap = [
    ...buildConvertParams(currencyTickers),
    ...buildAssetConvertParams(
      convertAssets(verifiedRows, currencyTickers),
      currencyTickers,
    ),
  ].map(({ from, to }) => ({
    url: siteURL(`/convert/${from}/${to}`),
    lastModified: now,
    changeFrequency: 'weekly',
    priority: 0.6,
  }));

  // Per-pair detail pages. The route is /markets/{base}~{quote},
  // URL-encoded once. We pre-render the top 100 by 24h volume at
  // build time (see markets/[pair]/page.tsx); listing them in the
  // sitemap surfaces the highest-traffic pairs to crawlers without
  // exploding the file (every Stellar pair × 100s of issuers would
  // be tens of thousands of URLs of mostly-empty content).
  const marketPages: MetadataRoute.Sitemap = marketPairs.map((slug) => ({
    url: siteURL(`/markets/${encodeURIComponent(slug)}`),
    lastModified: now,
    changeFrequency: 'daily',
    priority: 0.6,
  }));
  // /exchanges/<name> and /dexes/<source> are pre-rendered from the static
  // CEX_INFO / DEX_INFO maps, so they are listed from the same maps: an API
  // source outside them has no page, and a mapped venue the API omits still has one.
  const sourcePages: MetadataRoute.Sitemap = [
    ...sources.map((s) => hrefFor.source(s.name)),
    ...Object.keys(CEX_INFO).map((name) => hrefFor.exchange(name)),
    ...Object.keys(DEX_INFO)
      .filter((source) => source !== 'sdex')
      .map((source) => `/dexes/${source}`),
  ]
    .filter((path) => routeAvailable(path))
    .map((path) => ({
      url: siteURL(path),
      lastModified: now,
      changeFrequency: 'weekly',
      priority: 0.5,
    }));
  // Lending pools — Blend pool detail pages. Small set today
  // (~9 pools), so list every one at priority 0.5.
  const lendingPages: MetadataRoute.Sitemap = lendingPools.map((id) => ({
    url: siteURL(`/lending/${id}`),
    lastModified: now,
    changeFrequency: 'weekly',
    priority: 0.5,
  }));

  return [
    ...staticPages,
    ...incidentPages,
    ...protocolIncidentPages,
    ...adrPages,
    ...archPages,
    ...opsPages,
    ...protocolPages,
    ...convertPages,
    ...assetPages,
    ...issuerPages,
    ...currencyPages,
    ...marketPages,
    ...sourcePages,
    ...lendingPages,
  ];
}

type SitemapSource = { name: string };

// All six listings below go through buildFetch (src/lib/buildFetch.ts):
// bounded retry with backoff instead of one 5s shot, and — except where
// noted — fail-hard via requireRows so a persistent transport failure or
// an authoritative-empty listing fails the BUILD rather than quietly
// shipping a sitemap missing a whole URL family. A bare `catch { return
// [] }` here would make a transient API blip indistinguishable from
// "there are truly zero rows", and Google silently drops the missing
// URLs rather than complaining.

async function fetchSources(): Promise<SitemapSource[]> {
  const rows = requireRows(
    await buildFetchData<SitemapSource[]>('/v1/sources'),
    '/v1/sources listing for sitemap',
  );
  return rows.map((s) => ({ name: s.name }));
}

async function fetchLendingPools(): Promise<string[]> {
  // Empty is tolerated here, same call as /lending/[pool]'s own
  // generateStaticParams: retry covers transport flakiness, but a
  // network with zero live pools right now is a real state, not a
  // broken one — there's no curated fallback to fall back to for the
  // sitemap the way that page has.
  //
  // /v1/lending/pools returns the pool contract address in the `pool`
  // field (matching the /lending/[pool] route's generateStaticParams).
  // Reading `contract_id` here (the field doesn't exist) emitted
  // `/lending/undefined` into the sitemap — a 404 Google penalises.
  const rows =
    (await buildFetchData<{ pool: string }[]>('/v1/lending/pools')) ?? [];
  // Same contract-id filter as /lending/[pool]'s generateStaticParams.
  return rows.map((p) => p.pool).filter((id) => CONTRACT_ID_RE.test(id ?? ''));
}

async function fetchMarketPairs(): Promise<string[]> {
  // Match the per-pair generateStaticParams cap (500) so the
  // sitemap doesn't undercount the routes we actually
  // pre-render. Both places move together so Google sees the same surface that
  // returns 200.
  const rows = requireRows(
    await buildFetchData<{ base: string; quote: string }[]>(
      '/v1/markets?limit=500&order_by=volume_24h_usd_desc',
    ),
    '/v1/markets listing for sitemap',
  );
  return rows.map((m) => `${m.base}~${m.quote}`);
}

type VerifiedRow = Parameters<typeof convertAssets>[0][number] & {
  class: string;
};

// The full verified catalogue: its fiat rows drive the currency pages and
// the fiat convert matrix, its Stellar credit rows the asset convert pages.
async function fetchVerifiedRows(): Promise<VerifiedRow[]> {
  return requireRows(
    await buildFetchData<VerifiedRow[]>('/v1/assets/verified'),
    '/v1/assets/verified listing for sitemap',
  );
}

async function fetchIssuerKeys(): Promise<string[]> {
  const rows = requireRows(
    await buildFetchData<{ g_strkey: string }[]>('/v1/issuers?limit=100'),
    '/v1/issuers listing for sitemap',
  );
  return rows.map((i) => i.g_strkey);
}

async function fetchCoinSlugs(): Promise<string[]> {
  // /v1/assets returns rows with `slug` populated when sourced
  // from the coins reader (rc.47 lift). Fall back to `asset_id`
  // for any row without a friendly slug — those routes are still
  // pre-rendered under /assets/{asset_id}.
  const rows = requireRows(
    await buildFetchData<{ slug?: string; asset_id?: string }[]>(
      '/v1/assets?limit=500',
    ),
    '/v1/assets listing for sitemap',
  );
  return rows.map((d) => d.slug || d.asset_id || '').filter(Boolean);
}
