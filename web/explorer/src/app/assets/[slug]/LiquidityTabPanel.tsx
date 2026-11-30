import Link from 'next/link';
import { hrefFor } from '@/lib/hrefFor';

import { Panel } from '@/components/reveal';
import {
  Badge,
  Callout,
  Table,
  THead,
  TBody,
  Th,
  Td,
  LinkRow,
} from '@/components/ui';
import { asExample } from '@/api/client';
import {
  compareDecimalDesc,
  divideDecimalString,
  formatCompact,
  formatCompactUnits,
  formatPairPrice,
} from '@/lib/format';
// /v1/pools row from the generated OpenAPI contract (spec PoolRow, via
// the shared alias in src/api/hooks.ts).
import type { Pool as PoolRow } from '@/api/hooks';
import { buildFetchEnvelope } from '@/lib/buildFetch';
import { BUILD_WARM_SET, buildWarmPath } from '@/lib/buildWarmSet';
import { assetIdentityLabel } from '@/lib/asset-label';
import { LiquidityVenueBars } from './LiquidityVenueBars';
import { bakedAtDeploy } from './priceProvenance';
import { withheldNote } from './headerNotes';

/** poolsForAssetPath is the panel's /v1/pools read, shared with the build warm-up. */
export function poolsForAssetPath(assetID: string): string {
  return buildWarmPath(BUILD_WARM_SET.assetPools, { asset: assetID });
}

/**
 * fetchPoolsForAsset returns the pool rows, or `null` when we could not
 * read them at all (CI stub, 404, persistent 503/timeout/transport error).
 *
 * The null is load-bearing: /v1/pools answers 503 on its documented
 * trades-hypertable ceiling, and this panel's empty state asserts "no
 * DEX pools observed touching {code} in the trailing 14 days" — a claim
 * that would otherwise be BAKED INTO THE STATIC EXPORT off a transport
 * blip (the incident class src/lib/buildFetch.ts's header documents).
 * softFail: an unread pool list renders as unavailable rather than failing
 * the export; two attempts keep a cold endpoint from stalling the page.
 */
async function fetchPoolsForAsset(
  assetID: string,
): Promise<{ rows: PoolRow[]; truncated: boolean; degraded: boolean } | null> {
  const env = await buildFetchEnvelope<PoolRow[]>(poolsForAssetPath(assetID), {
    softFail: true,
    attempts: 2,
  });
  if (!Array.isArray(env.data)) return null;
  return {
    rows: env.data,
    // A next cursor means more pools exist than this one page holds.
    truncated: Boolean(env.pagination?.next),
    degraded: env.degraded === true,
  };
}

/**
 * LiquidityTabPanel — every DEX pool that touches this asset on
 * either side, ranked by 24h USD volume. Single fetch to
 * `/v1/pools?asset=<assetID>` (the OR-shape filter) — the API does the
 * OR predicate server-side (no two parallel `?base=` + `?quote=`
 * fetches merged client-side), so we get one cache key, one SQL scan, and a smaller cached
 * payload.
 *
 * Server component of a static export: fetched once at build time, so the
 * volume and trade figures are captioned with the build time. Empty-state
 * when the asset has no DEX activity in the recency window.
 */
export async function LiquidityTabPanel({
  assetID,
  code,
  scaleMismatch,
}: {
  assetID: string;
  code: string;
  /** The page's scale verdict: `last_price` is normalised by the projection it contradicts. */
  scaleMismatch: boolean | null;
}) {
  const page = await fetchPoolsForAsset(assetID);
  const rows = page?.rows ?? null;
  const truncated = page?.truncated === true;
  const degraded = page?.degraded === true;
  // Defensive client-side filter: older API versions silently
  // ignore unknown query params, so on a pre-`?asset=` deployment
  // the response would be the global top pools (every asset
  // detail page would render the same list). Drop this once every
  // region runs a release that includes the filter.
  const merged = (rows ?? [])
    .filter((p) => p.base === assetID || p.quote === assetID)
    .map((p) => ({
      ...p,
      side: (p.base === assetID ? 'base' : 'quote') as 'base' | 'quote',
    }))
    .sort((a, b) => compareDecimalDesc(a.volume_24h_usd, b.volume_24h_usd));

  return (
    <Panel
      headingLevel={2}
      title={
        truncated
          ? `Liquidity — the ${merged.length} most active DEX pools touching ${code}`
          : `Liquidity — every DEX pool that touches ${code}`
      }
      hint={`Per-source breakdown across DEXes. Backed by /v1/pools?asset= (base OR quote). Prices, 24h volume and trades ${bakedAtDeploy()}.`}
      source={asExample('/v1/pools', {
        asset: assetID,
        limit: 100,
        order_by: 'volume_24h_usd_desc',
      })}
      bodyClassName="-mx-4"
    >
      {rows == null ? (
        <div className="px-4">
          <Callout tone="warn">
            <p>
              Pool list unavailable: {code}&apos;s DEX pools are unknown, not
              absent.
            </p>
          </Callout>
        </div>
      ) : merged.length === 0 && !degraded ? (
        <p className="text-ink-muted px-4 py-3 text-sm">
          No DEX pools touching {code} in the trailing 14 days.
        </p>
      ) : (
        <div className="overflow-x-auto">
          {degraded && (
            <div className="px-4 pb-3">
              <Callout tone="warn">
                <p>
                  Pool list incomplete: the API marked its answer partial when
                  this page was built, so {code}&apos;s pools here are a subset,
                  not the whole list.
                </p>
              </Callout>
            </div>
          )}
          <LiquidityVenueBars pools={merged} truncated={truncated} />
          <Table>
            <THead>
              <tr>
                <Th>Venue</Th>
                <Th>Pair</Th>
                <Th align="right">Last price</Th>
                <Th align="right">24h volume</Th>
                <Th align="right">24h trades</Th>
                <Th align="right">Avg trade</Th>
                <Th>Side</Th>
              </tr>
            </THead>
            <TBody>
              {merged.map((p) => {
                const slug = encodeURIComponent(`${p.base}~${p.quote}`);
                // A floor divided by the full trade count is not an average.
                const floor = p.volume_lower_bound === true;
                const avgTrade = floor
                  ? null
                  : divideDecimalString(p.volume_24h_usd, p.trade_count_24h);
                const lpFixed =
                  p.last_price && !scaleMismatch
                    ? formatPairPrice(p.last_price)
                    : null;
                return (
                  <LinkRow
                    href={`/markets/${slug}`}
                    key={`${p.source}|${p.base}|${p.quote}|${p.side}`}
                  >
                    <Td>
                      <Link
                        href={hrefFor.source(p.source)}
                        className="hover:underline"
                      >
                        <Badge tone="neutral" className="font-mono">
                          {p.source}
                        </Badge>
                      </Link>
                    </Td>
                    <Td className="whitespace-nowrap">
                      <Link
                        href={`/markets/${slug}`}
                        className="text-ink hover:text-brand-600 font-mono text-xs"
                        title={`${p.base} / ${p.quote}`}
                      >
                        {assetIdentityLabel(p.base)} /{' '}
                        {assetIdentityLabel(p.quote)}
                      </Link>
                    </Td>
                    <Td align="right">
                      {lpFixed ? (
                        <span className="font-mono">{lpFixed}</span>
                      ) : scaleMismatch && p.last_price ? (
                        <span className="text-ink-faint">
                          {withheldNote('decimals_mismatch')}
                        </span>
                      ) : (
                        <span className="text-ink-faint">—</span>
                      )}
                    </Td>
                    <Td align="right">
                      {p.volume_24h_usd ? (
                        <span
                          className="font-mono"
                          title={
                            floor
                              ? 'Lower bound: unvalued pools and trades without a trade-time USD value are excluded.'
                              : undefined
                          }
                        >
                          {floor ? '≥ ' : ''}$
                          {formatCompactUnits(p.volume_24h_usd)}
                        </span>
                      ) : (
                        <span className="text-ink-faint">—</span>
                      )}
                    </Td>
                    <Td align="right">
                      <span className="text-ink-muted font-mono">
                        {formatCompact(p.trade_count_24h)}
                      </span>
                    </Td>
                    <Td align="right">
                      {avgTrade ? (
                        <span className="text-ink-muted font-mono">
                          ${formatCompactUnits(avgTrade)}
                        </span>
                      ) : (
                        <span className="text-ink-faint">—</span>
                      )}
                    </Td>
                    <Td>
                      <Badge tone="neutral">{p.side}</Badge>
                    </Td>
                  </LinkRow>
                );
              })}
            </TBody>
          </Table>
        </div>
      )}
    </Panel>
  );
}
