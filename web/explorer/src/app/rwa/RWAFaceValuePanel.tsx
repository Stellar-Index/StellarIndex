'use client';

import { Panel } from '@/components/reveal';
import type { components } from '@/api/types';
import { formatReadable } from '@/lib/format';
import { Badge, TBody, TR, Table, Td, Th, THead } from '@/components/ui';

type Schemas = components['schemas'];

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
