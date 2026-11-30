import { render, screen } from '@testing-library/react';
import { describe, expect, it } from 'vitest';

import { FaceValuePanel } from './RWAFaceValuePanel';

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
