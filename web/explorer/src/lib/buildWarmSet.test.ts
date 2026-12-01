import { describe, expect, it } from 'vitest';
import { BUILD_WARM_SET, buildWarmPath } from './buildWarmSet';

describe('buildWarmPath', () => {
  it('fills each slot URI-encoded', () => {
    expect(
      buildWarmPath(BUILD_WARM_SET.pairPools, {
        base: 'native',
        quote: 'fiat:USD',
      }),
    ).toBe('/v1/pools?base=native&quote=fiat%3AUSD&limit=50');
    expect(
      buildWarmPath(BUILD_WARM_SET.assetDetail, { asset: 'USDC-GA5Z' }),
    ).toBe('/v1/assets/USDC-GA5Z');
  });

  it('refuses a template slot with no value', () => {
    expect(() => buildWarmPath(BUILD_WARM_SET.assetPools, {})).toThrow(
      /\{asset\}/,
    );
  });

  // The API enumerates assets from assetListing, pairs from marketListing and
  // fiat tickers from currencyListing, so a per-entity read can only name those
  // listings' fields.
  it('names only listing fields in its per-entity reads', () => {
    for (const [key, template] of Object.entries(BUILD_WARM_SET)) {
      const slots = [...template.matchAll(/\{(\w+)\}/g)].map((m) => m[1]);
      if (key.endsWith('Listing')) expect(slots).toEqual([]);
      else
        expect(
          slots.every((s) => ['asset', 'base', 'quote', 'ticker'].includes(s)),
        ).toBe(true);
    }
  });
});
