import { describe, it, expect } from 'vitest';
import { render, screen, within } from '@testing-library/react';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';

import {
  OracleBoardTable,
  fmtBps,
  staleNote,
  type BoardEntry,
} from './OracleBoard';

const our = (
  over: Partial<BoardEntry['our_price']>,
): BoardEntry['our_price'] => ({
  status: 'priced',
  price: '100000',
  price_type: 'vwap',
  observed_at: '2026-11-29T12:00:00Z',
  stale: false,
  thin_market: false,
  withheld_reason: null,
  ...over,
});

const reading = (
  over: Partial<BoardEntry['readings'][number]>,
): BoardEntry['readings'][number] => ({
  source: 'redstone',
  asset_id: 'crypto:BTC',
  price: '100250',
  observed_at: '2026-11-29T12:00:00Z',
  age_seconds: 30,
  stale: false,
  independent: true,
  not_independent_reason: null,
  divergence_bps: '25.00',
  reason: null,
  ...over,
});

const entry = (over: Partial<BoardEntry>): BoardEntry => ({
  asset_id: 'crypto:BTC',
  quote_id: 'fiat:USD',
  name: 'Bitcoin',
  market: null,
  spellings: ['crypto:BTC'],
  mapped: true,
  source_count: 1,
  divergence_monitored: false,
  our_price: our({}),
  max_abs_divergence_bps: '25.00',
  readings: [reading({})],
  ...over,
});

function renderTable(entries: BoardEntry[]) {
  const qc = new QueryClient();
  return render(
    <QueryClientProvider client={qc}>
      <OracleBoardTable entries={entries} />
    </QueryClientProvider>,
  );
}

describe('OracleBoardTable', () => {
  it('renders one body per entry in served order with the gap in bps', () => {
    renderTable([
      entry({ source_count: 2, divergence_monitored: true }),
      entry({ asset_id: 'crypto:ETH', name: 'Ether' }),
    ]);
    const bodies = screen.getAllByRole('rowgroup').slice(1);
    expect(bodies).toHaveLength(2);
    expect(within(bodies[0]).getByText('Bitcoin')).toBeTruthy();
    expect(within(bodies[1]).getByText('Ether')).toBeTruthy();
    expect(within(bodies[0]).getByText('Alerted')).toBeTruthy();
    expect(within(bodies[0]).getAllByText('+25.00 bps')).toHaveLength(1);
  });

  it('shows no gap and a chip for each non-comparable state', () => {
    renderTable([
      entry({
        asset_id: 'crypto:USDC',
        name: 'USD Coin',
        our_price: our({
          status: 'declared_peg',
          price: '1.000000000000',
          price_type: 'peg',
        }),
        readings: [reading({ divergence_bps: null, reason: 'declared_peg' })],
        max_abs_divergence_bps: null,
      }),
      entry({
        asset_id: 'crypto:ETH',
        name: 'Ether',
        our_price: our({
          status: 'thin_withheld',
          price: null,
          price_type: null,
        }),
        readings: [reading({ divergence_bps: null, reason: 'thin_withheld' })],
      }),
      entry({
        asset_id: 'crypto:SOL',
        name: 'Solana',
        our_price: our({ stale: true }),
        readings: [
          reading({ divergence_bps: null, reason: 'stale', stale: true }),
        ],
      }),
      entry({
        asset_id: 'raw:NOTACOIN',
        name: null,
        mapped: false,
        our_price: our({
          status: 'unmapped',
          price: null,
          price_type: null,
          observed_at: null,
        }),
        readings: [reading({ divergence_bps: null, reason: 'unmapped' })],
      }),
      entry({
        asset_id: 'native',
        name: 'Stellar Lumens',
        market: 'native',
        readings: [
          reading({
            source: 'reflector-dex',
            independent: false,
            not_independent_reason: 'same_book',
          }),
        ],
      }),
    ]);
    for (const chip of [
      'Peg',
      'Thin',
      'Unmapped',
      'Not independent',
      'Market native',
    ]) {
      expect(screen.getByText(chip)).toBeTruthy();
    }
    expect(screen.getAllByText('Stale').length).toBeGreaterThanOrEqual(2);
    expect(screen.getAllByText('—').length).toBeGreaterThanOrEqual(4);
  });

  it('labels a price read from the vetted Stellar issuance', () => {
    const issuance =
      'USDT0-GATISXX6BZ6NC7IKQBY37CJD4SOZL3CYZJWXEDG6JVIY4WBS6KXJHN6Q';
    renderTable([
      entry({
        asset_id: 'crypto:USDT0',
        our_price: our({
          price: '0.9987',
          price_tier: 'stellar_issuance',
          issuance_asset_id: issuance,
        }),
      }),
      entry({ asset_id: 'crypto:BTC' }),
    ]);
    const bodies = screen.getAllByRole('rowgroup').slice(1);
    expect(within(bodies[0]).getByText('On Stellar')).toBeTruthy();
    expect(within(bodies[1]).queryByText('On Stellar')).toBeNull();
  });

  it('formats bps from the served string, adding only a sign', () => {
    expect(fmtBps('-416.66')).toBe('-416.66 bps');
    expect(fmtBps('0.09')).toBe('+0.09 bps');
    expect(fmtBps('0.00')).toBe('0.00 bps');
    expect(fmtBps('123456789012345678.99')).toBe('+123456789012345678.99 bps');
    expect(fmtBps(null)).toBe('—');
  });

  it('names the fill time only when the board is served stale', () => {
    const data = { entries: [] };
    expect(
      staleNote({
        data,
        as_of: '2026-11-29T08:05:00Z',
        flags: { stale: true },
      }),
    ).toBe('Data from 08:05 UTC; refreshing.');
    expect(
      staleNote({
        data,
        as_of: '2026-11-29T08:05:00Z',
        flags: { stale: false },
      }),
    ).toBeNull();
  });
});
