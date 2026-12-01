'use client';

import { useId, useState } from 'react';
import { Check, Info } from 'lucide-react';

import {
  formatDurationShort,
  formatRelative,
  formatRelativeLong,
} from '@/lib/format';

export const VERIFIED_INFO =
  "Every source's history is re-checked for gaps on a schedule (every 30 minutes; every 6 hours for the largest), and its completeness verdict is recomputed daily. A tick means the last verdict found the history complete and both checks are on schedule. Hover a tick for the exact times. This is not how old the data is — see Live lag.";

export const LIVE_LAG_INFO =
  "How far behind the latest ledger our processing of this source is: the time since the close of the newest ledger we have processed for it, as of the last refresh (every 15 s). A caught-up source reads a few seconds, because a ledger closes about every 5 s; a quiet source reads the same, since every ledger up to the tip has been read. It is not the time since the source's last event. '—' means it could not be measured.";

// InfoTip — an (i) button that shows a short explanation on hover, focus or
// tap, and hides it when the pointer or focus leaves. Click only opens: a tap
// focuses first, so a toggle would close what the focus just opened.
export function InfoTip({ label, text }: { label: string; text: string }) {
  const [open, setOpen] = useState(false);
  const id = useId();
  return (
    <span
      className="relative inline-flex align-middle"
      onMouseEnter={() => setOpen(true)}
      onMouseLeave={() => setOpen(false)}
    >
      <button
        type="button"
        aria-label={`About ${label}`}
        aria-expanded={open}
        aria-controls={id}
        className="text-ink-faint hover:text-ink-body focus-visible:ring-brand-500 ml-1 rounded-full focus-visible:ring-2 focus-visible:outline-none"
        onClick={() => setOpen(true)}
        onFocus={() => setOpen(true)}
        onBlur={() => setOpen(false)}
      >
        <Info className="h-3.5 w-3.5" aria-hidden="true" />
      </button>
      <span
        id={id}
        role="tooltip"
        hidden={!open}
        className="border-line bg-surface text-ink-body absolute top-full right-0 z-10 mt-1 w-64 rounded-md border p-2 text-left text-xs font-normal tracking-normal whitespace-normal normal-case shadow-md"
      >
        {text}
      </span>
    </span>
  );
}

// "2026-11-30 10:12 UTC": the exact time behind a relative label.
function exactUTC(iso: string): string {
  return `${new Date(iso).toISOString().slice(0, 16).replace('T', ' ')} UTC`;
}

export interface VerifiedState {
  scanAt?: string;
  verdictAt?: string;
  cadenceS: number;
  scanStale: boolean;
  verdictStale: boolean;
  /** The served-axis verdict (completeness_complete). */
  complete: boolean;
}

function verifiedTitle(s: VerifiedState): string {
  const scan = s.scanAt
    ? `Gap check ${exactUTC(s.scanAt)} (${formatRelative(s.scanAt)}; every ${formatDurationShort(s.cadenceS)}).`
    : 'Gap check has not run yet.';
  const verdict = s.verdictAt
    ? ` Completeness verdict ${exactUTC(s.verdictAt)} (${formatRelative(s.verdictAt)}; daily).`
    : ' No completeness verdict yet.';
  return scan + verdict;
}

// VerifiedCell — a tick asserts the served-axis completeness verdict is
// complete AND neither the gap check nor the verdict is overdue. An overdue
// check is shown as a warning with its time, never behind a tick.
export function VerifiedCell(s: VerifiedState) {
  const title = verifiedTitle(s);
  const base = 'tnum px-3 py-2 text-right';
  if (!s.scanAt) {
    return (
      <td className={`${base} text-ink-muted`} title={title}>
        —
      </td>
    );
  }
  if (s.scanStale || s.verdictStale) {
    const label =
      s.scanStale || !s.verdictAt
        ? `last checked ${formatRelative(s.scanAt)}`
        : `verdict ${formatRelative(s.verdictAt)}`;
    return (
      <td className={`${base} text-warn-700`} title={title}>
        overdue · {label}
      </td>
    );
  }
  if (!s.complete) {
    return (
      <td className={`${base} text-ink-muted`} title={title}>
        pending
      </td>
    );
  }
  return (
    <td className={base} title={title}>
      <span
        role="img"
        aria-label={`Verified, last checked ${formatRelativeLong(s.scanAt)}`}
        className="text-ok-700 inline-flex"
      >
        <Check className="h-4 w-4" aria-hidden="true" />
      </span>
    </td>
  );
}

// The page polls the snapshot every INGESTION_POLL_MS.
export const INGESTION_POLL_MS = 15_000;
// Mirrors ingestionSnapshotCadence in internal/api/v1/diagnostics_ingestion.go.
const SNAPSHOT_REFRESH_MS = 15_000;
// Mirrors the s-maxage of the endpoint's Cache-Control header.
const SNAPSHOT_CACHE_MS = 15_000;
// A snapshot is legitimately this old when rendered (refresh + shared cache +
// poll), so within it the served lag stands as a timestamped measurement;
// only age beyond it counts as a missed refresh.
const SNAPSHOT_GRACE_S =
  (SNAPSHOT_REFRESH_MS + SNAPSHOT_CACHE_MS + INGESTION_POLL_MS) / 1000;

// liveLagSnapshotAgeSeconds is how old the snapshot is; null when its build
// time is unknown.
export function liveLagSnapshotAgeSeconds(builtAt: string): number | null {
  const t = new Date(builtAt).getTime();
  return Number.isNaN(t) ? null : Math.max(0, (Date.now() - t) / 1000);
}

// liveLagNowSeconds is the served lag plus however much older the snapshot is
// than one refresh interval, so a frozen feed or missed refreshes cannot keep
// a source looking healthy. Null when unmeasured, the snapshot is flagged
// stale, or its build time is unknown.
export function liveLagNowSeconds(
  lagS: number | undefined,
  builtAt: string,
  stale: boolean,
): number | null {
  const ageS = liveLagSnapshotAgeSeconds(builtAt);
  if (stale || lagS == null || ageS == null) return null;
  return Math.floor(lagS + Math.max(0, ageS - SNAPSHOT_GRACE_S));
}

export function LiveLagCell({
  lagS,
  from,
  snapshotAgeS,
}: {
  lagS: number | null;
  from?: 'projector' | 'ingest';
  snapshotAgeS?: number | null;
}) {
  const asOf =
    snapshotAgeS != null && snapshotAgeS > SNAPSHOT_GRACE_S
      ? ` As of ${formatDurationShort(snapshotAgeS)} ago.`
      : '';
  const tone =
    lagS == null || lagS < 15
      ? 'text-ink-muted'
      : lagS < 60
        ? 'text-warn-700'
        : 'text-bad-700';
  return (
    <td
      className={`tnum px-3 py-2 text-right ${tone}`}
      title={
        lagS == null
          ? 'Not measured.'
          : (from === 'ingest'
              ? 'Written in the ingest pass; lag of the ingest cursor.'
              : 'Lag of this source’s projector cursor.') + asOf
      }
    >
      {lagS == null ? '—' : formatDurationShort(lagS)}
    </td>
  );
}
