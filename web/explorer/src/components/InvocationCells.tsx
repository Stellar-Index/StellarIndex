import { Badge } from '@/components/ui';
import { useSACWrappers } from '@/api/hooks';
import { HashLink } from '@/app/explorer-shared';
import {
  OUTCOME_LABEL,
  coverageSentence,
  sacContractLabel,
  type Invocation,
  type InvocationsCoverage,
} from '@/lib/invocations';

/** ContractRef shows a contract by its SAC asset name when it wraps one, then the short address. */
export function ContractRef({ id }: { id: string }) {
  const { data: sacMap } = useSACWrappers();
  if (!id) return <span className="text-ink-faint">top level</span>;
  const label = sacContractLabel(id, sacMap);
  return (
    <span className="inline-flex items-center gap-2">
      {label && <span className="text-ink text-sm">{label}</span>}
      <HashLink
        href={`/contracts/${encodeURIComponent(id)}/`}
        value={id}
        head={6}
        tail={4}
      />
    </span>
  );
}

export function OutcomeBadge({ call }: { call: Invocation }) {
  const o = OUTCOME_LABEL[call.outcome];
  return <Badge tone={o.tone}>{o.label}</Badge>;
}

/** CallArgs renders the display form of a call's arguments and return value, falling back to nothing. */
export function CallArgs({ call }: { call: Invocation }) {
  return (
    <span className="text-ink-muted font-mono text-xs break-all">
      {call.args_display ? `(${call.args_display})` : '()'}
      {call.return_display ? ` → ${call.return_display}` : ''}
    </span>
  );
}

/** CoverageLine states how far the list is proven, and flags a truncated trace. */
export function CoverageLine({
  coverage,
  truncated,
}: {
  coverage: InvocationsCoverage | undefined;
  truncated: boolean;
}) {
  return (
    <p className="text-ink-muted text-xs">
      {truncated && (
        <Badge tone="warn" className="mr-2">
          Trace truncated
        </Badge>
      )}
      {coverageSentence(coverage)}
      {truncated &&
        ' The node dropped the end of a trace shown here: later calls are missing, and an unreturned call is unknown, not failed.'}
    </p>
  );
}
