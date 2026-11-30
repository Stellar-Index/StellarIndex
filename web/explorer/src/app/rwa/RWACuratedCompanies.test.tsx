import { render, screen } from '@testing-library/react';
import { describe, expect, it } from 'vitest';

import type { components } from '@/api/types';
import { CuratedCompanies, FaceValuePanel } from './RWACuratedCompanies';

type Published = components['schemas']['RWACuratedPublished'];

const PUBLISHED: Published = {
  total_usd: '4004795860.00',
  as_of: '2025-08-31',
  executed_at: '2026-09-17T04:58:12Z',
  by_subclass: [],
  series: [],
  source: 'dune query 6961845 / 6961847 / 6961846',
  sources: [
    {
      series: 'by_company',
      query_id: 6961846,
      label: 'dune query 6961846',
      url: 'https://dune.com/queries/6961846',
    },
  ],
  by_company_executed_at: '2026-09-17T04:58:12Z',
  by_company: [
    {
      company: 'Spiko',
      value_usd: '1605012345.68',
      match: 'matched',
      match_reason: 'reviewed',
      verified: {
        assets: 9,
        assets_unvalued: 1,
        value_usd: '395200000.00',
        lower_bound: true,
      },
    },
    {
      company: 'Ondo',
      value_usd: '535600000.00',
      match: 'matched',
      match_reason: 'reviewed',
      verified: { assets: 0, assets_unvalued: 0, lower_bound: false },
    },
    {
      company: 'Realiz',
      value_usd: '558900000.00',
      match: 'unmatched',
      match_reason: 'no reviewed row',
    },
  ],
};

describe('CuratedCompanies', () => {
  it('sets each curator figure beside the verified one, a floor marked, an unmatched company left unmatched', () => {
    render(<CuratedCompanies published={PUBLISHED} month="August 2025" />);
    expect(
      screen.getByText('By company, as the curator publishes it'),
    ).toBeInTheDocument();
    expect(screen.getByText('Published for August 2025')).toBeInTheDocument();
    expect(screen.getByText('$1.61B')).toBeInTheDocument();
    expect(screen.getByText('≥ $395.2M')).toBeInTheDocument();
    // Matched but absent from the verified set: said, never "$0".
    expect(screen.getByText('none in the verified set')).toBeInTheDocument();
    expect(screen.getByText('unmatched')).toBeInTheDocument();
    expect(screen.queryByText('$0')).not.toBeInTheDocument();
    expect(
      screen.getByText(/dune query 6961846 \(dune\.com\/queries\/6961846\)/),
    ).toBeInTheDocument();
    expect(screen.queryByText('Stale')).not.toBeInTheDocument();
  });

  it('names why the split is missing and flags a stale one', () => {
    const { rerender } = render(
      <CuratedCompanies
        published={{
          ...PUBLISHED,
          by_company: [],
          by_company_unavailable: 'not_run_within_7d',
        }}
        month="August 2025"
      />,
    );
    expect(screen.getByText(/has not run in 7 days/)).toBeInTheDocument();
    expect(screen.queryByRole('table')).not.toBeInTheDocument();

    rerender(
      <CuratedCompanies
        published={{ ...PUBLISHED, by_company_stale: true }}
        month="August 2025"
      />,
    );
    expect(screen.getByText('Stale')).toBeInTheDocument();
  });
});

describe('FaceValuePanel', () => {
  it('shows the face-value total under its own label, never as verified', () => {
    render(
      <FaceValuePanel
        faceValue={{
          label: 'face value, unverified',
          in_verified_total: false,
          assets: 3,
          lower_bound: true,
          excluded: [],
          basis: 'The unit is the issuer’s own declaration.',
          by_currency: [
            { currency: 'EUR', amount: '1', assets: 1, lower_bound: false },
            {
              currency: 'USD',
              amount: '123456789012.3956789',
              assets: 2,
              lower_bound: true,
            },
          ],
        }}
      />,
    );
    expect(screen.getByText('Face value, unverified')).toBeInTheDocument();
    expect(
      screen.getByText('Not part of the verified total'),
    ).toBeInTheDocument();
    expect(screen.getByText('≥ 123.46B USD')).toBeInTheDocument();
    expect(screen.getByText('1 EUR')).toBeInTheDocument();
  });

  it('names what the total left out, even when nothing was summed', () => {
    render(
      <FaceValuePanel
        faceValue={{
          label: 'face value, unverified',
          in_verified_total: false,
          assets: 0,
          lower_bound: true,
          excluded: [
            { reason: 'decimals_mismatch', assets: 2 },
            { reason: 'membership_truncated', assets: 1 },
          ],
          basis: 'b',
          by_currency: [],
        }}
      />,
    );
    expect(screen.getByText(/2 × decimals mismatch/)).toBeInTheDocument();
    expect(screen.getByText(/capped or unread source/)).toBeInTheDocument();
    expect(screen.queryByRole('table')).not.toBeInTheDocument();
  });

  it('renders nothing when no member qualifies', () => {
    const { container } = render(<FaceValuePanel faceValue={undefined} />);
    expect(container).toBeEmptyDOMElement();
  });
});
