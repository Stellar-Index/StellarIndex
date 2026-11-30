'use client';

import { Panel } from '@/components/reveal';
import type { components } from '@/api/types';
import { formatReadable, formatRelativeLong } from '@/lib/format';
import { Badge, TBody, TR, Table, Td, Th, THead } from '@/components/ui';

type Schemas = components['schemas'];

const UNAVAILABLE: Record<string, string> = {
  not_published_for_as_of:
    'The curator’s per-company split holds no row for this month.',
  not_run_within_7d:
    'The curator’s per-company query has not run in 7 days, so its split is not shown.',
  duplicate_labels:
    'The curator’s per-company split names one company twice, so it is not at one row per company and is not shown.',
};

function usd(value: string | null | undefined): string | null {
  return formatReadable(value, true);
}

/**
 * The curator's per-company split, each row beside this index's verified
 * figure for the same company where a reviewed binding names its issuer
 * accounts or contracts. The curator's figures feed nothing on this page.
 */
export function CuratedCompanies({
  published,
  month,
}: {
  published: Schemas['RWACuratedPublished'];
  month: string;
}) {
  const source = published.sources?.find((s) => s.series === 'by_company');
  // An API older than the per-company split omits it.
  const companies = published.by_company;
  if (!companies) return null;
  return (
    <section aria-label="Curator’s figures by company" className="mt-6">
      <h3 className="text-ink text-sm font-semibold">
        By company, as the curator publishes it
        {published.by_company_stale && (
          <Badge tone="warn" className="ml-2">
            Stale
          </Badge>
        )}
      </h3>
      {companies.length === 0 ? (
        <p className="text-ink-muted mt-1 text-sm">
          {UNAVAILABLE[published.by_company_unavailable ?? ''] ??
            'The curator’s per-company split is not available.'}
        </p>
      ) : (
        <>
          <div className="-mx-4 mt-2">
            <Table>
              <THead>
                <TR>
                  <Th>Curator&rsquo;s company</Th>
                  <Th align="right">Published for {month}</Th>
                  <Th align="right">Verified by this index</Th>
                </TR>
              </THead>
              <TBody>
                {companies.map((c) => (
                  <TR key={c.company}>
                    <Td>{c.company}</Td>
                    <Td align="right" className="tnum">
                      {usd(c.value_usd) ?? '—'}
                    </Td>
                    <Td align="right" className="tnum">
                      <VerifiedBeside row={c} />
                    </Td>
                  </TR>
                ))}
              </TBody>
            </Table>
          </div>
          <p className="text-ink-faint mt-2 text-[11px]">
            {published.by_company_executed_at &&
              `Computed ${formatRelativeLong(published.by_company_executed_at)} · `}
            {source &&
              `${source.label} (${source.url.replace(/^https:\/\//, '')}) · `}
            a company is matched only through a reviewed list of its issuer
            accounts and contracts; the rest stay unmatched
          </p>
        </>
      )}
    </section>
  );
}

function VerifiedBeside({
  row,
}: {
  row: Schemas['RWACuratedPublishedCompany'];
}) {
  if (row.match !== 'matched' || !row.verified) {
    return <span className="text-ink-muted text-xs">unmatched</span>;
  }
  const v = usd(row.verified.value_usd);
  if (v == null) {
    return (
      <span className="text-ink-muted text-xs">
        {row.verified.assets === 0 ? 'none in the verified set' : 'unvalued'}
      </span>
    );
  }
  return <>{row.verified.lower_bound ? `≥ ${v}` : v}</>;
}

/**
 * Members valued on neither basis, totalled at the currency unit their
 * issuer declares. Kept in its own panel: it is a claim, not a valuation,
 * and is part of no verified total above.
 */
export function FaceValuePanel({
  faceValue,
}: {
  faceValue?: Schemas['RWAFaceValue'];
}) {
  if (!faceValue) return null;
  const excluded = faceValue.excluded ?? [];
  if (faceValue.by_currency.length === 0 && excluded.length === 0) return null;
  return (
    <Panel title="Face value, unverified" headingLevel={2}>
      <p className="text-ink-muted text-sm">
        <Badge tone="warn">Not part of the verified total</Badge>{' '}
        {faceValue.assets} member{faceValue.assets === 1 ? '' : 's'} this index
        cannot value, counted at the currency unit the issuer declares.
      </p>
      {excluded.length > 0 && (
        <p className="text-ink-muted mt-2 text-xs">
          Lower bound — left out:{' '}
          {excluded
            .map((e) =>
              e.reason === 'membership_truncated'
                ? 'members a capped or unread source kept out of the set'
                : `${e.assets} × ${e.reason.replaceAll('_', ' ')}`,
            )
            .join('; ')}
          .
        </p>
      )}
      {faceValue.by_currency.length > 0 && (
        <div className="-mx-4 mt-3">
          <Table>
            <THead>
              <TR>
                <Th>Declared unit</Th>
                <Th align="right">Face value</Th>
                <Th align="right">Assets</Th>
              </TR>
            </THead>
            <TBody>
              {faceValue.by_currency.map((c) => {
                const amount = formatReadable(c.amount);
                return (
                  <TR key={c.currency}>
                    <Td>{c.currency}</Td>
                    <Td align="right" className="tnum">
                      {amount == null
                        ? '—'
                        : `${c.lower_bound ? '≥ ' : ''}${amount} ${c.currency}`}
                    </Td>
                    <Td align="right" className="tnum">
                      {c.assets}
                    </Td>
                  </TR>
                );
              })}
            </TBody>
          </Table>
        </div>
      )}
      <p className="text-ink-muted mt-3 text-xs leading-relaxed">
        {faceValue.basis}
      </p>
    </Panel>
  );
}
