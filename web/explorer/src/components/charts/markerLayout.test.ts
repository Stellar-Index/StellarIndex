import { describe, expect, it } from 'vitest';

import { layoutMarkers } from './markerLayout';

const DAY = 86_400;
const T0 = Date.UTC(2026, 0, 1) / 1000;
const mk = (i: number, x: number | null) => ({
  time: T0 + i * DAY,
  label: `protocol v${25 + i}`,
  short: `v${25 + i}`,
  x,
});

const overlaps = (
  a: { left: number; width: number },
  b: { left: number; width: number },
) => a.left < b.left + b.width && b.left < a.left + a.width;

describe('layoutMarkers', () => {
  it('keeps well-spaced labels on the first row, centred on their rule', () => {
    const out = layoutMarkers([mk(0, 100), mk(1, 300), mk(2, 500)], 800);
    expect(out.map((m) => m.row)).toEqual([0, 0, 0]);
    for (const m of out) {
      expect(Math.abs(m.left + m.width / 2 - m.x)).toBeLessThanOrEqual(1);
    }
  });

  it('staggers close labels onto the second row instead of overprinting', () => {
    const out = layoutMarkers([mk(0, 700), mk(1, 715), mk(2, 760)], 800);
    expect(out.map((m) => m.row)).toEqual([0, 1, 0]);
    const shown = out.filter((m) => m.row >= 0);
    for (const a of shown) {
      for (const b of shown) {
        if (a !== b && a.row === b.row) expect(overlaps(a, b)).toBe(false);
      }
    }
  });

  it('drops the label, not the rule, when no row has room', () => {
    const out = layoutMarkers([mk(0, 400), mk(1, 404), mk(2, 408)], 800);
    expect(out).toHaveLength(3);
    expect(out.map((m) => m.row)).toEqual([0, 1, -1]);
    expect(out[2].x).toBe(408);
  });

  it('keeps edge labels inside the pane', () => {
    const out = layoutMarkers([mk(0, 2), mk(1, 798)], 800);
    expect(out[0].left).toBe(0);
    expect(out[1].left + out[1].width).toBeLessThanOrEqual(800);
  });

  it('skips markers outside the plotted range and orders by position', () => {
    const out = layoutMarkers(
      [mk(2, 600), mk(0, null), mk(1, 200), mk(3, 900)],
      800,
    );
    expect(out.map((m) => m.text)).toEqual(['v26', 'v27']);
  });

  it('titles a label with its full name and UTC day', () => {
    expect(layoutMarkers([mk(0, 100)], 800)[0].title).toBe(
      'protocol v25 · 2026-01-01',
    );
  });
});
