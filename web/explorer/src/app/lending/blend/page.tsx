import { IncidentsPanel } from '@/app/incidents/IncidentLinks';
import { incidentsForProtocol } from '@/lib/protocolIncidents';
import {
  LendingProtocolPage,
  lendingProtocolMetadata,
} from '../LendingProtocolPage';

export const metadata = lendingProtocolMetadata('blend');

export default function BlendLendingPage() {
  return (
    <LendingProtocolPage
      protocol="blend"
      incidents={
        <IncidentsPanel
          protocol="blend"
          incidents={incidentsForProtocol('blend')}
        />
      }
    />
  );
}
