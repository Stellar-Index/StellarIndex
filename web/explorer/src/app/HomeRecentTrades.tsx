'use client';

import { useMemo } from 'react';
import { keepPreviousData, useQuery } from '@tanstack/react-query';
import Link from 'next/link';
import { hrefFor } from '@/lib/hrefFor';

import { useMarkets } from '@/api/hooks';
import { useLedgerFollow } from '@/lib/live/hooks';
import { apiGetData } from '@/api/client';
import {
  EmptyState,
  Table,
  TableWrap,
  TBody,
  Td,
  Th,
  THead,
  LinkRow,
  TR,
} from '@/components/ui';

// /v1/history row from the generated OpenAPI contract, via the shared
// alias in src/api/hooks.ts (TradeRow).
import type { TradeRow as Trade } from '@/api/hooks';
import { formatRelative } from '@/lib/format';
import { isOnChainAsset, shortAssetText } from '@/lib/asset-label';

const REFRESH_INTERVAL_MS = 30_000;
// Minimum gap between stream-nudged refetches. Ledgers close every ~5s;
// coalescing to 10s keeps the feed visibly ledger-driven while capping
// the fan-out at 3 pairs × 6 req/min.
const STREAM_COALESCE_MS = 10_000;
const TOP_PAIRS = 3;
// Same key as HomeTopMarkets (25), so the request is shared and prewarmed.
const MARKETS_POOL = 25;
const PER_PAIR_LIMIT = 12;
const DISPLAY_LIMIT = 30;

// Returns 0 on equal ts: a comparator that never ties is inconsistent, so
// Array.sort may reorder same-ledger trades differently on every refetch.
export function compareTradeTsDesc(a: Trade, b: Trade): number {
  return a.ts < b.ts ? 1 : a.ts > b.ts ? -1 : 0;
}

/**
 * First `n` markets, in the given (volume) order, whose base and quote are
 * both on-chain. Off-chain exchange pairs rank high by volume but have no
 * served trade rows.
 */
export function selectOnChainPairs(
  markets: { base: string; quote: string }[],
  n: number,
): { base: string; quote: string }[] {
  return markets
    .filter((m) => isOnChainAsset(m.base) && isOnChainAsset(m.quote))
    .slice(0, n)
    .map((m) => ({ base: m.base, quote: m.quote }));
}

/** Merges per-pair fan-outs newest-first; ties keep fan-out order. */
export function mergeRecentTrades(fanouts: Trade[][], limit: number): Trade[] {
  return fanouts.flat().sort(compareTradeTsDesc).slice(0, limit);
}

/**
 * HomeRecentTrades — rolling feed of the most recent trades
 * across the top-3 on-chain pairs by 24h volume. Pulls from
 * /v1/markets to enumerate the pairs, then fans out to
 * /v1/history?base=…&quote=… for each. Merged client-side by
 * `ts desc` and rendered as a table.
 *
 * Live follow (RT-2): ledger closes from the shared SSE stream nudge
 * the fan-out (coalesced to STREAM_COALESCE_MS) so new trades land
 * within seconds of their ledger — one connection, shared with every
 * other stream consumer on the page, never per-pair (the per-IP
 * stream-cap rationale from MarketsTable). The 30s interval stays as
 * the fallback when the stream is unavailable. The merge cap keeps
 * the panel a fixed height regardless of fan-out depth.
 */
export function HomeRecentTrades() {
  const markets = useMarkets(MARKETS_POOL, 'volume_24h_usd_desc');

  // Fan out per pair, merge by ts desc, take the top DISPLAY_LIMIT.
  const pairs = useMemo(
    () => selectOnChainPairs(markets.data?.markets ?? [], TOP_PAIRS),
    [markets.data],
  );

  // The stream nudge is useLedgerFollow; the 10s coalesce is its
  // minIntervalMs and the 30s fallback is refetchInterval.
  useLedgerFollow(['home-recent-trades'], STREAM_COALESCE_MS);
  const q = useQuery<Trade[]>({
    queryKey: ['home-recent-trades', pairs],
    enabled: pairs.length > 0,
    refetchInterval: REFRESH_INTERVAL_MS,
    placeholderData: keepPreviousData,
    queryFn: async () => {
      const fanouts = await Promise.all(
        pairs.map(async (p) => {
          const rows = await apiGetData<Trade[]>('/v1/history', {
            base: p.base,
            quote: p.quote,
            limit: PER_PAIR_LIMIT,
          });
          // A row does not echo its pair; the request knows it.
          return rows.map((t) => ({
            ...t,
            base_asset: t.base_asset ?? p.base,
            quote_asset: t.quote_asset ?? p.quote,
          }));
        }),
      );
      return mergeRecentTrades(fanouts, DISPLAY_LIMIT);
    },
  });
  const trades = q.data ?? [];
  // Loading until the markets list resolved and, when it yielded pairs, the fan-out did.
  const loading =
    markets.isLoading || (pairs.length > 0 && q.isLoading && !q.isError);
  const error = q.isError
    ? q.error instanceof Error
      ? q.error.message
      : 'Network error'
    : null;

  return (
    <section className="space-y-3">
      <div className="flex items-baseline justify-between">
        <div className="space-y-1">
          <h2 className="text-h3 text-ink flex items-center gap-2 font-semibold">
            Recent trades
            <span
              className="bg-up inline-flex h-2 w-2 rounded-full"
              aria-label="live feed"
              title="live feed"
            />
          </h2>
          <p className="text-ink-body text-sm">
            Live feed merging the latest trades across the top {TOP_PAIRS}{' '}
            on-chain pairs by 24h USD volume. Ticks with ledger closes.
          </p>
        </div>
      </div>
      {error && (
        <div className="rounded-card border-down-subtle bg-down-subtle/30 text-down border px-4 py-2 text-xs">
          Live feed unreachable: {error}
        </div>
      )}
      {trades.length === 0 ? (
        <EmptyState
          title={
            loading ? 'Waiting for first trades…' : 'No recent on-chain trades'
          }
        />
      ) : (
        <TableWrap className="max-h-96 overflow-y-auto">
          <Table>
            <THead className="sticky top-0 z-10">
              <TR className="hover:bg-transparent">
                <Th>Time</Th>
                <Th>Pair</Th>
                <Th>Source</Th>
                <Th align="right">Price</Th>
              </TR>
            </THead>
            <TBody className="font-mono text-xs">
              {trades.map((t, i) => {
                // Both sides need to be defined to construct a
                // valid /markets/<base~quote> route. If either
                // is null (rare — see comment in `shortAssetText()`), we
                // render the row but don't link it; sending the
                // user to /markets/native~undefined would 404.
                const linkable = !!t.base_asset && !!t.quote_asset;
                const slug = linkable ? `${t.base_asset}~${t.quote_asset}` : '';
                const pairLabel = (
                  <>
                    {shortAssetText(t.base_asset)} /{' '}
                    {shortAssetText(t.quote_asset)}
                  </>
                );
                return (
                  <LinkRow
                    href={
                      linkable ? `/markets/${encodeURIComponent(slug)}` : null
                    }
                    key={`${t.ts}-${t.source}-${i}`}
                  >
                    <Td className="text-ink-muted tabular-nums">
                      {t.tx_hash ? (
                        <Link
                          href={`/transactions/${t.tx_hash}/`}
                          className="hover:text-brand-600 hover:underline"
                          title={`View transaction ${t.tx_hash}`}
                        >
                          {formatRelative(t.ts, { suffix: false })}
                        </Link>
                      ) : (
                        formatRelative(t.ts, { suffix: false })
                      )}
                    </Td>
                    <Td>
                      {linkable ? (
                        <Link
                          href={`/markets/${encodeURIComponent(slug)}`}
                          className="hover:text-brand-600"
                        >
                          {pairLabel}
                        </Link>
                      ) : (
                        <span>{pairLabel}</span>
                      )}
                    </Td>
                    <Td className="text-ink-body tracking-wider uppercase">
                      <Link
                        href={hrefFor.source(t.source)}
                        className="hover:text-brand-600"
                      >
                        {t.source}
                      </Link>
                    </Td>
                    <Td align="right" className="tabular-nums">
                      {t.price ?? '—'}
                    </Td>
                  </LinkRow>
                );
              })}
            </TBody>
          </Table>
        </TableWrap>
      )}
    </section>
  );
}
