// Build-time loader for the protocol-incident records in
// `internal/protocolincidents/data/*.json`, the same files the API embeds
// and serves at /v1/protocol-incidents. The Go package validates them
// (asset identity, proved versus estimate, tx hashes, links only in
// references); this loader only refuses a file missing the fields the pages
// read, so a malformed record fails the build instead of rendering blank.

import { readFileSync, readdirSync } from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';

import type { components } from '@/api/types';
import { CURRENT_NETWORK } from '@/lib/networks';

export type ProtocolIncident = components['schemas']['ProtocolIncident'];
export type IncidentFigure = components['schemas']['ProtocolIncidentFigure'];

const MODULE_DIR = path.dirname(fileURLToPath(import.meta.url));
const REPO_ROOT = path.resolve(MODULE_DIR, '..', '..', '..', '..');
const DATA_DIR = path.join(REPO_ROOT, 'internal', 'protocolincidents', 'data');

const REQUIRED: readonly (keyof ProtocolIncident)[] = [
  'id',
  'title',
  'date',
  'protocols',
  'mechanism',
  'window',
  'affected',
  'timeline',
  'figures',
  'references',
];

export function loadProtocolIncidentsFrom(dir: string): ProtocolIncident[] {
  const out = readdirSync(dir)
    .filter((f) => f.endsWith('.json'))
    .map((f) => {
      const rec = JSON.parse(
        readFileSync(path.join(dir, f), 'utf8'),
      ) as ProtocolIncident;
      const missing = REQUIRED.filter((k) => rec[k] === undefined);
      if (missing.length > 0) {
        throw new Error(`${f}: missing ${missing.join(', ')}`);
      }
      return rec;
    });
  return out.sort((a, b) =>
    b.window.first_close_time.localeCompare(a.window.first_close_time),
  );
}

let cache: ProtocolIncident[] | null = null;

function allRecords(): ProtocolIncident[] {
  cache ??= loadProtocolIncidentsFrom(DATA_DIR);
  return cache;
}

/** Every record's id on every network, so a static export never has a dynamic route with no params. */
export function protocolIncidentIds(): string[] {
  return allRecords().map((i) => i.id);
}

/** Every record, newest first; none off mainnet, since they name mainnet contracts. */
export function loadProtocolIncidents(): ProtocolIncident[] {
  return CURRENT_NETWORK.id === 'mainnet' ? allRecords() : [];
}

export function loadProtocolIncident(id: string): ProtocolIncident | null {
  return loadProtocolIncidents().find((i) => i.id === id) ?? null;
}

export function incidentsForProtocol(name: string): ProtocolIncident[] {
  return loadProtocolIncidents().filter((i) => i.protocols.includes(name));
}

export function incidentsForContract(contract: string): ProtocolIncident[] {
  return loadProtocolIncidents().filter((i) =>
    i.affected.some((a) => a.contract === contract),
  );
}

export function incidentHref(id: string): string {
  return `/incidents/${encodeURIComponent(id)}/`;
}

/** "22 Feb 2026" from a YYYY-MM-DD UTC day. */
export function incidentDate(day: string): string {
  return new Date(`${day}T00:00:00Z`).toLocaleDateString('en-GB', {
    day: 'numeric',
    month: 'short',
    year: 'numeric',
    timeZone: 'UTC',
  });
}
