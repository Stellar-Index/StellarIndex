import type { components } from '@/api/types';

import { isNativeXlmSac } from './asset-label';

export type Invocation = components['schemas']['ContractInvocation'];
export type InvocationsCoverage = components['schemas']['InvocationsCoverage'];

export type Outcome = Invocation['outcome'];

/** Short label and badge tone per outcome; an unreturned call in a truncated trace is unknown, not failed. */
export const OUTCOME_LABEL: Record<
  Outcome,
  { label: string; tone: 'ok' | 'bad' | 'warn' }
> = {
  succeeded: { label: 'Returned', tone: 'ok' },
  failed: { label: 'Failed', tone: 'bad' },
  unknown_truncated: { label: 'Unknown (trace truncated)', tone: 'warn' },
};

export interface CallNode {
  call: Invocation;
  children: CallNode[];
}

/**
 * buildCallTree nests a pre-order (op_index, call_index) list by depth: each
 * call's parent is the nearest earlier call in the same operation one level up.
 * A row whose depth skips a level attaches to the deepest open ancestor rather
 * than being dropped.
 */
export function buildCallTree(calls: readonly Invocation[]): CallNode[] {
  const roots: CallNode[] = [];
  let stack: CallNode[] = [];
  let op: number | undefined;
  for (const call of calls) {
    if (call.op_index !== op) {
      stack = [];
      op = call.op_index;
    }
    while (stack.length > 0 && stack[stack.length - 1].call.depth >= call.depth)
      stack.pop();
    const node: CallNode = { call, children: [] };
    const parent = stack[stack.length - 1];
    if (parent) parent.children.push(node);
    else roots.push(node);
    stack.push(node);
  }
  return roots;
}

/** flattenCallTree walks the tree back to display rows, each with its nesting level. */
export function flattenCallTree(
  roots: readonly CallNode[],
): { call: Invocation; level: number }[] {
  const out: { call: Invocation; level: number }[] = [];
  const walk = (nodes: readonly CallNode[], level: number) => {
    for (const n of nodes) {
      out.push({ call: n.call, level });
      walk(n.children, level + 1);
    }
  };
  walk(roots, 0);
  return out;
}

/** coverageSentence is the one-line coverage statement shown above an invocations list. */
export function coverageSentence(c: InvocationsCoverage | undefined): string {
  if (!c) return 'Coverage unknown.';
  const history =
    c.history === 'proven_through' && c.proven_through_ledger != null
      ? `Proven complete through ledger #${c.proven_through_ledger}.`
      : 'Invocation history is not loaded yet; only recently captured calls are shown.';
  return `${history} Sub-call data is the ${c.trace_source}.`;
}

/** sacContractLabel names a Stellar Asset Contract by the asset it wraps, e.g. "USDC SAC". */
export function sacContractLabel(
  cid: string | undefined,
  sacMap: Record<string, string> | undefined,
): string | undefined {
  if (!cid) return undefined;
  const wrapped = isNativeXlmSac(cid) ? 'native' : sacMap?.[cid];
  if (!wrapped) return undefined;
  return `${wrapped === 'native' ? 'XLM' : wrapped.split(/[:-]/)[0]} SAC`;
}
