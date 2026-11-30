import { describe, it, expect, vi, beforeEach } from 'vitest';
import { render, screen } from '@testing-library/react';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';

import { PoolReserves } from './PoolReserves';

vi.mock('@/api/client', async () => {
  const actual =
    await vi.importActual<typeof import('@/api/client')>('@/api/client');
  return { ...actual, apiGet: vi.fn() };
});
vi.mock('@/lib/live/hooks', async (importOriginal) => ({
  ...(await importOriginal<typeof import('@/lib/live/hooks')>()),
  useLedgerFollow: () => {},
}));

import { apiGet } from '@/api/client';

const POOL = 'CAJJZSGMMM3PD7N33TAPHGBUGTB43OC73HVIK2L2G6BNGGGYOSSYBXBD';

function reserve(asset: string, suppliedUsd: string | null) {
  return {
    asset,
    decimals: 7,
    supplied: '10000000000',
    borrowed: '0',
    supplied_usd: suppliedUsd,
    borrowed_usd: suppliedUsd == null ? null : '0',
    utilization_pct: 0,
    borrow_apr: null,
    supply_apr: null,
  };
}

function renderIt() {
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });
  return render(
    <QueryClientProvider client={client}>
      <PoolReserves pool={POOL} />
    </QueryClientProvider>,
  );
}

beforeEach(() => {
  vi.mocked(apiGet).mockReset();
});

describe('PoolReserves', () => {
  it('marks a partial tvl_usd as a lower bound and names the unpriced reserve', async () => {
    vi.mocked(apiGet).mockResolvedValue({
      data: {
        pool: POOL,
        tvl_usd: '1000',
        lower_bound: true,
        reserves: [reserve('native', '1000'), reserve('USDX-GABC', null)],
      },
    });
    renderIt();
    const line = await screen.findByText(/Pool TVL:/);
    expect(line.textContent).toMatch(
      /^Pool TVL: ≥ \$1,000 \(at least this — .*excludes USDX \(unpriced\)\)$/,
    );
    expect(screen.getByText('≥ $1K')).toBeInTheDocument();
  });

  it('labels a stale-priced reserve on its row and names it in the lower-bound TVL', async () => {
    vi.mocked(apiGet).mockResolvedValue({
      data: {
        pool: POOL,
        tvl_usd: '1000',
        lower_bound: true,
        reserves: [
          reserve('native', '1000'),
          { ...reserve('USDX-GABC', '500'), price_usd: '1', price_stale: true },
        ],
      },
    });
    renderIt();
    const line = await screen.findByText(/Pool TVL:/);
    expect(line.textContent).toMatch(/excludes USDX \(stale price\)\)$/);
    // supplied, borrowed and available USD all derive from the stale price
    expect(screen.getAllByText('stale price')).toHaveLength(3);
    expect(screen.getByText('≥ $1K')).toBeInTheDocument();
  });

  it('shows the TVL as unavailable, naming the reserves, when every price is stale', async () => {
    vi.mocked(apiGet).mockResolvedValue({
      data: {
        pool: POOL,
        tvl_usd: null,
        lower_bound: true,
        reserves: [
          { ...reserve('native', '1000'), price_usd: '1', price_stale: true },
          { ...reserve('USDX-GABC', '500'), price_usd: '1', price_stale: true },
        ],
      },
    });
    renderIt();
    const line = await screen.findByText(/Pool TVL:/);
    expect(line.textContent).toBe(
      'Pool TVL: unavailable (excludes XLM (stale price), USDX (stale price))',
    );
  });

  it('names a reserve the response omitted for lack of decoded state', async () => {
    vi.mocked(apiGet).mockResolvedValue({
      data: {
        pool: POOL,
        tvl_usd: '1000',
        lower_bound: true,
        omitted_reserves: ['USDX-GABC'],
        reserves: [reserve('native', '1000')],
      },
    });
    renderIt();
    const line = await screen.findByText(/Pool TVL:/);
    expect(line.textContent).toMatch(/excludes USDX \(no decoded state\)\)$/);
  });

  it('labels an archived reserve on its row and counts it in a complete TVL', async () => {
    vi.mocked(apiGet).mockResolvedValue({
      data: {
        pool: POOL,
        tvl_usd: '1500',
        lower_bound: false,
        reserves: [
          reserve('native', '1000'),
          {
            ...reserve('USDX-GABC', '500'),
            archived: true,
            last_write_ledger: 51000000,
          },
        ],
      },
    });
    renderIt();
    const mark = await screen.findByText('archived');
    expect(mark.getAttribute('title')).toMatch(
      /last write \(ledger 51000000\).*Counted in the pool TVL/,
    );
    expect(screen.getAllByText('archived')).toHaveLength(1);
    expect((await screen.findByText(/Pool TVL:/)).textContent).toMatch(
      /^Pool TVL: \$1,500 \(Σ supplied across priced reserves\)$/,
    );
  });

  it('shows the envelope stale flag', async () => {
    vi.mocked(apiGet).mockResolvedValue({
      data: {
        pool: POOL,
        tvl_usd: '1000',
        reserves: [reserve('native', '1000')],
      },
      flags: { stale: true },
    });
    renderIt();
    expect(await screen.findByText('Stale')).toBeInTheDocument();
  });

  it('renders a fully priced tvl_usd as a plain total', async () => {
    vi.mocked(apiGet).mockResolvedValue({
      data: {
        pool: POOL,
        tvl_usd: '1000',
        lower_bound: false,
        reserves: [reserve('native', '1000')],
      },
    });
    renderIt();
    const line = await screen.findByText(/Pool TVL:/);
    expect(line.textContent).toBe(
      'Pool TVL: $1,000 (Σ supplied across priced reserves)',
    );
    expect(screen.queryByText(/^≥/)).not.toBeInTheDocument();
  });

  it('shows a tvl_usd above 2^53 digit for digit', async () => {
    vi.mocked(apiGet).mockResolvedValue({
      data: {
        pool: POOL,
        tvl_usd: '9007199254740993',
        lower_bound: false,
        reserves: [reserve('native', '9007199254740993')],
      },
    });
    renderIt();
    const line = await screen.findByText(/Pool TVL:/);
    expect(line.textContent).toContain('$9007.2T');
    expect(screen.getByTitle('9007199254740993')).toBeInTheDocument();
  });
});
