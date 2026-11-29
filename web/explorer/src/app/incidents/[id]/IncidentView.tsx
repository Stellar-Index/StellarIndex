import Link from 'next/link';

import { ExternalRef } from '@/components/ExternalRef';
import { Panel } from '@/components/reveal';
import {
  Badge,
  PageHeader,
  StatCell,
  StatGrid,
  Table,
  TableWrap,
  TBody,
  Td,
  Th,
  THead,
  TR,
} from '@/components/ui';
import { SECTION_HEADING_CLASS } from '@/components/ui/Page';
import { asExample } from '@/api/client';
import { cn } from '@/lib/cn';
import {
  formatDecimalAmount,
  formatReadable,
  truncateMiddle,
} from '@/lib/format';
import { hrefFor } from '@/lib/hrefFor';
import {
  incidentDate,
  type IncidentFigure,
  type ProtocolIncident,
} from '@/lib/protocolIncidents';
import { protocolMeta } from '@/app/protocols/registry';

type Affected = ProtocolIncident['affected'][number];

const CLASS_LABEL: Record<ProtocolIncident['class'], string> = {
  oracle_price_manipulation: 'Oracle price manipulation',
  amm_accounting_fault: 'AMM accounting fault',
};

const ROLE_LABEL: Record<Affected['role'], string> = {
  lending_pool: 'Lending pool',
  oracle_adapter: 'Oracle adapter',
  price_feed: 'Price feed',
  backstop: 'Backstop',
  backstop_token: 'Backstop token pool',
  amm_pool: 'AMM pool',
};

/** Our page for an affected contract: the lending page for pools and backstops, else the contract page. */
export function affectedHref(a: Affected): string {
  const id = encodeURIComponent(a.contract);
  return a.role === 'lending_pool' || a.role === 'backstop'
    ? `/lending/${id}/`
    : `/contracts/${id}/`;
}

function tokenName(f: IncidentFigure, affected: Affected[]): string {
  const asset = f.asset;
  if (!asset) return f.currency ?? '';
  if (asset.code) return asset.code;
  const named = affected.find((a) => a.contract === asset.contract);
  if (named) return `${named.name} LP`;
  return truncateMiddle(asset.contract ?? '', 4, 4);
}

function exact(f: IncidentFigure): string {
  return (
    formatDecimalAmount(f.amount, (f.amount.split('.')[1] ?? '').length) ??
    f.amount
  );
}

/** A proved token amount; "at least" when the figure is a lower bound. */
function TokenAmount({
  f,
  affected,
}: {
  f: IncidentFigure;
  affected: Affected[];
}) {
  return (
    <span title={`${exact(f)} ${tokenName(f, affected)}`}>
      {f.lower_bound && 'at least '}
      {formatReadable(f.amount)} {tokenName(f, affected)}
    </span>
  );
}

function EstimateLine({ f }: { f: IncidentFigure }) {
  return (
    <span className="text-ink-muted text-xs" data-testid="estimate">
      <Badge title={`Price basis: ${f.price_basis}`}>estimate</Badge> about{' '}
      {formatReadable(f.amount, true)} ({f.price_basis})
    </span>
  );
}

export function IncidentView({ incident }: { incident: ProtocolIncident }) {
  const { affected, figures } = incident;
  const byKey = new Map(figures.map((f) => [f.key, f]));
  const estimates = figures.filter((f) => f.basis === 'estimate');
  // An estimate valuing exactly one headline figure sits beside it; the rest get their own list.
  const besideHeadline = (key: string) =>
    estimates.filter((e) => e.values?.length === 1 && e.values[0] === key);
  const headlines = figures.filter((f) => f.headline);
  const standalone = estimates.filter(
    (e) => !(e.values?.length === 1 && byKey.get(e.values[0])?.headline),
  );
  const proved = figures.filter((f) => f.basis === 'proved_onchain');
  const source = asExample(`/v1/protocol-incidents/${incident.id}`);

  return (
    <>
      <PageHeader
        breadcrumbs={[
          { label: 'Home', href: '/' },
          { label: 'Protocols', href: '/protocols' },
          { label: incident.title },
        ]}
        title={incident.title}
        meta={
          <span className="flex flex-wrap items-center gap-2">
            <span>{incidentDate(incident.date)}</span>
            <Badge>{CLASS_LABEL[incident.class]}</Badge>
            {incident.protocols.map((p) => (
              <Link
                key={p}
                href={hrefFor.protocol(p)}
                className="text-brand-600 text-xs hover:underline"
              >
                {protocolMeta(p)?.label ?? p}
              </Link>
            ))}
          </span>
        }
      />
      <p className="text-ink-body max-w-3xl text-sm leading-relaxed">
        {incident.mechanism}
      </p>

      <Panel
        headingLevel={2}
        title="What moved"
        hint="Token amounts reconstructed from the ledger. Dollar figures are estimates and are never added to them."
        source={source}
      >
        <StatGrid cols={headlines.length >= 3 ? 3 : 2}>
          {headlines.map((f) => (
            <StatCell key={f.key} className="space-y-1">
              <div className="text-ink-muted text-xs">{f.label}</div>
              <div className="tnum text-lg font-semibold">
                <TokenAmount f={f} affected={affected} />
              </div>
              {besideHeadline(f.key).map((e) => (
                <div key={e.key}>
                  <EstimateLine f={e} />
                </div>
              ))}
              {f.note && <div className="text-ink-muted text-xs">{f.note}</div>}
            </StatCell>
          ))}
        </StatGrid>
        {standalone.length > 0 && (
          <ul className="mt-4 space-y-2" aria-label="Estimates">
            {standalone.map((e) => (
              <li key={e.key} className="text-sm">
                <span className="text-ink-body">{e.label}: </span>
                <EstimateLine f={e} />
              </li>
            ))}
          </ul>
        )}
      </Panel>

      <Panel
        headingLevel={2}
        title="Timeline"
        hint="Ledger close times, UTC."
        source={source}
      >
        <TableWrap>
          <Table>
            <THead>
              <TR>
                <Th>Time</Th>
                <Th>Ledger</Th>
                <Th>Transaction</Th>
                <Th>What happened</Th>
              </TR>
            </THead>
            <TBody>
              {incident.timeline.map((e) => (
                <TR key={e.tx_hash}>
                  <Td className="whitespace-nowrap">
                    {e.close_time.slice(11, 19)}
                  </Td>
                  <Td>
                    <Link
                      href={`/ledgers/${e.ledger}/`}
                      className="text-brand-600 font-mono hover:underline"
                    >
                      {e.ledger.toLocaleString('en-US')}
                    </Link>
                  </Td>
                  <Td>
                    <Link
                      href={`/transactions/${e.tx_hash}/`}
                      className="text-brand-600 font-mono hover:underline"
                      title={e.tx_hash}
                    >
                      {truncateMiddle(e.tx_hash, 6, 4)}
                    </Link>
                  </Td>
                  <Td className="text-ink-body">{e.text}</Td>
                </TR>
              ))}
            </TBody>
          </Table>
        </TableWrap>
      </Panel>

      <Panel headingLevel={2} title="Every figure" source={source}>
        <TableWrap>
          <Table>
            <THead>
              <TR>
                <Th>Figure</Th>
                <Th align="right">Amount</Th>
                <Th>Basis</Th>
              </TR>
            </THead>
            <TBody>
              {[...proved, ...estimates].map((f) => (
                <TR key={f.key}>
                  <Td>
                    <div className="text-ink-body">{f.label}</div>
                    {f.lower_bound && (
                      <div className="text-ink-muted text-xs">
                        Excludes {f.excludes}.
                      </div>
                    )}
                    {f.note && !f.headline && (
                      <div className="text-ink-muted text-xs">{f.note}</div>
                    )}
                  </Td>
                  <Td align="right" className="whitespace-nowrap">
                    {f.basis === 'estimate' ? (
                      `about ${formatReadable(f.amount, true)}`
                    ) : (
                      <TokenAmount f={f} affected={affected} />
                    )}
                  </Td>
                  <Td>
                    {f.basis === 'estimate' ? (
                      <span className="text-xs">
                        <Badge>estimate</Badge> {f.price_basis}
                      </span>
                    ) : (
                      <Badge tone="ok">proved on chain</Badge>
                    )}
                  </Td>
                </TR>
              ))}
            </TBody>
          </Table>
        </TableWrap>
      </Panel>

      <Panel headingLevel={2} title="Affected contracts">
        <ul className="space-y-1">
          {affected.map((a) => (
            <li
              key={a.contract}
              className="flex flex-wrap items-baseline gap-2"
            >
              <Link
                href={affectedHref(a)}
                className="text-brand-600 hover:underline"
                title={a.contract}
              >
                {a.name}
              </Link>
              <span className="text-ink-muted text-xs">
                {ROLE_LABEL[a.role]}
              </span>
            </li>
          ))}
        </ul>
      </Panel>

      {incident.followups.length > 0 && (
        <Panel headingLevel={2} title="Afterwards">
          <ul className="space-y-1">
            {incident.followups.map((f) => (
              <li key={`${f.date}-${f.text}`} className="text-ink-body">
                <span className="text-ink-muted mr-2 whitespace-nowrap">
                  {incidentDate(f.date)}
                </span>
                {f.text}
                {f.source === 'public_statement' && f.reference && (
                  <a
                    href={`#ref-${f.reference}`}
                    className="text-ink-muted ml-1 text-xs"
                  >
                    [{f.reference}]
                  </a>
                )}
              </li>
            ))}
          </ul>
        </Panel>
      )}

      {incident.data_gaps.length > 0 && (
        <Panel headingLevel={2} title="What our data does not settle">
          <ul className="text-ink-body list-disc space-y-1 pl-5">
            {incident.data_gaps.map((g) => (
              <li key={g}>{g}</li>
            ))}
          </ul>
        </Panel>
      )}

      {incident.references.length > 0 && (
        <footer
          data-testid="references"
          className="border-line border-t pt-4 text-xs"
        >
          <h2 className={cn(SECTION_HEADING_CLASS, 'mb-2')}>References</h2>
          <ol className="space-y-1">
            {incident.references.map((r, i) => (
              <li key={r.url} id={`ref-${i + 1}`}>
                {i + 1}. {r.title}: <ExternalRef href={r.url} />
              </li>
            ))}
          </ol>
        </footer>
      )}
    </>
  );
}
