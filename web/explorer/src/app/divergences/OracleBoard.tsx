'use client';

import { useQuery } from '@tanstack/react-query';

import { Panel } from '@/components/reveal';
import { Badge, TBody, TR, Table, Td, Th, THead } from '@/components/ui';
import { AssetText } from '@/components/AssetLink';
import { apiGet, asExample } from '@/api/client';
import type { paths } from '@/api/types';
import { formatDurationShort, formatPriceSmall } from '@/lib/format';

type BoardResp =
  paths['/oracle/board']['get']['responses'][200]['content']['application/json']['data'];
export type BoardEntry = BoardResp['entries'][number];
type BoardReading = BoardEntry['readings'][number];

const OUR_STATUS: Record<
  string,
  { label: string; tone: 'ok' | 'warn' | 'neutral' } | undefined
> = {
  declared_peg: { label: 'Peg', tone: 'neutral' },
  thin_withheld: { label: 'Thin', tone: 'warn' },
  withheld: { label: 'Withheld', tone: 'warn' },
  no_market_price: { label: 'No price', tone: 'neutral' },
  unavailable: { label: 'Unavailable', tone: 'warn' },
  unmapped: { label: 'Unmapped', tone: 'neutral' },
};

const NOT_INDEPENDENT: Record<string, string> = {
  our_input: 'one of our own price inputs',
  consumer_copy: "a consumer contract's copy of another feed",
  same_book: 'reads the same on-chain book our price does',
};

// fmtBps shows the served decimal string as is, only adding a sign: a number round trip would re-round it.
export function fmtBps(s: string | null | undefined): string {
  if (s == null) return '—';
  const signed = s.startsWith('-') || /^[0.]+$/.test(s) ? s : `+${s}`;
  return `${signed} bps`;
}

type BoardEnvelope = {
  data: BoardResp;
  as_of?: string;
  flags?: { stale?: boolean };
};

export function staleNote(env: BoardEnvelope | undefined): string | null {
  if (!env?.flags?.stale || !env.as_of) return null;
  const d = new Date(env.as_of);
  if (Number.isNaN(d.getTime())) return null;
  return `Data from ${d.toISOString().slice(11, 16)} UTC; refreshing.`;
}

export function OracleBoard() {
  const q = useQuery<BoardEnvelope>({
    queryKey: ['/v1/oracle/board'],
    queryFn: () => apiGet<BoardEnvelope>('/v1/oracle/board'),
    staleTime: 60_000,
    refetchInterval: 60_000,
  });
  const entries = q.data?.data.entries ?? [];
  const stale = staleNote(q.data);
  return (
    <Panel
      headingLevel={2}
      title="Every oracle price"
      hint="Each market any oracle published in the last 7 days, most oracles first: our price, then each oracle's price and its gap from ours."
      source={asExample('/v1/oracle/board', {})}
      bodyClassName="-mx-4 -mb-4"
    >
      <p className="text-ink-muted px-4 pb-3 text-xs">
        Gap = (ours − oracle) / oracle, in basis points, the same sign as the
        alert feed below: positive means our price is higher. No gap is shown
        when either side is missing or not comparable. Peg: a declared 1.00, not
        a market price. Thin or Stale: our price is withheld or old. Unmapped:
        an oracle symbol we cannot identify. Not independent: excluded from the
        widest gap. Alerted: watched by the divergence alerts below.
      </p>
      {stale && (
        <p className="text-warn-700 px-4 pb-3 text-xs" role="status">
          {stale}
        </p>
      )}
      {q.isLoading && (
        <p className="text-ink-muted px-4 pb-4 text-sm">Loading…</p>
      )}
      {q.isError && (
        <p className="text-ink-muted px-4 pb-4 text-sm">
          The oracle board is unavailable right now.
        </p>
      )}
      {q.data && entries.length === 0 && (
        <p className="text-ink-muted px-4 pb-4 text-sm">
          No oracle published a price in the last 7 days.
        </p>
      )}
      {entries.length > 0 && <OracleBoardTable entries={entries} />}
    </Panel>
  );
}

export function OracleBoardTable({ entries }: { entries: BoardEntry[] }) {
  return (
    <div className="overflow-x-auto">
      <Table>
        <THead>
          <tr>
            <Th>Market</Th>
            <Th align="right">Our price</Th>
            <Th>Oracle</Th>
            <Th align="right">Oracle price</Th>
            <Th align="right">Gap</Th>
            <Th className="hidden lg:table-cell">Age</Th>
          </tr>
        </THead>
        {entries.map((e) => (
          <EntryRows
            key={`${e.asset_id}:${e.quote_id}:${e.market ?? ''}`}
            entry={e}
          />
        ))}
      </Table>
    </div>
  );
}

function EntryRows({ entry }: { entry: BoardEntry }) {
  const span = Math.max(entry.readings.length, 1);
  const our = entry.our_price;
  const chip = OUR_STATUS[our.status];
  return (
    <TBody className="border-line border-b last:border-0">
      {entry.readings.map((r, i) => (
        <TR key={`${r.source}:${r.asset_id}:${entry.quote_id}:${i}`}>
          {i === 0 && (
            <>
              <Td rowSpan={span} className="align-top">
                <div className="text-ink font-medium">
                  {entry.name ?? <AssetText canonical={entry.asset_id} />}
                </div>
                <div className="text-ink-muted font-mono text-xs">
                  <AssetText canonical={entry.asset_id} />
                  <span className="text-ink-faint">/</span>
                  <AssetText canonical={entry.quote_id} />
                </div>
                <div className="mt-1 flex flex-wrap gap-1">
                  <Badge tone="neutral">
                    {entry.source_count} oracle
                    {entry.source_count === 1 ? '' : 's'}
                  </Badge>
                  {entry.market && (
                    <Badge tone="neutral">Market {entry.market}</Badge>
                  )}
                  {entry.divergence_monitored && (
                    <Badge tone="ok">Alerted</Badge>
                  )}
                </div>
              </Td>
              <Td rowSpan={span} align="right" className="align-top font-mono">
                {our.price != null ? formatPriceSmall(our.price) : '—'}
                <div className="mt-1 flex justify-end gap-1">
                  {chip && <Badge tone={chip.tone}>{chip.label}</Badge>}
                  {our.stale && <Badge tone="warn">Stale</Badge>}
                </div>
                {our.price_tier === 'stellar_issuance' &&
                  our.issuance_asset_id && (
                    <div className="text-ink-muted mt-1 text-xs">
                      <Badge tone="neutral">On Stellar</Badge>{' '}
                      <AssetText canonical={our.issuance_asset_id} />
                    </div>
                  )}
              </Td>
            </>
          )}
          <ReadingCells r={r} />
        </TR>
      ))}
    </TBody>
  );
}

function ReadingCells({ r }: { r: BoardReading }) {
  const why = r.not_independent_reason
    ? NOT_INDEPENDENT[r.not_independent_reason]
    : undefined;
  return (
    <>
      <Td>
        {r.source}
        {!r.independent && (
          <span className="ml-1" title={why}>
            <Badge tone="neutral">Not independent</Badge>
          </span>
        )}
        {r.stale && (
          <span className="ml-1">
            <Badge tone="warn">Stale</Badge>
          </span>
        )}
      </Td>
      <Td align="right" className="font-mono">
        {formatPriceSmall(r.price)}
      </Td>
      <Td
        align="right"
        className="font-mono"
        title={r.reason ? `No gap: ${r.reason.replace(/_/g, ' ')}` : undefined}
      >
        {fmtBps(r.divergence_bps)}
      </Td>
      <Td className="text-ink-muted hidden lg:table-cell">
        {formatDurationShort(r.age_seconds)}
      </Td>
    </>
  );
}
