import { describe, expect, it } from 'vitest';

import {
  OUTCOME_LABEL,
  buildCallTree,
  coverageSentence,
  flattenCallTree,
  type Invocation,
} from './invocations';

function call(op: number, idx: number, depth: number, fn: string): Invocation {
  return {
    ledger: 1,
    close_time: '2026-01-01T00:00:00Z',
    tx_hash: 'ab',
    op_index: op,
    call_index: idx,
    depth,
    call_path: [],
    caller: '',
    contract: 'C',
    function: fn,
    success: true,
    outcome: 'succeeded',
    in_successful_tx: true,
    trace_truncated: false,
    root_return_verified: 'not_checked',
    args_xdr: '',
  };
}

describe('OUTCOME_LABEL', () => {
  it('never shows an unreturned call in a truncated trace as failed', () => {
    expect(OUTCOME_LABEL.unknown_truncated.label).not.toMatch(/fail/i);
    expect(OUTCOME_LABEL.unknown_truncated.tone).toBe('warn');
    expect(OUTCOME_LABEL.failed.tone).toBe('bad');
    expect(OUTCOME_LABEL.succeeded.tone).toBe('ok');
  });
});

describe('buildCallTree', () => {
  it('nests a pre-order list by depth and restarts per operation', () => {
    const roots = buildCallTree([
      call(0, 0, 0, 'swap'),
      call(0, 1, 1, 'transfer'),
      call(0, 2, 2, 'balance'),
      call(0, 3, 1, 'transfer2'),
      call(1, 0, 0, 'deposit'),
    ]);
    expect(roots.map((r) => r.call.function)).toEqual(['swap', 'deposit']);
    expect(roots[0].children.map((c) => c.call.function)).toEqual([
      'transfer',
      'transfer2',
    ]);
    expect(roots[0].children[0].children[0].call.function).toBe('balance');
    expect(
      flattenCallTree(roots).map((r) => `${r.level}:${r.call.function}`),
    ).toEqual([
      '0:swap',
      '1:transfer',
      '2:balance',
      '1:transfer2',
      '0:deposit',
    ]);
  });

  it('keeps a row whose depth skips a level under the deepest open call', () => {
    const roots = buildCallTree([call(0, 0, 0, 'a'), call(0, 1, 2, 'b')]);
    expect(roots).toHaveLength(1);
    expect(roots[0].children[0].call.function).toBe('b');
  });
});

describe('coverageSentence', () => {
  it('states the proven ledger and that the trace is not consensus-hashed', () => {
    const trace = 'execution trace reported by the node, not consensus-hashed';
    expect(
      coverageSentence({
        history: 'proven_through',
        proven_through_ledger: 42,
        trace_source: trace,
        note: '',
      }),
    ).toBe(
      `Proven complete through ledger #42. Sub-call data is the ${trace}.`,
    );
    expect(
      coverageSentence({
        history: 'not_loaded',
        proven_through_ledger: null,
        trace_source: trace,
        note: '',
      }),
    ).toMatch(/^Invocation history is not loaded yet/);
  });
});
