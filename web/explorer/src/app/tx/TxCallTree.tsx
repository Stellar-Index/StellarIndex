'use client';

import { useQuery } from '@tanstack/react-query';

import { Panel } from '@/components/reveal';
import {
  Button,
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
import { buildCallTree, flattenCallTree } from '@/lib/invocations';
import type { Envelope } from '../explorer-shared';

type TxInvocationsResp =
  paths['/tx/{hash}/invocations']['get']['responses'][200]['content']['application/json']['data'];

/** CallTreePanel shows the transaction's executed contract calls, nested by depth. */
export function CallTreePanel({ hash }: { hash: string }) {
  const { data, isLoading, isError, refetch } = useQuery<TxInvocationsResp>({
    queryKey: ['/v1/tx/{hash}/invocations', hash],
    enabled: hash.length > 0,
    retry: false,
    staleTime: 5 * 60_000,
    queryFn: async () => {
      const env = await apiGet<Envelope<TxInvocationsResp>>(
        `/v1/tx/${encodeURIComponent(hash)}/invocations`,
      );
      return env.data;
    },
  });
  const source = asExample(`/v1/tx/${hash}/invocations`);

  if (isLoading) {
    return (
      <Panel headingLevel={2} title="Call tree" source={source}>
        <Skeleton className="h-16" />
      </Panel>
    );
  }
  if (isError || !data) {
    return (
      <Panel headingLevel={2} title="Call tree" source={source}>
        <p className="text-ink-muted text-sm">
          The call-tree lookup did not return.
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

  const cov = data.coverage;
  const truncated = cov.trace_truncated === true;
  const rows = flattenCallTree(buildCallTree(data.invocations ?? []));
  if (rows.length === 0) {
    return (
      <Panel
        headingLevel={2}
        title="Call tree"
        source={source}
        bodyClassName="space-y-2"
      >
        <p className="text-ink-muted text-sm">
          {cov.state === 'proven'
            ? 'This transaction made no contract calls.'
            : cov.state === 'derived_unproven'
              ? 'This transaction made no contract calls (derived, not yet proven against the ledger census).'
              : 'The call trace for this ledger is not derived yet, so whether this transaction made contract calls is not known.'}
        </p>
        <CoverageLine coverage={cov} truncated={false} />
      </Panel>
    );
  }

  return (
    <Panel
      headingLevel={2}
      title="Call tree"
      hint={`${rows.length} executed call${rows.length === 1 ? '' : 's'}`}
      source={source}
      bodyClassName="-mx-4 -mb-4"
    >
      <div className="px-4 pb-3">
        <CoverageLine coverage={cov} truncated={truncated} />
      </div>
      <div className="overflow-x-auto">
        <Table>
          <THead>
            <tr>
              <Th align="right">Op</Th>
              <Th>Call</Th>
              <Th>Contract</Th>
              <Th>Outcome</Th>
            </tr>
          </THead>
          <TBody>
            {rows.map(({ call, level }) => (
              <TR key={`${call.op_index}-${call.call_index}`}>
                <Td align="right" className="text-ink-muted">
                  {call.op_index}
                </Td>
                <Td>
                  <span
                    className="inline-block"
                    style={{ paddingLeft: `${level * 1.25}rem` }}
                  >
                    {level > 0 && <span className="text-ink-faint">↳ </span>}
                    <span className="font-mono text-xs">
                      {call.function}
                    </span>{' '}
                    <CallArgs call={call} />
                  </span>
                </Td>
                <Td>
                  <ContractRef id={call.contract} />
                </Td>
                <Td>
                  <OutcomeBadge call={call} />
                </Td>
              </TR>
            ))}
            {truncated && (
              <TR>
                <Td colSpan={4} className="text-ink-muted text-xs">
                  Trace truncated: later calls are missing.
                </Td>
              </TR>
            )}
          </TBody>
        </Table>
      </div>
    </Panel>
  );
}
