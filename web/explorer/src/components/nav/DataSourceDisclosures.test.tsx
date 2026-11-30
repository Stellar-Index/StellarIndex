import { beforeEach, describe, expect, it, vi } from 'vitest';
import {
  act,
  cleanup,
  fireEvent,
  render,
  screen,
} from '@testing-library/react';

vi.mock('@/api/client', async () => {
  const actual =
    await vi.importActual<typeof import('@/api/client')>('@/api/client');
  return { ...actual, apiGet: vi.fn() };
});

import { apiGet } from '@/api/client';
import { DataSourceDisclosures } from './DataSourceDisclosures';

function sourcesListing(names: string[]) {
  vi.mocked(apiGet).mockResolvedValue({
    data: names.map((name) => ({ name })),
  });
}

function openDialog() {
  render(<DataSourceDisclosures />);
  fireEvent.click(
    screen.getByRole('button', { name: 'Data Source Disclosures' }),
  );
  return screen.getByRole('dialog', { name: 'Data source disclosures' });
}

describe('DataSourceDisclosures', () => {
  beforeEach(() => sourcesListing(['ecb', 'massive']));

  it('opens a dialog carrying the CoinGecko and ECB credits, and closes on Escape', () => {
    render(<DataSourceDisclosures />);
    expect(screen.queryByRole('dialog')).toBeNull();
    fireEvent.click(
      screen.getByRole('button', { name: 'Data Source Disclosures' }),
    );
    const dialog = screen.getByRole('dialog', {
      name: 'Data source disclosures',
    });
    expect(dialog).toHaveTextContent('Price data powered by CoinGecko.');
    expect(dialog).toHaveTextContent(
      'Source: ECB euro foreign exchange reference rates.',
    );
    fireEvent.keyDown(document, { key: 'Escape' });
    expect(screen.queryByRole('dialog')).toBeNull();
  });

  // The daily reference-rate feed is credited only once the API lists it,
  // which it does from the deployment's switch; before it the list is
  // unchanged.
  it('credits Frankfurter only when the API lists it', async () => {
    const before = openDialog();
    await vi.waitFor(() => expect(apiGet).toHaveBeenCalledWith('/v1/sources'));
    await act(() => vi.mocked(apiGet).mock.results[0].value);
    expect(before).toHaveTextContent('Fiat exchange rates.');
    expect(before).not.toHaveTextContent('Frankfurter');
    cleanup();

    sourcesListing(['ecb', 'frankfurter', 'massive']);
    const after = openDialog();
    expect(await screen.findByText('Frankfurter')).toBeTruthy();
    expect(after).toHaveTextContent('Daily central-bank reference rates');
  });
});
