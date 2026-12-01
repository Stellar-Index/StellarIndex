import { describe, it, expect, vi, beforeEach } from 'vitest';
import { render, screen, fireEvent, waitFor } from '@testing-library/react';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';

import { DivergenceFeed, referenceLines } from './DivergenceFeed';

vi.mock('@/api/client', async () => {
  const actual =
    await vi.importActual<typeof import('@/api/client')>('@/api/client');
  return { ...actual, apiGet: vi.fn() };
});

// The canvas chart cannot run in jsdom; the stub exposes the props the page
// hands it so a test can assert what would be drawn.
vi.mock('@/components/charts/LineChart', () => ({
  LineChart: (props: {
    series?: { label: string; data: { time: number }[] }[];
    data: unknown[];
  }) => (
    <div
      data-testid="line-chart"
      data-lines={(props.series ?? []).map((s) => s.label).join(',')}
      data-points={(props.series ?? []).map((s) => s.data.length).join(',')}
      data-single={props.data.length}
    />
  ),
}));

import { apiGet } from '@/api/client';

type Ref = { reference: string; delta: string; status?: string };

function pair(asset: string, refs: Ref[]) {
  return {
    asset_id: asset,
    quote_id: 'fiat:USD',
    our_price: '1.00',
    observed_at: '2026-09-02T00:00:00Z',
    observed_at_ledger: 0,
    references: refs.map((r) => ({
      reference: r.reference,
      ref_price: '1.01',
      delta_pct: r.delta,
      status: r.status ?? 'clear',
      observed_at: '2026-09-02T00:00:00Z',
      ref_observed_at: null,
    })),
  };
}

const XLM = pair('native', [
  { reference: 'coingecko', delta: '0.64' },
  { reference: 'chainlink', delta: '0.10' },
  { reference: 'reflector', delta: '0.20' },
  { reference: 'band', delta: '0.30' },
  { reference: 'pyth', delta: '0.40' },
]);
const AAA = pair('AAA-GA', [{ reference: 'chainlink', delta: '-1.00' }]);
const BBB = pair('BBB-GB', [
  { reference: 'coingecko', delta: '0.5' },
  { reference: 'chainlink', delta: '0.2' },
]);

// Series for a pair: two lines, 30-minute buckets.
function seriesFor(pairParam: string) {
  const label = pairParam.startsWith('native') ? 'coingecko' : 'chainlink';
  const t = (m: number) => new Date(Date.UTC(2026, 8, 2, 0, m)).toISOString();
  return {
    pair: pairParam,
    bucket_seconds: 1800,
    threshold_pct: 5,
    points: [0, 30, 60].map((m) => ({
      t: t(m),
      our_price: '1.00',
      references: [
        {
          reference: label,
          ref_price: '1.01',
          delta_pct: '0.64',
          firing: false,
        },
      ],
    })),
  };
}

let board: { pairs: unknown[] };
let seriesFails: boolean;
let qc: QueryClient;

function mount() {
  vi.mocked(apiGet).mockImplementation(
    async (path: string, params?: unknown) => {
      if (path === '/v1/divergence') return { data: board };
      if (seriesFails) throw new Error('boom');
      return { data: seriesFor((params as { pair: string }).pair) };
    },
  );
  qc = new QueryClient({
    defaultOptions: { queries: { retry: false, refetchInterval: false } },
  });
  return render(
    <QueryClientProvider client={qc}>
      <DivergenceFeed>
        <section data-testid="oracle-slot" />
      </DivergenceFeed>
    </QueryClientProvider>,
  );
}

const picker = () =>
  screen.findByRole('combobox', { name: 'Pair' }, { timeout: 5000 });

const seriesPairs = () =>
  vi
    .mocked(apiGet)
    .mock.calls.filter(
      ([p, q]) =>
        p === '/v1/divergence/series' && (q as { days: number }).days === 7,
    )
    .map(([, q]) => (q as { pair: string }).pair);

beforeEach(() => {
  board = { pairs: [XLM, AAA, BBB] };
  seriesFails = false;
  vi.mocked(apiGet).mockReset();
});

describe('Δ% history pair picker', () => {
  it('lists every board pair, in board order, with its source count', async () => {
    mount();
    const sel = await picker();
    const opts = Array.from(sel.querySelectorAll('option')).map(
      (o) => o.textContent,
    );
    expect(opts).toEqual([
      'XLM / USD · 5 sources',
      'AAA / USD · 1 source',
      'BBB / USD · 2 sources',
    ]);
    // The default (first) pair is the displayed selection.
    expect(sel).toHaveValue('native~fiat:USD');
  });

  it('selecting an option requests that pair', async () => {
    mount();
    const sel = await picker();
    fireEvent.change(sel, { target: { value: 'BBB-GB~fiat:USD' } });
    await waitFor(() => expect(sel).toHaveValue('BBB-GB~fiat:USD'));
    await waitFor(() => expect(seriesPairs()).toContain('BBB-GB~fiat:USD'));
    expect(
      screen.getByRole('heading', { name: /Δ% history — BBB\/USD/ }),
    ).toBeInTheDocument();
  });

  it('keeps the dropdown in step with the pin and small-multiple controls', async () => {
    mount();
    const sel = await picker();
    // Table pin control.
    const pins = await screen.findAllByRole(
      'button',
      { name: /Plot AAA\/USD/ },
      { timeout: 5000 },
    );
    fireEvent.click(pins[pins.length - 1]);
    await waitFor(() => expect(sel).toHaveValue('AAA-GA~fiat:USD'));
    // Small-multiple tile (first match is the tile, rendered above the table).
    const bbb = screen.getAllByRole('button', { name: /Plot BBB\/USD/ });
    fireEvent.click(bbb[0]);
    await waitFor(() => expect(sel).toHaveValue('BBB-GB~fiat:USD'));
  });

  it('falls back to the first pair when the selected pair leaves the board', async () => {
    mount();
    const sel = await picker();
    fireEvent.change(sel, { target: { value: 'BBB-GB~fiat:USD' } });
    await waitFor(() => expect(sel).toHaveValue('BBB-GB~fiat:USD'));

    board = { pairs: [XLM, AAA] };
    await qc.refetchQueries({ queryKey: ['/v1/divergence'], exact: true });

    await waitFor(() => expect(sel).toHaveValue('native~fiat:USD'));
    expect(
      await screen.findByTestId('line-chart', undefined, { timeout: 5000 }),
    ).toBeInTheDocument();
  });

  it('keeps the last good chart when a refresh fails', async () => {
    mount();
    expect(
      await screen.findByTestId('line-chart', undefined, { timeout: 5000 }),
    ).toHaveAttribute('data-lines', 'coingecko');

    seriesFails = true;
    await qc.refetchQueries({
      queryKey: ['/v1/divergence/series', 'native~fiat:USD', 7],
      exact: true,
    });

    expect(await screen.findByText(/Could not refresh/)).toBeInTheDocument();
    expect(screen.getByTestId('line-chart')).toBeInTheDocument();
    expect(
      screen.queryByText(/history is unavailable right now/),
    ).not.toBeInTheDocument();
  });

  it('shows the unavailable text when the first load fails', async () => {
    seriesFails = true;
    mount();
    expect(
      await screen.findByText(/history is unavailable right now/, undefined, {
        timeout: 5000,
      }),
    ).toBeInTheDocument();
    expect(screen.queryByTestId('line-chart')).not.toBeInTheDocument();
  });

  it('places the chart panel before the oracle board, multiples and table', async () => {
    mount();
    await picker();
    const h = (re: RegExp) => screen.getByRole('heading', { name: re });
    const chart = h(/^Δ% history/);
    const later = [
      screen.getByTestId('oracle-slot'),
      await screen.findByRole('heading', { name: /Widest gaps/ }),
      h(/Divergence board/),
    ];
    for (const el of later) {
      expect(
        chart.compareDocumentPosition(el) & Node.DOCUMENT_POSITION_FOLLOWING,
      ).toBeTruthy();
    }
    // Heading levels stay flat under the page title: no skipped level.
    expect(chart.tagName).toBe('H2');
  });

  it('renders lines for the live response shape', async () => {
    mount();
    const chart = await screen.findByTestId('line-chart', undefined, {
      timeout: 5000,
    });
    expect(chart).toHaveAttribute('data-lines', 'coingecko');
    expect(chart).toHaveAttribute('data-points', '3');
    // Multi-series mode with an empty single-series array is the contract
    // LineChart renders from.
    expect(chart).toHaveAttribute('data-single', '0');
  });
});

describe('referenceLines time axis', () => {
  it('drops duplicate seconds and sorts, so setData never throws', () => {
    const ref = (d: string) => [
      { reference: 'chainlink' as const, ref_price: '1', delta_pct: d },
    ];
    const lines = referenceLines([
      { t: '2026-09-02T00:30:00Z', our_price: '1', references: ref('2') },
      { t: '2026-09-02T00:00:00Z', our_price: '1', references: ref('1') },
      { t: '2026-09-02T00:30:00Z', our_price: '1', references: ref('3') },
    ]);
    expect(lines[0].data.map((p) => p.value)).toEqual([1, 3]);
    const times = lines[0].data.map((p) => p.time);
    expect(times).toEqual([...times].sort((a, b) => a - b));
  });
});
