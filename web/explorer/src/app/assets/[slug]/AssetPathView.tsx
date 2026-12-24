'use client';

import { useEffect } from 'react';
import Link from 'next/link';
import { useQuery } from '@tanstack/react-query';

import { Panel } from '@/components/reveal';
import { apiGet, asExample } from '@/api/client';
import { Button, EmptyState, PageHeader, Skeleton } from '@/components/ui';
import { offChainAssetHref, sacRedirectHref } from '@/lib/assetRoute';
import { errorStatus } from '@/lib/error-status';
import { useLastPathSegment } from '@/lib/useLastPathSegment';
import type { Envelope } from '@/app/explorer-shared';

import { AssetScamCallout } from './AssetScamCallout';
import { AssetTrustFacts } from './AssetTrustFacts';
import { LiveAssetPrice } from './LiveAssetPrice';
import { SacRedirect } from './SacRedirect';
import {
  type PriceBasis,
  provenanceFromBasis,
  scaleContradicted,
} from './priceProvenance';
import { formatCompactUnits } from '@/lib/format';
import { VOLUME_FLOOR_HINT } from '@/lib/supplyFloor';

interface AssetShellDetail {
  /** 'catalogue' = a verified-currency view, which carries no Stellar id. */
  kind?: string;
  asset_id?: string;
  slug?: string;
  type?: string;
  code?: string;
  issuer?: string | null;
  home_domain?: string | null;
  decimals?: number;
  volume_24h_usd?: string | null;
  volume_lower_bound?: boolean;
  /** Fixed-precision decimal string (ADR-0003), or null when undrivable. */
  price_usd?: string | null;
  /** Absent = direct market. See the OpenAPI enum for the other values. */
  price_basis?: PriceBasis;
  price_withheld_reason?: string | null;
  market_cap_decimals_mismatch?: boolean;
  unverified_ticker_collision?: boolean;
  unverified_warning?: { note?: string } | null;
  /**
   * Curated third-party issuer-directory flags. The payload has always
   * carried these — the shell simply ignored them, so a scam-flagged
   * asset outside the pre-rendered top-500 rendered with no warning
   * while the pre-rendered page showed a full "do not trust this asset"
   * banner.
   */
  issuer_directory_tags?: string[] | null;
  issuer_directory_domain?: string | null;
  volume_character?: 'market' | 'operational' | 'concentrated';
  volume_character_signals?: {
    window_days: number;
    top_account_pair_vol_share: number;
  };
  issuer_scam_reason?: string | null;
}

/**
 * AssetPathView — the runtime fallback for asset slugs outside the
 * build-time pre-render (same S1b pattern as /markets' PairPathView).
 *
 * /assets/[slug] pre-renders the top-500 listing + verified catalogue
 * at BUILD time; every other classic asset (194k of them, each with a
 * unique migration-0134 slug the API now resolves) hard-404'd on the
 * static host. functions/assets/[[path]].js serves this shell for any
 * unmatched /assets/* path; the view reads the slug from the URL and
 * hydrates from /v1/assets/{slug} — which accepts catalogue slugs,
 * canonical ids, AND classic slugs, so every spelling works here.
 */
export function AssetPathView() {
  const slug = useLastPathSegment();

  const offChain = offChainAssetHref(slug);
  useEffect(() => {
    if (offChain) window.location.replace(offChain);
  }, [offChain]);

  const detail = useQuery({
    queryKey: ['asset-shell', slug],
    enabled: Boolean(slug) && !offChain,
    queryFn: () =>
      apiGet<Envelope<AssetShellDetail>>(
        `/v1/assets/${encodeURIComponent(slug!)}`,
      ),
    retry: false,
  });

  // A catalogue slug (xlm, usdc) answers with the currency view, which has no asset_id; the
  // verified list maps it to this network's issuance, whose detail the page renders.
  const catalogueSlug =
    detail.data?.data?.kind === 'catalogue' ? detail.data.data.slug : undefined;
  const issuance = useQuery({
    queryKey: ['asset-shell-issuance', catalogueSlug],
    enabled: Boolean(catalogueSlug),
    queryFn: async () => {
      const verified = await apiGet<
        Envelope<{ slug: string; asset_id?: string }[]>
      >('/v1/assets/verified');
      const id = verified.data?.find((r) => r.slug === catalogueSlug)?.asset_id;
      if (!id) return null;
      return apiGet<Envelope<AssetShellDetail>>(
        `/v1/assets/${encodeURIComponent(id)}`,
      );
    },
    retry: false,
  });

  // Restamp the shell's generic baked <title> once the real asset
  // loads — the same HTML serves every long-tail asset URL. Effect,
  // not render-body mutation (react-compiler rule).
  const d = issuance.data?.data ?? detail.data?.data;
  const loadedCode = d?.code;
  const kindNoun = d?.type === 'soroban' ? 'Soroban token' : 'Stellar asset';
  useEffect(() => {
    if (loadedCode) {
      document.title = `${loadedCode} — ${kindNoun} · Stellar Index`;
    }
  }, [loadedCode, kindNoun]);

  if (!slug || offChain || detail.isLoading || issuance.isLoading) {
    return (
      <div className="space-y-4">
        <Skeleton className="h-8 w-64" />
        <Skeleton className="h-40 w-full" />
      </div>
    );
  }

  const sacHref = slug ? sacRedirectHref(slug, d) : null;
  if (sacHref) return <SacRedirect href={sacHref} />;
  // Only a 404 (or a success with no asset_id) is a verdict; any other
  // failure is transient and must not read as "the asset does not exist".
  const failed = detail.isError ? detail : issuance.isError ? issuance : null;
  if (failed && errorStatus(failed.error) !== 404) {
    return (
      <EmptyState
        title="Lookup failed"
        description={`Lookup failed: ${failed.error instanceof Error ? failed.error.message : 'unknown error'}.`}
        action={
          <Button
            variant="secondary"
            size="sm"
            onClick={() => {
              if (detail.isError) void detail.refetch();
              if (issuance.isError) void issuance.refetch();
            }}
          >
            Retry
          </Button>
        }
      />
    );
  }
  if (failed || !d?.asset_id) {
    return (
      <EmptyState
        title="Asset not found"
        description={`No Stellar asset matches “${slug}” — not as a canonical id, a verified-currency slug, or a classic asset slug.`}
      />
    );
  }

  return (
    <div className="space-y-4">
      <PageHeader
        breadcrumbs={[
          { label: 'Home', href: '/' },
          { label: 'Assets', href: '/assets' },
          { label: d.code ?? slug },
        ]}
        title={d.code ?? slug}
      />
      <AssetTrustFacts
        assetID={d.asset_id}
        issuer={d.issuer ?? null}
        directoryTags={d.issuer_directory_tags}
        scamReason={d.issuer_scam_reason}
        directoryDomain={d.issuer_directory_domain}
        volumeCharacter={d.volume_character}
        volumeCharacterSignals={d.volume_character_signals}
      />
      <Panel
        title={`${d.code ?? slug} — asset`}
        hint="rendered live from the API (outside the build-time pre-render)"
        source={asExample('/v1/assets/{id}', { id: slug })}
        bodyClassName="space-y-3"
      >
        {/* Before the price, deliberately: this shell serves the long
            tail (only the top-500 assets are pre-rendered), which is
            exactly where a scam token sits. Renders nothing when the
            asset carries no scam-class flag. */}
        <AssetScamCallout
          directoryTags={d.issuer_directory_tags}
          scamReason={d.issuer_scam_reason}
          directoryDomain={d.issuer_directory_domain}
        />
        {/* Seed from the detail response we ALREADY hold. Passing null
            here threw away a price the page had in hand: /v1/price
            answers for DIRECT markets only, so every two-hop asset —
            the exact population transitive pricing was built for —
            rendered a permanent "—" while /v1/assets was serving a
            real, substance-gated figure. Measured on CAUP7:
            /v1/price → price:null, /v1/assets → 7768.93 basis
            "transitive". usePricePoll keeps a seeded value when the
            poll yields nothing usable, so this cannot regress the
            assets that DO have a direct market. */}
        <LiveAssetPrice
          assetID={d.asset_id}
          initialPrice={d.price_usd ?? null}
          initialProvenance={provenanceFromBasis(d.price_basis, 'vwap1m')}
          initialScaleMismatch={scaleContradicted(d)}
        />
        {d.unverified_warning?.note && (
          <p className="border-warn-300 bg-warn-50 text-warn-700 rounded-md border p-3 text-sm">
            {d.unverified_warning.note}
          </p>
        )}
        <dl className="grid grid-cols-1 gap-2 text-sm sm:grid-cols-2">
          <div>
            <dt className="text-ink-muted">Canonical asset id</dt>
            <dd className="font-mono break-all">{d.asset_id}</dd>
          </div>
          {d.issuer && (
            <div>
              <dt className="text-ink-muted">Issuer</dt>
              <dd className="font-mono break-all">
                <Link
                  className="underline decoration-dotted"
                  href={`/issuers/${d.issuer}`}
                >
                  {d.issuer}
                </Link>
              </dd>
            </div>
          )}
          {d.home_domain && (
            <div>
              <dt className="text-ink-muted">Home domain</dt>
              <dd className="font-mono">{d.home_domain}</dd>
            </div>
          )}
          {d.volume_24h_usd && (
            <div>
              <dt className="text-ink-muted">Volume (24h)</dt>
              <dd
                className="font-mono"
                title={d.volume_lower_bound ? VOLUME_FLOOR_HINT : undefined}
              >
                {d.volume_lower_bound ? '≥ ' : ''}$
                {formatCompactUnits(d.volume_24h_usd)}
              </dd>
            </div>
          )}
        </dl>
      </Panel>
    </div>
  );
}
