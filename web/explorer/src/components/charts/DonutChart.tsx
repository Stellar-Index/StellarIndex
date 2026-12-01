'use client';

import Link from 'next/link';

import { cn } from '@/lib/cn';
import { ratioPct, sumDecimalStrings } from '@/lib/format';

export type DonutSlice = {
  label: string;
  /**
   * Stable React key; defaults to `label`. Pass the full canonical id
   * wherever two entries can share a label — two assets with one code.
   */
  id?: string;
  value: number;
  /**
   * Exact fixed-point decimal string backing `value` (any consistent
   * unit — dollars, cents, base units), for the legend/tooltip allocation
   * percentage (ADR-0003). When every slice supplies one, the total and
   * each percentage are computed exactly via `sumDecimalStrings` /
   * `ratioPct` instead of dividing the float `value`s. `value` still
   * drives the arc geometry, which is presentation only.
   */
  decimal?: string | null;
  /** Optional internal link for the legend row. */
  href?: string;
  /** Optional explicit color; otherwise drawn from the palette. */
  color?: string;
};

// Categorical palette — distinct hues tuned for the dark canvas (brighter /
// more saturated than mid-tones so segments read against near-black). Used for
// composition breakdowns (reserves, source classes, protocol mix). Exported so
// companion charts (e.g. the bridge per-chain lines) can keep one entity on
// one hue across a donut + line pairing; the final slot is the neutral
// tail for "Others"/unknown buckets.
export const CATEGORICAL_PALETTE = [
  'var(--color-chart-1)',
  'var(--color-chart-2)',
  'var(--color-chart-3)',
  'var(--color-chart-4)',
  'var(--color-chart-5)',
  'var(--color-chart-6)',
  'var(--color-chart-7)',
  'var(--color-chart-8)',
  'var(--color-chart-9)',
  'var(--color-chart-tail)',
];

// Fixed precision; Number() folds "-0.000" into 0.
const coord = (n: number) => String(Number(n.toFixed(3)));

/**
 * DonutChart — a crisp SVG donut for categorical breakdowns (the "pie"
 * complement to the time-series lightweight-charts). Segments are drawn
 * as open stroked arcs (sharp at any size, radial edges), with a
 * center total and a clickable legend. Slices are rendered largest-first;
 * pass pre-sorted data or let it sort by value.
 */
export function DonutChart({
  data,
  size = 160,
  thickness = 22,
  centerLabel,
  centerSub,
  formatValue = (n) => n.toLocaleString('en-US'),
  className,
}: {
  data: DonutSlice[];
  size?: number;
  thickness?: number;
  centerLabel?: string;
  centerSub?: string;
  formatValue?: (n: number) => string;
  className?: string;
}) {
  const slices = [...data]
    .filter((s) => Number.isFinite(s.value) && s.value > 0)
    .sort((a, b) => b.value - a.value);
  const total = slices.reduce((sum, s) => sum + s.value, 0);
  // Exact total for the legend/tooltip percentage — only when every slice
  // carries the decimal string; a mixed set falls back to the float ratio.
  const exactTotal = slices.every((s) => s.decimal != null)
    ? sumDecimalStrings(slices.map((s) => s.decimal))
    : null;

  if (slices.length === 0 || total <= 0) {
    return (
      <div className={cn('text-ink-muted text-sm', className)}>
        No composition data to chart.
      </div>
    );
  }

  const r = (size - thickness) / 2;
  const cx = size / 2;
  const cy = size / 2;

  // Boundary i is the cumulative fraction before slice i; the last boundary
  // reuses the first point so the ring closes on exactly the start coordinate.
  const pointAt = (f: number) => {
    const a = 2 * Math.PI * f;
    return `${coord(cx + r * Math.sin(a))} ${coord(cy - r * Math.cos(a))}`;
  };
  const boundaries: string[] = [];
  let running = 0;
  for (const s of slices) {
    boundaries.push(pointAt(running));
    running += s.value / total;
  }
  boundaries.push(boundaries[0]);

  const segs = slices.map((s, i) => {
    const frac = s.value / total;
    return {
      ...s,
      color: s.color ?? CATEGORICAL_PALETTE[i % CATEGORICAL_PALETTE.length],
      frac,
      arc: `M ${boundaries[i]} A ${coord(r)} ${coord(r)} 0 ${frac > 0.5 ? 1 : 0} 1 ${boundaries[i + 1]}`,
      pct:
        exactTotal != null
          ? (ratioPct(s.decimal, exactTotal) ?? frac * 100)
          : frac * 100,
    };
  });

  return (
    <div
      className={cn('flex flex-wrap items-center gap-x-6 gap-y-3', className)}
    >
      <svg
        width={size}
        height={size}
        viewBox={`0 0 ${size} ${size}`}
        role="img"
        aria-label={`Composition donut: ${segs
          .map((s) => `${s.label} ${s.pct.toFixed(1)}%`)
          .join(', ')}`}
        className="shrink-0"
      >
        {/* track */}
        <circle
          cx={cx}
          cy={cy}
          r={r}
          fill="none"
          stroke="rgba(148,163,184,0.18)"
          strokeWidth={thickness}
        />
        {segs.map((s) => {
          const key = s.id ?? s.label;
          const title = (
            <title>{`${s.label}: ${formatValue(s.value)} (${s.pct.toFixed(1)}%)`}</title>
          );
          // An arc cannot span a full turn, so a lone slice is a plain ring.
          return segs.length === 1 ? (
            <circle
              key={key}
              cx={cx}
              cy={cy}
              r={r}
              fill="none"
              stroke={s.color}
              strokeWidth={thickness}
            >
              {title}
            </circle>
          ) : (
            <path
              key={key}
              d={s.arc}
              fill="none"
              stroke={s.color}
              strokeWidth={thickness}
              strokeLinecap="butt"
            >
              {title}
            </path>
          );
        })}
        {centerLabel && (
          <text
            x={cx}
            y={centerSub ? cy - 2 : cy + 4}
            textAnchor="middle"
            className="fill-ink font-semibold"
            style={{ fontSize: 18, fontFamily: 'var(--font-sans)' }}
          >
            {centerLabel}
          </text>
        )}
        {centerSub && (
          <text
            x={cx}
            y={cy + 14}
            textAnchor="middle"
            className="fill-ink-muted"
            style={{ fontSize: 10, fontFamily: 'var(--font-sans)' }}
          >
            {centerSub}
          </text>
        )}
      </svg>

      <ul className="min-w-0 grow basis-56 space-y-1.5 text-sm">
        {segs.map((s) => {
          const row = (
            <span className="flex items-center gap-2">
              <span
                aria-hidden
                className="h-2.5 w-2.5 shrink-0 rounded-xs"
                style={{ backgroundColor: s.color }}
              />
              <span className="text-ink-body min-w-0 flex-1 truncate">
                {s.label}
              </span>
              <span className="text-ink font-mono tabular-nums">
                {formatValue(s.value)}
              </span>
              <span className="text-ink-muted w-12 text-right font-mono tabular-nums">
                {s.pct.toFixed(1)}%
              </span>
            </span>
          );
          return (
            <li key={s.id ?? s.label}>
              {s.href ? (
                <Link
                  href={s.href}
                  className="hover:bg-surface-muted hover:text-brand-600 -mx-1 block rounded-sm px-1 transition-colors"
                >
                  {row}
                </Link>
              ) : (
                <span className="-mx-1 block px-1">{row}</span>
              )}
            </li>
          );
        })}
      </ul>
    </div>
  );
}
