'use client';

import { useState } from 'react';

import { Panel } from '@/components/reveal';
import { Button, TBody, TR, Table, Td, Th, THead } from '@/components/ui';
import { AssetLink } from '@/components/AssetLink';
import { DonutChart } from '@/components/charts/DonutChart';
import { HBarList, InlineMeter, PairedBars } from '@/components/charts/Bars';
import { asExample } from '@/api/client';
import { FreshnessMarker } from '@/components/primitives';
import {
  baseUnitsDecimal,
  multiplyDecimalStrings,
  decimalOrNull,
  compareDecimalStrings,
  formatCompactUnits,
  formatReadable,
  formatUsdWhole,
  sumDecimalStrings,
} from '@/lib/format';
import { scaledUnits } from '../../explorer-shared';
import { fixedPct, isUnlimitedCap, supplyCapText } from '../poolConfig';
import { ReserveDetail } from './ReserveDetail';
import { usePoolReserves } from './usePoolReserves';
import { useAssetText } from '../lendingUsd';

const usdFmt = new Intl.NumberFormat('en-US', {
  style: 'currency',
  currency: 'USD',
  maximumFractionDigits: 0,
});

function tokenAmount(base: string, decimals: number | null): string {
  // No established exponent: show the exact base units, never a guessed scale.
  if (decimals == null) return `${base} base units`;
  // Reserve amounts are exact i128 base-unit strings (ADR-0003); scale
  // via the string-split path, never Number() on the raw integer, which
  // loses precision above 2^53.
  const n = scaledUnits(base, decimals);
  if (!Number.isFinite(n)) return base;
  return new Intl.NumberFormat('en-US', {
    notation: 'compact',
    maximumFractionDigits: 2,
  }).format(n);
}

const negate = (d: string) => (d.startsWith('-') ? d.slice(1) : `-${d}`);

/**
 * reserveAvailable — supplied minus borrowed, exact over the decimal
 * strings: in USD when both sides are priced, else in base units.
 */
export function reserveAvailable(rv: {
  supplied: string;
  borrowed: string;
  supplied_usd?: string | null;
  borrowed_usd?: string | null;
}): { usd: string | null; units: string | null } {
  const usd =
    rv.supplied_usd != null && rv.borrowed_usd != null
      ? sumDecimalStrings([rv.supplied_usd, negate(rv.borrowed_usd)])
      : null;
  return {
    usd,
    units: sumDecimalStrings([rv.supplied, negate(rv.borrowed)]),
  };
}

function pct(f: number | null): string {
  return f == null ? '—' : `${(f * 100).toFixed(2)}%`;
}

/** Marks a USD figure derived from a stale price: shown on the row, left out of the pool TVL. */
function StalePriceMark({ stale }: { stale: boolean | undefined }) {
  if (!stale) return null;
  return (
    <span
      className="text-warn-500 ml-1 text-xs"
      title="Valued at a stale price; left out of the pool TVL"
    >
      stale price
    </span>
  );
}

/** Marks a figure served from archived contract storage: its last write, still counted in `countedIn`. */
export function ArchivedMark({
  archived,
  ledger,
  countedIn = 'the pool TVL',
}: {
  archived: boolean | undefined;
  ledger: number | undefined;
  countedIn?: string;
}) {
  if (!archived) return null;
  return (
    <span
      className="text-ink-muted ml-1 text-xs"
      title={`Storage archived on-chain: its last write${ledger ? ` (ledger ${ledger})` : ''}, which cannot change until restored. Counted in ${countedIn}.`}
    >
      archived
    </span>
  );
}

function AvailableCell({
  rv,
}: {
  rv: Parameters<typeof reserveAvailable>[0] & {
    decimals: number | null;
    price_stale?: boolean;
  };
}) {
  const a = reserveAvailable(rv);
  const tokens = a.units == null ? '—' : tokenAmount(a.units, rv.decimals);
  return (
    <Td
      align="right"
      className="hidden font-mono tabular-nums sm:table-cell"
      title={a.usd != null ? `${tokens} tokens` : undefined}
    >
      {a.usd != null ? (
        <>
          {formatUsdWhole(a.usd)}
          <StalePriceMark stale={rv.price_stale} />
        </>
      ) : (
        tokens
      )}
    </Td>
  );
}

function SupplyCapUsd({
  cap,
  decimals,
  price,
  stale,
}: {
  cap: string | null | undefined;
  decimals: number | null | undefined;
  price: string | null | undefined;
  stale?: boolean;
}) {
  if (isUnlimitedCap(cap)) return null;
  const whole = baseUnitsDecimal(cap, decimals);
  const usd =
    whole != null && price != null
      ? multiplyDecimalStrings(whole, price)
      : null;
  const shown = formatReadable(usd, true);
  return shown == null ? null : (
    <span className="text-ink-muted block text-xs" title={usd ?? undefined}>
      {shown}
      <StalePriceMark stale={stale} />
    </span>
  );
}

export function PoolReserves({ pool }: { pool: string }) {
  const q = usePoolReserves(pool);
  const [open, setOpen] = useState<string | null>(null);
  const assetText = useAssetText();
  const configDecimals = q.data?.config_decimals;

  const reserves = q.data?.reserves ?? [];
  const openRow = reserves.find((rv) => rv.asset === open);
  const priced = reserves
    .filter(
      (rv) =>
        rv.supplied_usd != null &&
        compareDecimalStrings(rv.supplied_usd, '0') === 1,
    )
    .sort(
      (a, b) =>
        compareDecimalStrings(b.supplied_usd ?? '0', a.supplied_usd ?? '0') ??
        0,
    );
  // A stale-priced reserve keeps its estimate on its row; the total leaves it out.
  const inTotal = priced.filter((rv) => !rv.price_stale);
  // The served tvl_usd is this same Σ supplied_usd; the exact client sum
  // only stands in when the pool response omits it.
  const totalUsd =
    q.data?.tvl_usd ?? sumDecimalStrings(inTotal.map((rv) => rv.supplied_usd));
  // Either signal makes the total partial: the served flag, or a reserve the
  // client-side fallback sum could not include.
  const unpriced = reserves.filter((rv) => rv.supplied_usd == null);
  const stalePriced = reserves.filter(
    (rv) => rv.supplied_usd != null && rv.price_stale,
  );
  const omitted = q.data?.omitted_reserves ?? [];
  const lowerBound =
    q.data?.lower_bound === true ||
    unpriced.length > 0 ||
    stalePriced.length > 0;
  const left = [
    ...unpriced.map((rv) => `${assetText(rv.asset)} (unpriced)`),
    ...stalePriced.map((rv) => `${assetText(rv.asset)} (stale price)`),
    ...omitted.map((a) => `${assetText(a)} (no decoded state)`),
  ];
  const excluded = left.length > 0 ? left.join(', ') : 'some reserves';

  return (
    <Panel
      headingLevel={2}
      title="Reserve composition"
      hint="Real current-state TVL / utilisation / supply+borrow APR, decoded from the pool contract's Soroban storage."
      source={asExample(`/v1/lending/pools/${pool}/reserves`, {})}
      bodyClassName="space-y-3"
    >
      <FreshnessMarker flags={q.data?.flags} className="block" />
      {q.data?.tvl_usd && (
        <div className="text-ink-body text-sm">
          Pool TVL:{' '}
          <span className="text-ink font-mono" title={q.data.tvl_usd}>
            {lowerBound && (
              <span className="text-ink-muted" aria-hidden>
                ≥{' '}
              </span>
            )}
            {formatReadable(q.data.tvl_usd, true) ?? '—'}
          </span>{' '}
          <span className="text-ink-muted">
            {lowerBound ? (
              <>
                (<strong>at least</strong> this — Σ supplied across priced
                reserves; excludes {excluded})
              </>
            ) : (
              '(Σ supplied across priced reserves)'
            )}
          </span>
        </div>
      )}
      {q.data && !q.data.tvl_usd && lowerBound && (
        <div className="text-ink-body text-sm">
          Pool TVL: <span className="text-ink-faint">unavailable</span>{' '}
          <span className="text-ink-muted">(excludes {excluded})</span>
        </div>
      )}
      {inTotal.length > 0 &&
        totalUsd != null &&
        compareDecimalStrings(totalUsd, '0') === 1 && (
          <DonutChart
            data={inTotal.map((rv) => ({
              id: rv.asset,
              label: assetText(rv.asset),
              value: Number(rv.supplied_usd),
              decimal: rv.supplied_usd,
            }))}
            centerLabel={`${lowerBound ? '≥ ' : ''}$${formatCompactUnits(totalUsd)}`}
            centerSub="TVL"
            formatValue={(n) => usdFmt.format(n)}
          />
        )}
      {priced.length > 0 && (
        <div className="space-y-6 py-2">
          <div className="space-y-1.5">
            <h3 className="text-ink text-sm font-medium">
              Supplied vs borrowed — USD, priced reserves
            </h3>
            <PairedBars
              ariaLabel={`Supplied vs borrowed per priced reserve: ${priced
                .map(
                  (rv) =>
                    `${assetText(rv.asset)} $${formatCompactUnits(rv.supplied_usd)} supplied, ${rv.borrowed_usd != null ? `$${formatCompactUnits(rv.borrowed_usd)}` : 'unpriced'} borrowed`,
                )
                .join('; ')}`}
              aLabel="Supplied"
              bLabel="Borrowed"
              rows={priced.map((rv) => ({
                id: rv.asset,
                label: assetText(rv.asset),
                a: Number(rv.supplied_usd),
                b: decimalOrNull(rv.borrowed_usd),
                aDisplay: `$${formatCompactUnits(rv.supplied_usd)}`,
                bDisplay:
                  rv.borrowed_usd != null
                    ? `$${formatCompactUnits(rv.borrowed_usd)}`
                    : '—',
                title: rv.asset,
              }))}
            />
          </div>

          <div className="space-y-1.5">
            <h3 className="text-ink text-sm font-medium">
              Utilization — borrowed / supplied, fixed 0–100% scale
            </h3>
            <HBarList
              ariaLabel={`Utilization per reserve: ${reserves
                .map(
                  (rv) =>
                    `${assetText(rv.asset)} ${rv.utilization_pct.toFixed(1)}%`,
                )
                .join(', ')}`}
              max={100}
              items={reserves.map((rv) => ({
                id: rv.asset,
                label: assetText(rv.asset),
                value: Math.max(0, Math.min(100, rv.utilization_pct)),
                display: `${rv.utilization_pct.toFixed(1)}%`,
                color:
                  rv.utilization_pct >= 90
                    ? 'var(--color-warn-500)'
                    : 'var(--color-brand-500)',
                annotation: rv.utilization_pct >= 90 ? 'near cap' : undefined,
                title: rv.asset,
              }))}
            />
          </div>

          {reserves.some(
            (rv) => rv.supply_apr != null || rv.borrow_apr != null,
          ) && (
            <div className="space-y-1.5">
              <h3 className="text-ink text-sm font-medium">
                Interest rates — supply vs borrow APR
              </h3>
              <PairedBars
                ariaLabel={`APR per reserve: ${reserves
                  .filter(
                    (rv) => rv.supply_apr != null || rv.borrow_apr != null,
                  )
                  .map(
                    (rv) =>
                      `${assetText(rv.asset)} supply ${pct(rv.supply_apr)}, borrow ${pct(rv.borrow_apr)}`,
                  )
                  .join('; ')}`}
                aLabel="Supply APR"
                bLabel="Borrow APR"
                formatValue={(n) => `${(n * 100).toFixed(2)}%`}
                rows={reserves
                  .filter(
                    (rv) => rv.supply_apr != null || rv.borrow_apr != null,
                  )
                  .map((rv) => ({
                    id: rv.asset,
                    label: assetText(rv.asset),
                    a: rv.supply_apr ?? null,
                    b: rv.borrow_apr ?? null,
                    aDisplay: pct(rv.supply_apr),
                    bDisplay: pct(rv.borrow_apr),
                    title: rv.asset,
                  }))}
              />
            </div>
          )}
        </div>
      )}

      {q.isLoading && (
        <p className="text-ink-muted text-sm">Loading reserve state…</p>
      )}
      {q.isError && (
        <p className="text-ink-muted text-sm">
          Reserve state is unavailable right now (the contract-storage capture
          is still filling, or this isn&apos;t a reserve-bearing pool).
          <Button
            variant="secondary"
            size="sm"
            className="ml-3"
            onClick={() => void q.refetch()}
          >
            Retry
          </Button>
        </p>
      )}
      {q.data && reserves.length === 0 && !q.isLoading && (
        <p className="text-ink-muted text-sm">
          No reserve state captured for this pool yet — the lake&apos;s
          contract-storage window hasn&apos;t recorded its reserves.
        </p>
      )}
      {reserves.length > 0 && (
        <div className="relative overflow-x-auto">
          {/* relative: clips the detail row's absolutely-placed chart canvases, which otherwise widen the page */}
          <Table>
            <THead>
              <tr>
                <Th>Asset</Th>
                <Th align="right">Supplied</Th>
                <Th align="right" className="hidden sm:table-cell">
                  Borrowed
                </Th>
                <Th align="right" className="hidden sm:table-cell">
                  Available
                </Th>
                <Th align="right">Util</Th>
                <Th align="right" className="hidden sm:table-cell">
                  Supply APR
                </Th>
                <Th align="right" className="hidden sm:table-cell">
                  Borrow APR
                </Th>
                {/* In the reserve detail too; shown inline only where the table fits. */}
                <Th align="right" className="hidden 2xl:table-cell">
                  Collateral factor
                </Th>
                <Th align="right" className="hidden 2xl:table-cell">
                  Liability factor
                </Th>
                <Th align="right" className="hidden md:table-cell">
                  Price
                </Th>
                <Th align="right" className="hidden lg:table-cell">
                  Supply cap
                </Th>
                <Th align="right">
                  <span className="sr-only">Details</span>
                </Th>
              </tr>
            </THead>
            <TBody>
              {reserves.flatMap((rv) => [
                <TR key={rv.asset}>
                  <Td className="whitespace-nowrap" title={rv.asset}>
                    <AssetLink canonical={rv.asset} />
                    <ArchivedMark
                      archived={rv.archived}
                      ledger={rv.last_write_ledger}
                    />
                  </Td>
                  <Td align="right" className="font-mono tabular-nums">
                    {rv.supplied_usd ? (
                      <span
                        title={`${tokenAmount(rv.supplied, rv.decimals)} tokens`}
                      >
                        {formatUsdWhole(rv.supplied_usd)}
                        <StalePriceMark stale={rv.price_stale} />
                      </span>
                    ) : (
                      tokenAmount(rv.supplied, rv.decimals)
                    )}
                  </Td>
                  <Td
                    align="right"
                    className="hidden font-mono tabular-nums sm:table-cell"
                  >
                    {rv.borrowed_usd ? (
                      <>
                        {formatUsdWhole(rv.borrowed_usd)}
                        <StalePriceMark stale={rv.price_stale} />
                      </>
                    ) : (
                      tokenAmount(rv.borrowed, rv.decimals)
                    )}
                  </Td>
                  <AvailableCell rv={rv} />
                  <Td
                    align="right"
                    className="font-mono whitespace-nowrap tabular-nums"
                  >
                    <InlineMeter
                      frac={rv.utilization_pct / 100}
                      label={`${assetText(rv.asset)} utilisation: borrowed over supplied`}
                      className="mr-2 hidden sm:inline-block"
                    />
                    {rv.utilization_pct.toFixed(1)}%
                  </Td>
                  <Td
                    align="right"
                    className="hidden font-mono tabular-nums sm:table-cell"
                  >
                    {pct(rv.supply_apr)}
                  </Td>
                  <Td
                    align="right"
                    className="hidden font-mono tabular-nums sm:table-cell"
                  >
                    {pct(rv.borrow_apr)}
                  </Td>
                  <Td
                    align="right"
                    className="hidden font-mono tabular-nums 2xl:table-cell"
                    title={rv.config?.collateral_factor}
                  >
                    {fixedPct(rv.config?.collateral_factor, configDecimals)}
                  </Td>
                  <Td
                    align="right"
                    className="hidden font-mono tabular-nums 2xl:table-cell"
                    title={rv.config?.liability_factor}
                  >
                    {fixedPct(rv.config?.liability_factor, configDecimals)}
                  </Td>
                  <Td
                    align="right"
                    className="hidden font-mono tabular-nums md:table-cell"
                    title={rv.price_usd ?? undefined}
                  >
                    {formatReadable(rv.price_usd, true) ?? '—'}
                    {rv.price_usd != null && rv.price_stale && (
                      <span className="text-warn-500 ml-1 text-xs">stale</span>
                    )}
                  </Td>
                  <Td
                    align="right"
                    className="hidden font-mono tabular-nums lg:table-cell"
                    title={rv.config?.supply_cap ?? undefined}
                  >
                    {supplyCapText(
                      rv.config?.supply_cap,
                      rv.decimals ?? rv.config?.decimals,
                    )}
                    <SupplyCapUsd
                      cap={rv.config?.supply_cap}
                      decimals={rv.decimals ?? rv.config?.decimals}
                      price={rv.price_usd}
                      stale={rv.price_stale}
                    />
                  </Td>
                  <Td align="right">
                    <Button
                      variant="secondary"
                      size="sm"
                      aria-expanded={open === rv.asset}
                      onClick={() =>
                        setOpen(open === rv.asset ? null : rv.asset)
                      }
                    >
                      {open === rv.asset ? 'Hide' : 'Details'}
                    </Button>
                  </Td>
                </TR>,
              ])}
            </TBody>
          </Table>
        </div>
      )}
      {/* Outside the scrolling table, so the detail and its charts take the
          card's width rather than the table's. */}
      {openRow && (
        <section
          aria-label={`${assetText(openRow.asset)} reserve detail`}
          className="border-line space-y-3 border-t pt-4"
        >
          <div className="flex items-center justify-between gap-3">
            <h3 className="text-ink text-sm font-medium">
              {assetText(openRow.asset)} reserve
            </h3>
            <Button variant="secondary" size="sm" onClick={() => setOpen(null)}>
              Close
            </Button>
          </div>
          <ReserveDetail
            pool={pool}
            reserve={openRow}
            configDecimals={configDecimals}
          />
        </section>
      )}
      <p className="text-ink-muted text-xs">
        Exact current state from on-chain b_rate/d_rate. APR shows{' '}
        <span className="font-mono">—</span> when the rate config is outside the
        captured storage window.
      </p>
    </Panel>
  );
}
