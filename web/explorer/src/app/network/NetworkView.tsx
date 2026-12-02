'use client';

import { useState } from 'react';
import dynamic from 'next/dynamic';
import Link from 'next/link';
import { useQuery } from '@tanstack/react-query';

import { Panel } from '@/components/reveal';
import { apiGet, asExample } from '@/api/client';
import {
  Container,
  PageHeader,
  EmptyState,
  Skeleton,
  Stat,
  StatCell,
  StatGrid,
  Table,
  TableWrap,
  TBody,
  Td,
  Th,
  THead,
  LinkRow,
  TR,
} from '@/components/ui';
import {
  useNetworkStats,
  usePools,
  useSources,
  isOnChainSource,
} from '@/api/hooks';
import type { AssetDetail, NetworkStats } from '@/api/hooks';
import type { paths } from '@/api/types';
import { DonutChart } from '@/components/charts/DonutChart';
import { FreshnessMarker } from '@/components/primitives';
import { OperationMixPanel } from '@/components/NetworkInsight';
import {
  CountSparkline,
  UpgradeBadges,
  closeIntervals,
} from '@/components/ChainCharts';
import {
  compareDecimalDesc,
  formatCompact,
  formatCompactUnits,
  sumUsdVolumes,
} from '@/lib/format';
import {
  type Envelope,
  type Ledger,
  type LedgersPage,
  relativeAge,
  stroopsToXlm,
} from '../explorer-shared';
import { shortAssetText } from '@/lib/asset-label';
import { availableRoutes } from '@/lib/network-routes';
import { CURRENT_NETWORK } from '@/lib/networks';
import { hrefFor } from '@/lib/hrefFor';

const LineChart = dynamic(
  () => import('@/components/charts/LineChart').then((m) => m.LineChart),
  { ssr: false, loading: () => <div className="h-[320px]" /> },
);

// Wire shapes derived from the generated OpenAPI contract
// (src/api/types.ts, `make web-generate-api`).
type ThroughputResp = NonNullable<
  paths['/network/throughput']['get']['responses'][200]['content']['application/json']['data']
>;

type Metric = 'ops' | 'txs' | 'events' | 'ledgers';
const METRICS: { key: Metric; label: string }[] = [
  { key: 'ops', label: 'Operations' },
  { key: 'txs', label: 'Transactions' },
  { key: 'events', label: 'Contract events' },
  { key: 'ledgers', label: 'Ledgers' },
];
const WINDOWS = [30, 90, 365];
// Axis labels as 16M rather than 16000000.00.
const COMPACT_AXIS = {
  type: 'custom' as const,
  minMove: 0.01,
  formatter: (n: number) => formatCompact(n),
};

// Only mainnet has the post-2019 XLM supply story: 50 B genesis + the
// inflation pool, frozen by the October 2019 vote, with the SDF
// mandate/upgrade-reserve accounts excluded from circulating
// (docs/methodology/xlm-circulating-supply.md). The API's XLM supply
// computer is NOT network-aware — testnet serves the
// mainnet 50.0B constant (`supply_basis: xlm_total_only`) even though its
// genesis is 100 B with no burn — so the served figures are only fetched
// and shown on mainnet; test nets show the ledger header alone.
const IS_MAINNET = CURRENT_NETWORK.id === 'mainnet';

export function NetworkView() {
  const [metric, setMetric] = useState<Metric>('ops');
  const [windowDays, setWindowDays] = useState(30);

  // Shared hook: the same query key also caches the home page's envelope.
  const statsQ = useNetworkStats();

  const ledgersQ = useQuery<LedgersPage>({
    queryKey: ['/v1/ledgers', 'network-strip'],
    queryFn: async () =>
      (await apiGet<Envelope<LedgersPage>>('/v1/ledgers', { limit: 12 })).data,
    staleTime: 10_000,
  });

  const tpQ = useQuery<ThroughputResp>({
    queryKey: ['/v1/network/throughput', windowDays],
    queryFn: async () =>
      (
        await apiGet<Envelope<ThroughputResp>>('/v1/network/throughput', {
          window_days: windowDays,
        })
      ).data,
    staleTime: 60_000,
  });

  const buckets = tpQ.data?.buckets ?? [];
  // Today's bucket is still accumulating (`partial`) — the API contract
  // (GET /network/throughput) says to exclude it. Plotting it ends
  // every daily series on a phantom cliff; drop it from BOTH the series
  // and the headline total (same pattern as NetworkInsight).
  const completeBuckets = buckets.filter((b) => !b.partial);
  const points = completeBuckets.map((b) => ({
    time: Math.floor(Date.parse(`${b.day ?? ''}T00:00:00Z`) / 1000),
    value: b[metric] ?? 0,
  }));
  const summary = throughputSummary(completeBuckets, metric);
  // Protocol-upgrade step markers: a marker on the day the end-of-day
  // protocol_version first differs from the previous complete day's.
  // Empty when the API doesn't serve protocol_version yet (no
  // fabricated upgrade dates) or no upgrade fell inside the window.
  // protocol_version is a uint32 with no omitempty, so it is never absent
  // on the wire — the real "unknown" sentinel is 0 (lake sentinel rows),
  // which must not mint phantom "protocol v0"/"vN" markers: both sides of
  // a step must be a real (>0) version.
  const upgradeMarkers = completeBuckets.flatMap((b, i) => {
    if (i === 0) return [];
    const prev = completeBuckets[i - 1].protocol_version;
    const cur = b.protocol_version;
    if (prev == null || cur == null || prev <= 0 || cur <= 0 || cur === prev)
      return [];
    return [
      {
        time: Math.floor(Date.parse(`${b.day ?? ''}T00:00:00Z`) / 1000),
        label: `protocol v${cur}`,
        short: `v${cur}`,
      },
    ];
  });

  const s = statsQ.data?.data;
  const tip = ledgersQ.data?.ledgers?.[0];

  return (
    <Container className="space-y-6 py-8">
      <div className="space-y-1">
        <PageHeader
          breadcrumbs={[{ label: 'Home', href: '/' }, { label: 'Network' }]}
          title="Network"
        />
        {/* The rail carries one Network entry;
            the chain sub-surfaces are reached from this hub. */}
        <nav
          aria-label="Network sub-surfaces"
          className="flex flex-wrap gap-2 pt-2"
        >
          {[
            { href: '/network/ledgers', label: 'Ledgers' },
            { href: '/network/operations', label: 'Operations' },
            { href: '/transactions', label: 'Transactions' },
            { href: '/sources', label: 'Sources' },
          ].map((l) => (
            <Link
              key={l.href}
              href={l.href}
              className="border-line bg-surface text-ink-body hover:border-brand-500 hover:text-brand-600 rounded-lg border px-3 py-1 text-sm font-medium shadow-xs"
            >
              {l.label}
            </Link>
          ))}
        </nav>
      </div>

      <HeroStats stats={s} tip={tip} recent={ledgersQ.data?.ledgers} />

      <Panel
        headingLevel={2}
        title="Throughput"
        source={asExample('/v1/network/throughput', {
          window_days: windowDays,
        })}
        download={{
          name: `network-throughput-${windowDays}d`,
          columns: THROUGHPUT_CSV_COLUMNS,
          rows: completeBuckets.map((b) => ({
            day: b.day,
            ledgers: b.ledgers,
            txs: b.txs,
            ops: b.ops,
            events: b.events,
            protocol_version: b.protocol_version,
          })),
        }}
        bodyClassName="space-y-4"
      >
        <div className="flex flex-wrap items-center gap-2">
          <div className="flex gap-1">
            {METRICS.map((m) => (
              <button
                key={m.key}
                onClick={() => setMetric(m.key)}
                className={`rounded-md px-2.5 py-1 text-xs ${
                  metric === m.key
                    ? 'bg-brand-fill text-white'
                    : 'border-line text-ink-body hover:border-brand-500 border'
                }`}
              >
                {m.label}
              </button>
            ))}
          </div>
          <div className="ml-auto flex gap-1">
            {WINDOWS.map((d) => (
              <button
                key={d}
                onClick={() => setWindowDays(d)}
                className={`rounded-md px-2.5 py-1 text-xs ${
                  windowDays === d
                    ? 'bg-line text-ink'
                    : 'border-line text-ink-body hover:border-brand-500 border'
                }`}
              >
                {d}d
              </button>
            ))}
          </div>
        </div>

        {tpQ.isLoading && <Skeleton className="h-[320px] w-full" />}
        {tpQ.isError && (
          <p className="text-ink-muted text-sm">
            Throughput is unavailable right now.
          </p>
        )}
        {tpQ.data && points.length === 0 && (
          <p className="text-ink-muted text-sm">
            No ledgers in this window yet.
          </p>
        )}
        {points.length > 0 && (
          <>
            <p className="text-ink-body text-sm">
              <span className="font-mono tabular-nums">
                {formatCompact(summary.total)}
              </span>{' '}
              {METRICS.find((m) => m.key === metric)?.label.toLowerCase()} over
              the last {completeBuckets.length} complete days
              {metric !== 'ledgers' && (
                <>
                  {' · '}
                  <span className="font-mono tabular-nums">
                    {summary.perSecond.toFixed(1)}
                  </span>
                  /s average
                </>
              )}
              {summary.peak && (
                <>
                  {' · peak '}
                  <span className="font-mono tabular-nums">
                    {formatCompact(summary.peak.value)}
                  </span>{' '}
                  on {summary.peak.day}
                </>
              )}
            </p>
            <LineChart
              data={points}
              height={320}
              positive
              priceFormat={COMPACT_AXIS}
              markers={upgradeMarkers}
              ariaLabel={`Daily ${metric} on the Stellar network over the last ${windowDays} days${
                upgradeMarkers.length > 0
                  ? `, with ${upgradeMarkers.length} protocol upgrade marker(s)`
                  : ''
              }`}
            />
            <UpgradeBadges markers={upgradeMarkers} />
          </>
        )}
      </Panel>

      <ChainEconomics buckets={completeBuckets} windowDays={windowDays} />

      <div className="grid gap-6 lg:grid-cols-2">
        <OperationMixPanel headingLevel={2} />
        <LatestLedgers
          ledgers={ledgersQ.data?.ledgers}
          loading={ledgersQ.isLoading}
          error={ledgersQ.isError}
        />
      </div>

      <div className="grid gap-6 lg:grid-cols-2">
        <TopMarkets />
        <ActiveSources />
      </div>

      <NetworkComposition />

      <DigDeeper />
    </Container>
  );
}

const THROUGHPUT_CSV_COLUMNS = [
  'day',
  'ledgers',
  'txs',
  'ops',
  'events',
  'protocol_version',
] as const;

/** Window total, mean rate per second, and the busiest complete day for one metric. */
export function throughputSummary(
  buckets: NonNullable<ThroughputResp['buckets']>,
  metric: Metric,
): {
  total: number;
  perSecond: number;
  peak: { day: string; value: number } | null;
} {
  let total = 0;
  let peak: { day: string; value: number } | null = null;
  for (const b of buckets) {
    const v = b[metric] ?? 0;
    total += v;
    if (!peak || v > peak.value) peak = { day: b.day ?? '', value: v };
  }
  const seconds = buckets.length * 86_400;
  return { total, perSecond: seconds > 0 ? total / seconds : 0, peak };
}

const isStroops = (s: string | undefined): s is string =>
  !!s && /^\d+$/.test(s);

// dailyFeeBurn — XLM burned in fees per day: the fee_pool delta from the
// previous day, less any credit the pool got outside a transaction fee
// (fee_pool_adjustment, e.g. a protocol upgrade).
export function dailyFeeBurn(
  rows: NonNullable<ThroughputResp['buckets']>,
): { day: string; xlm: number }[] {
  const out: { day: string; xlm: number }[] = [];
  for (let i = 1; i < rows.length; i++) {
    const prev = rows[i - 1].fee_pool;
    const cur = rows[i].fee_pool;
    if (!isStroops(prev) || !isStroops(cur)) continue;
    const adj = rows[i].fee_pool_adjustment;
    const delta =
      BigInt(cur) -
      BigInt(prev) -
      (adj && /^-?\d+$/.test(adj) ? BigInt(adj) : 0n);
    // Delta in stroops is small (daily fees) — exact in a JS number.
    out.push({ day: rows[i].day ?? '', xlm: Number(delta) / 1e7 });
  }
  return out;
}

// ChainEconomics — the chain-state series that ride the same
// /v1/network/throughput scan: daily fee burn (the delta of the
// cumulative fee_pool between consecutive COMPLETE days — fee_pool
// only ever grows post-inflation-removal, so the delta is the XLM
// the network burned in fees that day) and total XLM in existence.
// Buckets are stroop strings past 2^53 (ADR-0003): divide as BigInt
// first, then convert the safely-small quotient/delta to a JS
// number for chart geometry only. Renders an honest note instead of
// charts when the API doesn't serve the fields yet.
function ChainEconomics({
  buckets,
  windowDays,
}: {
  buckets: ThroughputResp['buckets'];
  windowDays: number;
}) {
  const rows = buckets ?? [];
  const dayEpoch = (day: string | undefined) =>
    Math.floor(Date.parse(`${day ?? ''}T00:00:00Z`) / 1000);

  const served = rows.some(
    (b) => isStroops(b.fee_pool) || isStroops(b.total_coins),
  );

  const feeBurn = dailyFeeBurn(rows).map((b) => ({
    time: dayEpoch(b.day),
    value: b.xlm,
  }));

  const totalCoins = rows
    .filter((b) => isStroops(b.total_coins))
    .map((b) => ({
      time: dayEpoch(b.day),
      // BigInt divide to XLM first (truncates sub-XLM), then the ~5e10
      // quotient is float-safe.
      value: Number(BigInt(b.total_coins as string) / 10_000_000n),
    }));

  return (
    <div className="grid gap-6 lg:grid-cols-2">
      <Panel
        headingLevel={2}
        title="Daily fee burn"
        hint={
          <span title="The day-over-day delta of the cumulative network fee pool, off each day's last ledger, less any non-fee credit to the pool (a protocol upgrade).">
            XLM paid in fees per complete UTC day
          </span>
        }
        source={asExample('/v1/network/throughput', {
          window_days: windowDays,
        })}
      >
        {!served && (
          <p className="text-ink-muted text-sm">
            Chain-state series unavailable — the API isn&apos;t serving fee-pool
            buckets yet.
          </p>
        )}
        {served && feeBurn.length === 0 && (
          <p className="text-ink-muted text-sm">
            Not enough complete days in this window to compute a delta.
          </p>
        )}
        {feeBurn.length > 0 && (
          <LineChart
            data={feeBurn}
            height={220}
            positive
            priceFormat={COMPACT_AXIS}
            legend={{
              valueLabel: 'XLM burned',
              formatValue: (n) =>
                `${n.toLocaleString('en-US', { maximumFractionDigits: 0 })} XLM`,
            }}
            ariaLabel={`Daily XLM fee burn over the last ${windowDays} days`}
          />
        )}
      </Panel>
      <Panel
        headingLevel={2}
        title="Ledger total_coins"
        hint={
          <span
            title={
              IS_MAINNET
                ? "The ledger header's total_coins at each day's last ledger. The field was never lowered by the October 2019 burn, so it still counts the ~55B lumens SDF destroyed; the 50.0B total supply is on the strip above. XLM has no ongoing issuance, so the line is flat."
                : "The ledger header's total_coins at each day's last ledger. XLM has no ongoing issuance, so the line is flat."
            }
          >
            {IS_MAINNET
              ? "Each day's last ledger · includes the 2019 burn"
              : "Each day's last ledger"}
          </span>
        }
        source={asExample('/v1/network/throughput', {
          window_days: windowDays,
        })}
      >
        {!served && (
          <p className="text-ink-muted text-sm">
            Chain-state series unavailable — the API isn&apos;t serving
            total-coins buckets yet.
          </p>
        )}
        {served && totalCoins.length === 0 && (
          <p className="text-ink-muted text-sm">
            No complete days in this window.
          </p>
        )}
        {totalCoins.length > 0 && (
          <LineChart
            data={totalCoins}
            height={220}
            positive
            priceFormat={COMPACT_AXIS}
            area={false}
            legend={{
              valueLabel: 'Ledger total_coins',
              formatValue: (n) => `${formatCompact(n)} XLM`,
            }}
            ariaLabel={`Ledger-header total_coins over the last ${windowDays} days`}
          />
        )}
      </Panel>
    </div>
  );
}

// HeroStats — the network at-a-glance, blending the aggregate
// /v1/network/stats snapshot with the chain-state fields off the
// freshest ledger header (total XLM, fee pool, protocol version).
function HeroStats({
  stats: s,
  tip,
  recent,
}: {
  stats?: NetworkStats;
  tip?: Ledger;
  recent?: Ledger[];
}) {
  // XLM supply as SERVED on /v1/assets/native. An "XLM
  // supply 2.11× route divergence" arises if this strip shows the ledger header's
  // total_coins (~105B, which still counts the ~55B burned in 2019) as
  // "Total XLM" while /assets/native serves total_supply 50.0B — two
  // unlabeled figures 2.11× apart read as a bug. Lead with the served
  // figure, and caption the ledger-header one with what it is.
  const nativeQ = useQuery<AssetDetail>({
    queryKey: ['/v1/assets/native', 'network-strip'],
    queryFn: async () =>
      (await apiGet<Envelope<AssetDetail>>('/v1/assets/native', {})).data,
    staleTime: 60_000,
    enabled: IS_MAINNET,
  });
  const native = IS_MAINNET ? nativeQ.data : undefined;
  const totalSupply = native?.total_supply ?? null;
  // Circulating is only meaningful when the SDF reserve exclusion was
  // actually applied; `xlm_total_only` is the honest misconfig signal
  // (circulating == total) and must not be captioned as circulating.
  const circulating =
    native?.supply_basis === 'xlm_sdf_reserve_exclusion'
      ? (native.circulating_supply ?? null)
      : null;
  // Stellar ON-CHAIN 24h volume (SDEX + Soroban DEXes), summed from the
  // DEX-subclass /v1/sources. /v1/network/stats.volume_24h_usd is the
  // ALL-source total (CEX feeds dominate) — not "Stellar volume".
  // Matches the home strip. (The "Volume by venue type" donut below
  // still shows the full CEX-vs-on-chain split by design.)
  const { data: sources } = useSources(undefined, true);
  const onChain = (sources ?? []).filter(isOnChainSource);
  const { total: stellarVolume, lowerBound: volumeLowerBound } = sumUsdVolumes(
    onChain.filter((x) => x.subclass === 'dex'),
  );
  // Stellar markets = active (venue, pair) pools summed across on-chain
  // DEX venues (a pair traded on two DEXes counts as two markets).
  const stellarMarkets = onChain.reduce(
    (sum, x) => sum + (x.markets_count_24h ?? 0),
    0,
  );
  const stellarSources = onChain.length;
  return (
    <StatGrid cols={4}>
      <StatCell>
        <Stat
          label="Latest ledger"
          value={s ? `#${s.latest_ledger.toLocaleString('en-US')}` : '—'}
          sub={
            tip
              ? `${relativeAge(tip.close_time)} · protocol v${tip.protocol_version}`
              : undefined
          }
        />
        <CountSparkline
          values={closeIntervals(recent ?? [])}
          label="Seconds between ledger closes"
          noun="closes"
        />
      </StatCell>
      <StatCell>
        <Stat
          label="24h volume"
          value={
            stellarVolume != null && Number(stellarVolume) > 0
              ? `${volumeLowerBound ? '≥ ' : ''}$${formatCompactUnits(stellarVolume)}`
              : '—'
          }
          sub={
            volumeLowerBound
              ? 'Stellar on-chain, lower bound'
              : 'Stellar on-chain'
          }
        />
      </StatCell>
      <StatCell>
        <Stat
          label="Stellar markets (24h)"
          value={stellarMarkets > 0 ? formatCompact(stellarMarkets) : '—'}
          sub="across DEX venues"
        />
      </StatCell>
      <StatCell>
        <Stat
          label="Assets indexed"
          value={s ? formatCompact(s.assets_indexed) : '—'}
        />
      </StatCell>
      <StatCell>
        {totalSupply ? (
          <Stat
            label="Total XLM"
            value={xlmCompact(totalSupply)}
            sub={
              <>
                <div>
                  {circulating
                    ? `${xlmCompact(circulating)} circulating · SDF reserves excluded`
                    : 'post-2019 supply'}
                </div>
                {tip?.total_coins && (
                  <div>
                    ledger total_coins {xlmCompact(tip.total_coins)} · includes
                    the 2019 burn
                    {tip.fee_pool
                      ? ` · ${xlmCompact(tip.fee_pool)} fee pool`
                      : ''}
                  </div>
                )}
              </>
            }
          />
        ) : (
          <Stat
            label="Ledger total_coins"
            value={tip?.total_coins ? xlmCompact(tip.total_coins) : '—'}
            sub={
              <>
                <div>
                  {IS_MAINNET
                    ? 'ledger header · includes the 2019 burn'
                    : 'ledger header'}
                </div>
                {tip?.fee_pool && (
                  <div>{xlmCompact(tip.fee_pool)} XLM in fee pool</div>
                )}
              </>
            }
          />
        )}
      </StatCell>
      <StatCell>
        <Stat
          label="Base fee"
          value={
            tip?.base_fee != null
              ? Number(tip.base_fee).toLocaleString('en-US')
              : '—'
          }
          sub="stroops / op"
        />
      </StatCell>
      <StatCell>
        <Stat
          label="Stellar sources"
          value={stellarSources > 0 ? String(stellarSources) : '—'}
          sub="on-chain venues"
        />
      </StatCell>
      <StatCell>
        <Stat
          label="Network"
          value={CURRENT_NETWORK.stellarName}
          sub={
            tip
              ? `${formatCompact(tip.tx_count ?? 0)} tx · ${formatCompact(tip.op_count ?? 0)} ops last ledger`
              : CURRENT_NETWORK.tag
          }
        />
        <CountSparkline
          values={[...(recent ?? [])].reverse().map((l) => l.tx_count ?? 0)}
          label="Transactions per ledger, latest 12"
        />
      </StatCell>
    </StatGrid>
  );
}

// OperationMix — proportional bars of operation types over the
// trailing ~24h, straight from the /v1/operations type aggregate.
// Far more legible than the raw chip cloud on /operations.
// LatestLedgers — the chain tip, newest first. Each row deep-links
// to the per-ledger explorer page.
const LEDGER_CSV_COLUMNS = [
  'sequence',
  'close_time',
  'tx_count',
  'op_count',
  'soroban_event_count',
  'close_gap_s',
] as const;

/** Seconds each ledger closed after the one before it; rows are newest first, so the oldest has none. */
export function closeGaps(
  rows: Pick<Ledger, 'close_time'>[],
): (number | null)[] {
  return rows.map((l, i) => {
    const prev = rows[i + 1];
    if (!prev || !l.close_time || !prev.close_time) return null;
    const ms = Date.parse(l.close_time) - Date.parse(prev.close_time);
    return Number.isFinite(ms) ? Math.round(ms / 1000) : null;
  });
}

function LatestLedgers({
  ledgers,
  loading,
  error,
}: {
  ledgers?: Ledger[];
  loading: boolean;
  error: boolean;
}) {
  const rows = (ledgers ?? []).slice(0, 12);
  const gaps = closeGaps(rows);
  return (
    <Panel
      headingLevel={2}
      title="Latest ledgers"
      source={asExample('/v1/ledgers', { limit: 12 })}
      download={{
        name: 'latest-ledgers',
        columns: LEDGER_CSV_COLUMNS,
        rows: rows.map((l, i) => ({
          sequence: l.sequence,
          close_time: l.close_time,
          tx_count: l.tx_count,
          op_count: l.op_count,
          soroban_event_count: l.soroban_event_count,
          close_gap_s: gaps[i],
        })),
      }}
      bodyClassName="-mx-4 -mb-4"
    >
      {loading && (
        <div className="px-4 pb-4">
          <Skeleton className="h-40 w-full" />
        </div>
      )}
      {error && (
        <p className="text-ink-muted px-4 pb-4 text-sm">
          Ledgers are unavailable right now.
        </p>
      )}
      {!loading && !error && rows.length === 0 && (
        <div className="px-4 pb-4">
          <EmptyState title="No ledgers yet." />
        </div>
      )}
      {rows.length > 0 && (
        <TableWrap className="rounded-none border-0">
          <Table>
            <THead>
              <TR className="hover:bg-transparent">
                <Th>Ledger</Th>
                <Th align="right">Txs</Th>
                <Th align="right">Ops</Th>
                <Th align="right">Events</Th>
                <Th align="right">
                  <span title="Seconds after the previous ledger closed. The target cadence is about 5 s.">
                    Close
                  </span>
                </Th>
                <Th align="right">Age</Th>
              </TR>
            </THead>
            <TBody>
              {rows.map((l, i) => (
                <LinkRow href={`/ledgers/${l.sequence}/`} key={l.sequence}>
                  <Td>
                    <Link
                      href={`/ledgers/${l.sequence}/`}
                      className="text-brand-600 font-mono tabular-nums hover:underline"
                    >
                      #{(l.sequence ?? 0).toLocaleString('en-US')}
                    </Link>
                  </Td>
                  <Td align="right">
                    {(l.tx_count ?? 0).toLocaleString('en-US')}
                  </Td>
                  <Td align="right">
                    {(l.op_count ?? 0).toLocaleString('en-US')}
                  </Td>
                  <Td align="right">
                    {(l.soroban_event_count ?? 0).toLocaleString('en-US')}
                  </Td>
                  <Td
                    align="right"
                    className={
                      (gaps[i] ?? 0) > 7
                        ? 'text-warn-700 font-mono tabular-nums'
                        : 'text-ink-muted font-mono tabular-nums'
                    }
                  >
                    {gaps[i] == null ? '—' : `${gaps[i]}s`}
                  </Td>
                  <Td align="right" className="text-ink-muted">
                    {relativeAge(l.close_time)}
                  </Td>
                </LinkRow>
              ))}
            </TBody>
          </Table>
        </TableWrap>
      )}
      <div className="px-4 pt-3 text-xs">
        <Link href="/ledgers" className="text-brand-600 hover:underline">
          All ledgers
        </Link>
      </div>
    </Panel>
  );
}

// TopMarkets — top Stellar on-chain pools by trailing-24h USD volume.
// Sourced from /v1/pools (DEX-subclass only, server-side scoped), NOT
// /v1/markets — the latter aggregates across off-chain CEX reference
// feeds (BTC/USDT etc.) that aren't Stellar markets at all.
const POOL_CSV_COLUMNS = [
  'source',
  'base',
  'quote',
  'volume_24h_usd',
  'volume_lower_bound',
  'trade_count_24h',
  'last_price',
  'last_trade_at',
] as const;

function TopMarkets() {
  const { data, isLoading, isError } = usePools(8, 'volume_24h_usd_desc');
  const rows = (data?.pools ?? []).slice(0, 8);
  return (
    <Panel
      headingLevel={2}
      title="Top Stellar markets"
      hint="On-chain DEX pools by trailing-24h volume — SDEX + Soroban DEXes only."
      source={asExample('/v1/pools', {
        limit: 8,
        order_by: 'volume_24h_usd_desc',
      })}
      download={{ name: 'top-markets', columns: POOL_CSV_COLUMNS, rows }}
      bodyClassName="-mx-4 -mb-4"
    >
      <FreshnessMarker flags={data?.flags} className="mx-4 mb-3 block" />
      {isLoading && (
        <div className="px-4 pb-4">
          <Skeleton className="h-40 w-full" />
        </div>
      )}
      {isError && (
        <p className="text-ink-muted px-4 pb-4 text-sm">
          Markets are unavailable right now.
        </p>
      )}
      {!isLoading && !isError && rows.length === 0 && (
        <div className="px-4 pb-4">
          <EmptyState title="No Stellar markets returned." />
        </div>
      )}
      {rows.length > 0 && (
        <TableWrap className="rounded-none border-0">
          <Table>
            <THead>
              <TR className="hover:bg-transparent">
                <Th>Pair</Th>
                <Th>Venue</Th>
                <Th align="right">24h volume</Th>
              </TR>
            </THead>
            <TBody>
              {rows.map((m) => {
                const slug = `${m.base}~${m.quote}`;
                return (
                  <LinkRow
                    href={`/markets/${encodeURIComponent(slug)}`}
                    key={`${m.source}:${slug}`}
                  >
                    <Td>
                      <Link
                        href={`/markets/${encodeURIComponent(slug)}`}
                        className="text-ink hover:text-brand-600 font-medium"
                      >
                        {shortAssetText(m.base)}
                        <span className="text-ink-faint mx-1">/</span>
                        {shortAssetText(m.quote)}
                      </Link>
                    </Td>
                    <Td>
                      <Link
                        href={hrefFor.dex(m.source)}
                        className="text-ink-muted hover:text-brand-600"
                      >
                        {m.source}
                      </Link>
                    </Td>
                    <Td align="right" className="font-mono">
                      {m.volume_24h_usd
                        ? `$${formatCompactUnits(m.volume_24h_usd)}`
                        : '—'}
                    </Td>
                  </LinkRow>
                );
              })}
            </TBody>
          </Table>
        </TableWrap>
      )}
      <div className="px-4 pt-3 text-xs">
        <Link href="/dexes" className="text-brand-600 hover:underline">
          All DEX pools
        </Link>
      </div>
    </Panel>
  );
}

// ActiveSources — Stellar on-chain sources ranked by trailing-24h USD
// volume. Off-chain reference feeds (CEX / FX / aggregators) are
// excluded — they dominate raw volume but aren't Stellar activity;
// see /exchanges for those.
function ActiveSources() {
  const { data, isLoading, isError } = useSources(undefined, true);
  const rows = [...(data ?? [])]
    .filter(isOnChainSource)
    .sort((a, b) => compareDecimalDesc(a.volume_24h_usd, b.volume_24h_usd))
    .slice(0, 8);
  return (
    <Panel
      headingLevel={2}
      title="Most active Stellar sources"
      hint="On-chain venues only — CEX / aggregator / FX feeds live on /exchanges."
      source={asExample('/v1/sources', { include: 'stats' })}
      bodyClassName="-mx-4 -mb-4"
    >
      {isLoading && (
        <div className="px-4 pb-4">
          <Skeleton className="h-40 w-full" />
        </div>
      )}
      {isError && (
        <p className="text-ink-muted px-4 pb-4 text-sm">
          Sources are unavailable right now.
        </p>
      )}
      {!isLoading && !isError && rows.length === 0 && (
        <div className="px-4 pb-4">
          <EmptyState title="No sources reporting volume." />
        </div>
      )}
      {rows.length > 0 && (
        <TableWrap className="rounded-none border-0">
          <Table>
            <THead>
              <TR className="hover:bg-transparent">
                <Th>Source</Th>
                <Th>Class</Th>
                <Th align="right">24h volume</Th>
              </TR>
            </THead>
            <TBody>
              {rows.map((src) => (
                <LinkRow
                  href={`/sources/${encodeURIComponent(src.name)}`}
                  key={src.name}
                >
                  <Td>
                    <Link
                      href={`/sources/${encodeURIComponent(src.name)}`}
                      className="text-ink hover:text-brand-600 font-medium"
                    >
                      {src.name}
                    </Link>
                  </Td>
                  <Td className="text-ink-muted">{src.class}</Td>
                  <Td align="right" className="font-mono">
                    {src.volume_24h_usd
                      ? `$${formatCompactUnits(src.volume_24h_usd)}`
                      : '—'}
                  </Td>
                </LinkRow>
              ))}
            </TBody>
          </Table>
        </TableWrap>
      )}
      <div className="px-4 pt-3 text-xs">
        <Link href="/sources" className="text-brand-600 hover:underline">
          All sources
        </Link>
      </div>
    </Panel>
  );
}

// NetworkComposition — trailing-24h on-chain USD volume split by
// Stellar venue (sdex / aquarius / phoenix / soroswap / comet).
// Off-chain feeds are excluded (this is the Stellar page); with CEX
// gone the old venue-TYPE split collapses to a single "On-chain DEX"
// slice, so we break down by venue NAME instead — the useful cut.
// Derived from the same /v1/sources?include=stats the directory uses.
function NetworkComposition() {
  const { data, isLoading, isError } = useSources(undefined, true);
  // `?include=stats` soft-fails server-side ("serve the registry without
  // stats") and volume_24h_usd is omitempty — on that degrade every row
  // arrives without it. Distinguish "stats join absent" from a genuine
  // zero-volume day so we never claim "no on-chain volume" off missing
  // data.
  const statsAvailable = (data ?? []).some((s) => s.volume_24h_usd != null);
  const onChain = (data ?? []).filter(isOnChainSource);
  // Zero and unpriced rows drop out of the slices but still count towards the total's lower-bound flag.
  const { total: summed, lowerBound } = sumUsdVolumes(onChain);
  const total = summed ?? '0';
  const slices = onChain
    .map((s) => ({
      label: s.name,
      value: Number(s.volume_24h_usd ?? 0),
      decimal: s.volume_24h_usd,
    }))
    .filter((x) => Number.isFinite(x.value) && x.value > 0)
    .sort((a, b) => compareDecimalDesc(a.decimal, b.decimal));

  return (
    <Panel
      headingLevel={2}
      title="Volume by Stellar venue — 24h"
      hint="Share of trailing-24h on-chain USD volume across Stellar DEX venues."
      source={asExample('/v1/sources', { include: 'stats' })}
    >
      {isLoading && <Skeleton className="h-40 w-full" />}
      {isError && (
        <p className="text-ink-muted text-sm">
          Composition is unavailable right now.
        </p>
      )}
      {!isLoading && !isError && !statsAvailable && (
        <p className="text-ink-muted text-sm">
          Volume stats unavailable — refreshing.
        </p>
      )}
      {!isLoading && !isError && statsAvailable && slices.length === 0 && (
        <EmptyState title="No on-chain volume in the last 24h." />
      )}
      {slices.length > 0 && (
        <DonutChart
          data={slices}
          centerLabel={`${lowerBound ? '≥ ' : ''}$${formatCompactUnits(total)}`}
          centerSub={lowerBound ? '24h vol, lower bound' : '24h vol'}
          formatValue={(n) => `$${formatCompact(n)}`}
        />
      )}
    </Panel>
  );
}

// DigDeeper — a navigation grid into the analytical surfaces that
// hang off the network: the explorer entities + the price-quality
// feeds. Makes the cross-page structure discoverable rather than
// buried in the header nav.
const DEEPER: { href: string; title: string; blurb: string }[] = [
  {
    href: '/operations',
    title: 'Operations',
    blurb: 'Every decoded op, newest first',
  },
  {
    href: '/transactions',
    title: 'Transactions',
    blurb: 'Recent transactions across the chain',
  },
  {
    href: '/ledgers',
    title: 'Ledgers',
    blurb: 'The full ledger chain to genesis',
  },
  {
    href: '/accounts',
    title: 'Accounts',
    blurb: 'Account directory + activity',
  },
  {
    href: '/contracts',
    title: 'Contracts',
    blurb: 'Soroban contracts + their events',
  },
  {
    href: '/protocols',
    title: 'Protocols',
    blurb: 'Per-protocol verified coverage',
  },
  { href: '/dexes', title: 'DEXes', blurb: 'On-chain pools + AMMs' },
  {
    href: '/lending',
    title: 'Lending',
    blurb: 'Blend pools — TVL, utilization, APY',
  },
  {
    href: '/oracles',
    title: 'Oracles',
    blurb: 'Reflector / Band / Redstone feeds',
  },
  { href: '/mev', title: 'MEV', blurb: 'Detected arbitrage cycles' },
  {
    href: '/anomalies',
    title: 'Anomalies',
    blurb: 'Price-freeze + outlier events',
  },
  {
    href: '/divergences',
    title: 'Divergences',
    blurb: 'Cross-checks vs reference venues',
  },
];

function DigDeeper() {
  // Half these cards (MEV / Anomalies / Divergences / Lending /
  // Oracles) are aggregator outputs with no data on a lean test net. The
  // rail already hid their /insights hub there — this grid still offered
  // them, which is exactly the "gating lives in the component" failure
  // the shared route table exists to end.
  const cards = availableRoutes(DEEPER);
  return (
    <Panel
      headingLevel={2}
      title="Dig deeper"
      bodyClassName="grid grid-cols-2 gap-2 sm:grid-cols-3 lg:grid-cols-4"
    >
      {cards.map((d) => (
        <Link
          key={d.href}
          href={d.href}
          className="group rounded-card border-line bg-surface hover:border-brand-500 hover:bg-surface-muted border p-3 transition-colors"
        >
          <div className="text-ink group-hover:text-brand-600 text-sm font-medium">
            {d.title}
          </div>
          <div className="text-ink-muted mt-0.5 text-xs">{d.blurb}</div>
        </Link>
      ))}
    </Panel>
  );
}

// xlmCompact renders a stroop integer string as a compact XLM figure
// (e.g. "50.5B"), exact from the string (ADR-0003).
function xlmCompact(stroops: string): string {
  if (!/^-?\d+$/.test(stroops.trim())) return stroopsToXlm(stroops);
  return formatCompactUnits(stroops, 7);
}
