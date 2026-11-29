import Link from 'next/link';

import { asExample } from '@/api/client';
import { Panel } from '@/components/reveal';
import {
  incidentDate,
  incidentHref,
  type ProtocolIncident,
} from '@/lib/protocolIncidents';

/** One line per incident on an affected pool or contract page; nothing when there are none. */
export function IncidentNotice({
  incidents,
}: {
  incidents: ProtocolIncident[];
}) {
  if (incidents.length === 0) return null;
  return (
    <div
      data-testid="incident-notice"
      className="border-warn-300 bg-warn-50 text-warn-900 space-y-1 rounded-lg border px-4 py-3 text-sm"
    >
      {incidents.map((inc) => (
        <p key={inc.id}>
          Affected by the{' '}
          <Link href={incidentHref(inc.id)} className="font-medium underline">
            {inc.title}
          </Link>{' '}
          on {incidentDate(inc.date)}.
        </p>
      ))}
    </div>
  );
}

/** The incidents block on a protocol page; nothing when the protocol has none. */
export function IncidentsPanel({
  protocol,
  incidents,
}: {
  protocol: string;
  incidents: ProtocolIncident[];
}) {
  if (incidents.length === 0) return null;
  return (
    <Panel
      headingLevel={2}
      title="Incidents"
      source={asExample('/v1/protocol-incidents', { protocol })}
    >
      <ul className="space-y-1">
        {incidents.map((inc) => (
          <li key={inc.id} className="flex flex-wrap items-baseline gap-x-3">
            <span className="text-ink-muted w-24 shrink-0 text-xs">
              {incidentDate(inc.date)}
            </span>
            <Link
              href={incidentHref(inc.id)}
              className="text-brand-600 hover:underline"
            >
              {inc.title}
            </Link>
          </li>
        ))}
      </ul>
    </Panel>
  );
}
