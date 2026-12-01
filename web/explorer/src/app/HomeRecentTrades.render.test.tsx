import { beforeEach, describe, expect, it, vi } from 'vitest';
import { render, screen, waitFor } from '@testing-library/react';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';

import type { Market } from '@/api/hooks';
import { apiGetData } from '@/api/client';
import { isOnChainAsset } from '@/lib/asset-label';
import { HomeRecentTrades, selectOnChainPairs } from './HomeRecentTrades';

const ISSUER = 'GABCDEFGHIJKLMNOPQRSTUVWXYZ234567ABCDEFGHIJKLMNOPQRSTUVWXY';
const USDC = `USDC-${ISSUER}`;
const EURC = `EURC-${ISSUER}`;
const SAC = 'C' + 'A'.repeat(55);

const mocks = vi.hoisted(() => ({
  state: { markets: [] as unknown[], isLoading: false },
}));

vi.mock('@/api/hooks', async () => {
  const actual =
    await vi.importActual<typeof import('@/api/hooks')>('@/api/hooks');
  return {
    ...actual,
    useMarkets: () => ({
      data: mocks.state.isLoading
        ? undefined
        : { markets: mocks.state.markets },
      isLoading: mocks.state.isLoading,
    }),
  };
});

vi.mock('@/api/client', async () => {
  const actual =
    await vi.importActual<typeof import('@/api/client')>('@/api/client');
  return { ...actual, apiGetData: vi.fn() };
});

vi.mock('@/lib/live/hooks', async () => {
  const actual =
    await vi.importActual<typeof import('@/lib/live/hooks')>(
      '@/lib/live/hooks',
    );
  return { ...actual, useLedgerFollow: () => undefined };
});

const pair = (base: string, quote: string) => ({ base, quote }) as Market;

function renderPanel() {
  const qc = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });
  return render(
    <QueryClientProvider client={qc}>
      <HomeRecentTrades />
    </QueryClientProvider>,
  );
}

describe('isOnChainAsset', () => {
  it('rejects off-chain namespaces and accepts on-chain ids', () => {
    expect(isOnChainAsset('crypto:BTC')).toBe(false);
    expect(isOnChainAsset('fiat:USD')).toBe(false);
    expect(isOnChainAsset('rwa:XAU')).toBe(false);
    expect(isOnChainAsset('raw:FOO')).toBe(false);
    expect(isOnChainAsset(undefined)).toBe(false);
    expect(isOnChainAsset('native')).toBe(true);
    expect(isOnChainAsset(USDC)).toBe(true);
    expect(isOnChainAsset(SAC)).toBe(true);
  });
});

describe('selectOnChainPairs', () => {
  it('skips off-chain leaders and keeps volume order', () => {
    const list = [
      pair('crypto:BTC', 'crypto:USDT'),
      pair('crypto:BTC', 'fiat:USD'),
      pair('native', USDC),
      pair('crypto:ETH', USDC),
      pair(EURC, USDC),
      pair('native', EURC),
    ];
    expect(selectOnChainPairs(list, 2)).toEqual([
      { base: 'native', quote: USDC },
      { base: EURC, quote: USDC },
    ]);
  });
});

describe('HomeRecentTrades states', () => {
  beforeEach(() => {
    vi.mocked(apiGetData).mockReset();
    mocks.state.isLoading = false;
  });

  it('shows the waiting state while markets load', () => {
    mocks.state.isLoading = true;
    renderPanel();
    expect(screen.getByText('Waiting for first trades…')).toBeInTheDocument();
  });

  it('says so when no on-chain pair exists, without fetching history', async () => {
    mocks.state.markets = [
      pair('crypto:BTC', 'crypto:USDT'),
      pair('crypto:ETH', 'fiat:USD'),
    ];
    renderPanel();
    expect(
      await screen.findByText('No recent on-chain trades'),
    ).toBeInTheDocument();
    expect(apiGetData).not.toHaveBeenCalled();
  });

  it('fans out only to on-chain pairs and reports empty history truthfully', async () => {
    mocks.state.markets = [
      pair('crypto:BTC', 'crypto:USDT'),
      pair('native', USDC),
    ];
    vi.mocked(apiGetData).mockResolvedValue([]);
    renderPanel();
    await waitFor(() =>
      expect(screen.getByText('No recent on-chain trades')).toBeInTheDocument(),
    );
    expect(apiGetData).toHaveBeenCalledTimes(1);
    expect(apiGetData).toHaveBeenCalledWith('/v1/history', {
      base: 'native',
      quote: USDC,
      limit: 12,
    });
  });
});
