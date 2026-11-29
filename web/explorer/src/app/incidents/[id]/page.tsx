import type { Metadata } from 'next';
import { notFound } from 'next/navigation';

import { Container } from '@/components/ui';
import {
  incidentDate,
  loadProtocolIncident,
  protocolIncidentIds,
} from '@/lib/protocolIncidents';
import { IncidentView } from './IncidentView';

// One static page per record in internal/protocolincidents/data, read at
// build time; the set is bounded, so unknown ids 404.
export const dynamic = 'error';
export const dynamicParams = false;

export function generateStaticParams() {
  return protocolIncidentIds().map((id) => ({ id }));
}

type Params = Promise<{ id: string }>;

export async function generateMetadata({
  params,
}: {
  params: Params;
}): Promise<Metadata> {
  const { id } = await params;
  const inc = loadProtocolIncident(id);
  if (!inc) return { title: 'Incident not found' };
  return {
    title: `${inc.title}, ${incidentDate(inc.date)}`,
    description: inc.mechanism,
    alternates: { canonical: `/incidents/${encodeURIComponent(id)}` },
  };
}

export default async function ProtocolIncidentPage({
  params,
}: {
  params: Params;
}) {
  const { id } = await params;
  const inc = loadProtocolIncident(id);
  // Off mainnet every record is withheld: they name mainnet contracts.
  if (!inc) notFound();
  return (
    <Container className="space-y-6 py-8">
      <IncidentView incident={inc} />
    </Container>
  );
}
