import { describe, it, expect } from 'vitest';
import { render, screen } from '@testing-library/react';

import { DonutChart } from './DonutChart';
import { ratioPct, sumDecimalStrings } from '@/lib/format';

const ARC = /^M (\S+) (\S+) A (\S+) (\S+) 0 ([01]) 1 (\S+) (\S+)$/;

function arcs(container: HTMLElement) {
  return Array.from(container.querySelectorAll('svg path')).map((p) => {
    const m = ARC.exec(p.getAttribute('d') ?? '');
    if (!m) throw new Error(`not an arc: ${p.getAttribute('d')}`);
    return { start: `${m[1]} ${m[2]}`, large: m[5], end: `${m[6]} ${m[7]}` };
  });
}

describe('DonutChart geometry', () => {
  const values = [56.8, 22.7, 15.2, 2.0, 1.9, 0.9, 0.5];
  const data = values.map((v, i) => ({ label: `S${i}`, value: v }));

  it('draws each slice as an open arc, never a dashed circle', () => {
    const { container } = render(<DonutChart data={data} />);
    expect(arcs(container)).toHaveLength(7);
    // Only the track remains a circle, and it carries no dash pattern.
    const circles = container.querySelectorAll('svg circle');
    expect(circles).toHaveLength(1);
    expect(container.querySelector('[stroke-dasharray]')).toBeNull();
  });

  it('starts and ends at the top point and chains slices on shared endpoints', () => {
    const { container } = render(
      <DonutChart data={data} size={160} thickness={22} />,
    );
    const a = arcs(container);
    expect(a[0].start).toBe('80 11');
    expect(a[6].end).toBe(a[0].start);
    for (let i = 1; i < a.length; i++) expect(a[i].start).toBe(a[i - 1].end);
  });

  it('sets the large-arc flag only for the slice sweeping past 180 degrees', () => {
    const { container } = render(<DonutChart data={data} />);
    expect(arcs(container).map((x) => x.large)).toEqual([
      '1',
      '0',
      '0',
      '0',
      '0',
      '0',
      '0',
    ]);
  });

  it('renders a lone slice as a full ring', () => {
    const { container } = render(
      <DonutChart data={[{ label: 'All', value: 5 }]} />,
    );
    expect(container.querySelectorAll('svg path')).toHaveLength(0);
    expect(container.querySelectorAll('svg circle')).toHaveLength(2);
  });

  it('filters zero, negative and non-finite values and keeps legend percentages', () => {
    const { container } = render(
      <DonutChart
        data={[
          { label: 'A', value: 3 },
          { label: 'B', value: 1 },
          { label: 'Z', value: 0 },
          { label: 'N', value: -2 },
          { label: 'I', value: Infinity },
          { label: 'X', value: NaN },
        ]}
      />,
    );
    expect(arcs(container)).toHaveLength(2);
    expect(screen.getByText('75.0%')).toBeTruthy();
    expect(screen.getByText('25.0%')).toBeTruthy();
  });
});

describe('DonutChart exact allocation percentage', () => {
  it('agrees with ratioPct (the table math) for decimal inputs above 2^53', () => {
    // Neither is exactly representable as a double (ADR-0003) — a float
    // legend % would silently diverge from what a table cell computes
    // via ratioPct for the same wire values.
    const a = '9007199254740993'; // 2^53 + 1
    const b = '12345678901234567';
    const total = sumDecimalStrings([a, b])!;
    const expectedPctA = ratioPct(a, total, 1)!;
    const expectedPctB = ratioPct(b, total, 1)!;

    render(
      <DonutChart
        data={[
          { label: 'Alpha', value: Number(a), decimal: a },
          { label: 'Beta', value: Number(b), decimal: b },
        ]}
      />,
    );

    const label = screen.getByRole('img').getAttribute('aria-label') ?? '';
    expect(label).toContain(`Alpha ${expectedPctA.toFixed(1)}%`);
    expect(label).toContain(`Beta ${expectedPctB.toFixed(1)}%`);
  });

  it('falls back to the float ratio when any slice omits the decimal string', () => {
    render(
      <DonutChart
        data={[
          { label: 'Alpha', value: 3 },
          { label: 'Beta', value: 1 },
        ]}
      />,
    );
    const label = screen.getByRole('img').getAttribute('aria-label') ?? '';
    expect(label).toContain('Alpha 75.0%');
    expect(label).toContain('Beta 25.0%');
  });
});
