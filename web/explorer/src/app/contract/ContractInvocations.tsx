'use client';

import { useState } from 'react';
import Link from 'next/link';
import { useQuery, keepPreviousData } from '@tanstack/react-query';

import { Panel } from '@/components/reveal';
import {
  Button,
  LinkRow,
  Skeleton,
  Table,
  TBody,
  Td,
  Th,
  THead,
  TR,
} from '@/components/ui';
import {
  CallArgs,
  ContractRef,
  CoverageLine,
  OutcomeBadge,
} from '@/components/InvocationCells';
import { apiGet, asExample } from '@/api/client';
import type { paths } from '@/api/types';
import {
  type Envelope,
  HashLink,
  formatTimestamp,
  relativeAge,
} from '../explorer-shared';

const CONTRACT_RE = /^C[A-Z2-7]{55}$/;
const PAGE_SIZE = 50;

type InvocationsResp =
  paths['/contracts/{contract_id}/invocations']['get']['responses'][200]['content']['application/json']['data'];

/** InvocationsPanel lists the executed calls into this contract, newest first, with the list's coverage. */
export function InvocationsPanel({ id }: { id: string }) {
  const [cursor, setCursor] = useState<string | undefined>();
  const params = { limit: PAGE_SIZE, cursor };
  const { data, isLoading, isError, isFetching, refetch } =
    useQuery<InvocationsResp>({
      queryKey: ['/v1/contracts/{id}/invocations', id, cursor],
      enabled: CONTRACT_RE.test(id),
      retry: false,
      staleTime: 60_000,
      placeholderData: keepPreviousData,
      queryFn: async () => {
        const env = await apiGet<Envelope<InvocationsResp>>(
          `/v1/contracts/${encodeURIComponent(id)}/invocations`,
          params,
        );
        return env.data;
      },
    });
  const source = asExample(`/v1/contracts/${id}/invocations`, params);

  if (isLoading) {
    return (
      <Panel title="Invocations" source={source}>
        <Skeleton className="h-24" />
      </Panel>
    );
  }
  if (isError || !data) {
    return (
      <Panel title="Invocations" source={source}>
        <p className="text-ink-muted text-sm">
          The invocations lookup did not return.
          <Button
            variant="secondary"
            size="sm"
            className="ml-3"
            onClick={() => refetch()}
          >
            Retry
          </Button>
        </p>
      </Panel>
    );
  }

  const calls = data.invocations ?? [];
  const truncated = calls.some((c) => c.trace_truncated);
  if (calls.length === 0 && cursor === undefined) {
    return (
      <Panel title="Invocations" source={source} bodyClassName="space-y-2">
        <p className="text-ink-muted text-sm">
          {data.coverage?.history === 'proven_through'
            ? 'No calls into this contract are recorded.'
            : 'No calls into this contract are captured yet.'}
        </p>
        <CoverageLine coverage={data.coverage} truncated={false} />
      </Panel>
    );
  }

  return (
    <Panel
      title="Invocations"
      hint={`Calls into this contract · newest first · ${PAGE_SIZE} per page`}
      source={source}
      bodyClassName="-mx-4 -mb-4"
    >
      <div className="px-4 pb-3">
        <CoverageLine coverage={data.coverage} truncated={truncated} />
      </div>
      <div className="overflow-x-auto">
        <Table>
          <THead>
            <tr>
              <Th>Function</Th>
              <Th>Caller</Th>
              <Th>Outcome</Th>
              <Th>When</Th>
              <Th>Tx</Th>
              <Th>Ledger</Th>
            </tr>
          </THead>
          <TBody>
            {calls.length === 0 && (
              <TR>
                <Td colSpan={6} className="text-ink-muted">
                  No older calls.
                </Td>
              </TR>
            )}
            {calls.map((c) => (
              <LinkRow
                href={`/transactions/${c.tx_hash}/`}
                key={`${c.ledger}-${c.tx_hash}-${c.op_index}-${c.call_index}`}
              >
                <Td>
                  <span className="font-mono text-xs">{c.function}</span>{' '}
                  <CallArgs call={c} />
                </Td>
                <Td>
                  <ContractRef id={c.caller} />
                </Td>
                <Td>
                  <OutcomeBadge call={c} />
                  {!c.in_successful_tx && (
                    <span className="text-ink-faint ml-2 text-xs">
                      tx failed
                    </span>
                  )}
                </Td>
                <Td
                  className="text-ink-muted text-xs whitespace-nowrap"
                  title={formatTimestamp(c.close_time)}
                >
                  {relativeAge(c.close_time)}
                </Td>
                <Td>
                  <HashLink
                    href={`/transactions/${c.tx_hash}/`}
                    value={c.tx_hash}
                    head={8}
                    tail={6}
                  />
                </Td>
                <Td>
                  <Link
                    href={`/ledgers/${c.ledger}/`}
                    className="text-brand-600 font-mono text-xs hover:underline"
                  >
                    #{c.ledger}
                  </Link>
                </Td>
              </LinkRow>
            ))}
          </TBody>
        </Table>
      </div>
      <div className="border-line flex items-center justify-between border-t px-4 py-3">
        <span className="text-ink-muted text-xs">
          {isFetching
            ? 'Loading…'
            : cursor === undefined
              ? 'Newest page'
              : 'Older page'}
        </span>
        <div className="flex gap-2">
          <Button
            variant="secondary"
            size="sm"
            onClick={() => setCursor(undefined)}
            disabled={cursor === undefined || isFetching}
          >
            Newest
          </Button>
          <Button
            variant="secondary"
            size="sm"
            onClick={() => setCursor(data.next_cursor)}
            disabled={data.next_cursor == null || isFetching}
          >
            Older
          </Button>
        </div>
      </div>
    </Panel>
  );
}
