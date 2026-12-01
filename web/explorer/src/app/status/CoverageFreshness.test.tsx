import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { cleanup, render, screen } from '@testing-library/react';

import { LiveLagCell, liveLagNowSeconds } from './CoverageFreshness';

const NOW = new Date('2026-12-01T12:00:00Z');
const builtAgo = (s: number) =>
  new Date(NOW.getTime() - s * 1000).toISOString();

describe('liveLagNowSeconds', () => {
  beforeEach(() => {
    vi.useFakeTimers();
    vi.setSystemTime(NOW);
  });
  afterEach(() => vi.useRealTimers());

  it('reads the served lag unchanged within the serving delays (45 s)', () => {
    for (const age of [0, 20, 44, 45]) {
      expect(liveLagNowSeconds(10, builtAgo(age), false)).toBe(10);
    }
  });

  it('never lets a healthy served lag cross the 15 s yellow line within the grace', () => {
    for (const served of [3, 10]) {
      for (let age = 0; age <= 45; age += 5) {
        expect(liveLagNowSeconds(served, builtAgo(age), false)).toBeLessThan(
          15,
        );
      }
    }
  });

  it('adds only the age beyond the grace', () => {
    expect(liveLagNowSeconds(10, builtAgo(60), false)).toBe(25);
    expect(liveLagNowSeconds(10, builtAgo(600), false)).toBe(10 + 555);
  });

  it('is never negative or fractional for a build time ahead of the clock', () => {
    expect(liveLagNowSeconds(0, builtAgo(-5), false)).toBe(0);
    expect(liveLagNowSeconds(2.9, builtAgo(0), false)).toBe(2);
  });

  it('is unmeasured when the lag is absent, the snapshot is stale or the build time is unknown', () => {
    expect(liveLagNowSeconds(undefined, builtAgo(0), false)).toBeNull();
    expect(liveLagNowSeconds(4, builtAgo(0), true)).toBeNull();
    expect(liveLagNowSeconds(4, '', false)).toBeNull();
  });
});

describe('LiveLagCell', () => {
  const cell = (lagS: number | null, snapshotAgeS?: number) => {
    render(
      <table>
        <tbody>
          <tr>
            <LiveLagCell lagS={lagS} snapshotAgeS={snapshotAgeS} />
          </tr>
        </tbody>
      </table>,
    );
    return screen.getByRole('cell');
  };

  it('keeps a healthy lag neutral, warns at 15 s and flags red at 60 s', () => {
    expect(cell(14).className).not.toMatch(/warn-700|bad-700/);
  });

  it('warns from 15 s', () => {
    expect(cell(15).className).toMatch(/text-warn-700/);
  });

  it('flags red from 60 s', () => {
    expect(cell(60).className).toMatch(/text-bad-700/);
  });

  it('names the snapshot age in the title only once it exceeds the grace', () => {
    expect(cell(4, 44).title).not.toMatch(/As of/);
    cleanup();
    expect(cell(4, 600).title).toMatch(/As of 10m ago\./);
  });

  it('renders unmeasured as a dash', () => {
    const c = cell(null);
    expect(c.textContent).toBe('—');
    expect(c.title).toBe('Not measured.');
  });
});
