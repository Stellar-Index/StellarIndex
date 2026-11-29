import { describe, expect, it } from 'vitest';

import { LENDING_POOL_META, poolDisplayName } from './poolMeta';

const YIELDBLOX = 'CCCCIQSDILITHMM7PBSLVDT5MISSY7R26MNZXCX4H7J5JQ5FPIYOGYFS';
const UNCURATED_V2 = 'CDZVHCO7LDUJZSME3PJPJXAKT7F6W5IXSOXTJ2QEK3Y2X2CDUREBUMUY';
const UNKNOWN = 'CUNKNOWNPOOL0000000000000000000000000000000000000000ZZZZ';

describe('poolDisplayName', () => {
  it('serves the curated name and never lets an on-chain name replace it', () => {
    expect(poolDisplayName(YIELDBLOX)).toEqual({
      text: 'YieldBlox',
      onChain: false,
    });
    expect(poolDisplayName(YIELDBLOX, 'Totally Safe Pool')).toEqual({
      text: 'YieldBlox',
      onChain: false,
    });
  });

  it('falls back to the on-chain name, marked as on-chain', () => {
    expect(poolDisplayName(UNKNOWN, ' Fixed XLM ', 'blend')).toEqual({
      text: 'Fixed XLM',
      onChain: true,
    });
    // A curated row with no known name still takes the on-chain one.
    expect(poolDisplayName(UNCURATED_V2, 'Some Pool')).toEqual({
      text: 'Some Pool',
      onChain: true,
    });
  });

  it('falls back to "<Protocol> pool <short id>" with no name at all', () => {
    expect(poolDisplayName(UNKNOWN, null, 'blend').text).toBe(
      'Blend pool CUNK…ZZZZ',
    );
    expect(poolDisplayName(UNKNOWN, '   ').text).toBe('Lending pool CUNK…ZZZZ');
    expect(poolDisplayName(UNCURATED_V2).text).toBe('Blend pool CDZV…UMUY');
  });

  it('keeps the tenth Pool Factory V2 pool tracked, and no curated row is a placeholder for YieldBlox', () => {
    expect(LENDING_POOL_META[UNCURATED_V2]?.protocol).toBe('blend');
    expect(
      Object.values(LENDING_POOL_META).some((m) => m.name === 'Pool #3'),
    ).toBe(false);
  });
});
