import { describe, expect, it } from 'vitest';

import { LENDING_POOL_META, poolDisplayName } from './poolMeta';

const YIELDBLOX = 'CCCCIQSDILITHMM7PBSLVDT5MISSY7R26MNZXCX4H7J5JQ5FPIYOGYFS';
const UNCURATED_V2 = 'CDZVHCO7LDUJZSME3PJPJXAKT7F6W5IXSOXTJ2QEK3Y2X2CDUREBUMUY';
const UNKNOWN = 'CUNKNOWNPOOL0000000000000000000000000000000000000000ZZZZ';

describe('poolDisplayName', () => {
  it('serves the curated name and never lets an on-chain name replace it', () => {
    const want = { text: 'YieldBlox', onChain: false, label: 'YieldBlox' };
    expect(poolDisplayName(YIELDBLOX)).toEqual(want);
    expect(poolDisplayName(YIELDBLOX, 'Totally Safe Pool')).toEqual(want);
  });

  it('falls back to the on-chain name, marked on-chain, with the short id in its label', () => {
    expect(poolDisplayName(UNKNOWN, ' Fixed XLM ', 'blend')).toEqual({
      text: 'Fixed XLM',
      onChain: true,
      label: 'Fixed XLM CUNK…ZZZZ',
    });
    // A curated row with no known name still takes the on-chain one.
    expect(poolDisplayName(UNCURATED_V2, 'Some Pool')).toEqual({
      text: 'Some Pool',
      onChain: true,
      label: 'Some Pool CDZV…UMUY',
    });
  });

  it('falls back to "<Protocol> pool <short id>" with no name at all', () => {
    expect(poolDisplayName(UNKNOWN, null, 'blend').text).toBe(
      'Blend pool CUNK…ZZZZ',
    );
    expect(poolDisplayName(UNKNOWN, '   ').text).toBe('Lending pool CUNK…ZZZZ');
    expect(poolDisplayName(UNCURATED_V2).label).toBe('Blend pool CDZV…UMUY');
  });

  it('refuses an on-chain name that impersonates a curated or protocol name', () => {
    for (const spoof of [
      'YieldBlox',
      'yieldblox',
      '  YIELDBLOX ',
      'ＹｉｅｌｄＢｌｏｘ', // fullwidth, folded by NFKC
      'Pool #1 (genesis)',
      'BLNT Fixed pool',
      'Blend',
      'blend official pool',
      'Backstop V2',
      'Verified USDC pool',
      'OFFICIAL Pool',
    ]) {
      expect(poolDisplayName(UNKNOWN, spoof, 'blend')).toEqual({
        text: 'Blend pool CUNK…ZZZZ',
        onChain: false,
        label: 'Blend pool CUNK…ZZZZ',
      });
    }
    expect(poolDisplayName(UNKNOWN, 'Yield Blox Two').onChain).toBe(true);
  });

  it('keeps the tenth Pool Factory V2 pool and drops deploy-order placeholder names', () => {
    expect(LENDING_POOL_META[UNCURATED_V2]?.protocol).toBe('blend');
    const names = Object.values(LENDING_POOL_META).map((m) => m.name ?? '');
    expect(names.filter((n) => /^Pool #\d+$/.test(n))).toEqual([]);
  });
});
