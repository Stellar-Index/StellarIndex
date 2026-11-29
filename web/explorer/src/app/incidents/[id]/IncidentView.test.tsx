import { describe, expect, it } from 'vitest';
import { render, screen, within } from '@testing-library/react';

import {
  incidentsForContract,
  incidentsForProtocol,
  loadProtocolIncident,
  loadProtocolIncidents,
  type ProtocolIncident,
} from '@/lib/protocolIncidents';
import { IncidentNotice, IncidentsPanel } from '../IncidentLinks';
import { IncidentView } from './IncidentView';

const YIELDBLOX = '2026-02-22-yieldblox-pool-oracle-exploit';
const COMET = '2026-08-25-comet-pool-exploit';

function record(id: string): ProtocolIncident {
  const inc = loadProtocolIncident(id);
  if (!inc) throw new Error(`no record ${id}`);
  return inc;
}

describe('protocol incident loader', () => {
  it('reads the records the API embeds, newest first', () => {
    expect(loadProtocolIncidents().map((i) => i.id)).toEqual([
      COMET,
      YIELDBLOX,
    ]);
  });

  it('filters by protocol and by affected contract', () => {
    expect(incidentsForProtocol('comet').map((i) => i.id)).toEqual([COMET]);
    expect(incidentsForProtocol('blend')).toHaveLength(2);
    expect(
      incidentsForContract(
        'CCCCIQSDILITHMM7PBSLVDT5MISSY7R26MNZXCX4H7J5JQ5FPIYOGYFS',
      ).map((i) => i.id),
    ).toEqual([YIELDBLOX]);
  });
});

describe('IncidentView', () => {
  it('headlines proved token amounts and labels every dollar figure an estimate with its basis', () => {
    const inc = record(YIELDBLOX);
    const { container } = render(<IncidentView incident={inc} />);
    const lead = within(
      screen.getByRole('heading', { name: 'What moved' }).closest('section')!,
    );
    expect(lead.getByText(/61\.25M XLM/)).toBeTruthy();
    expect(lead.getByText(/4\.39M Comet BLND:USDC pool LP/)).toBeTruthy();

    const estimates = container.querySelectorAll('[data-testid="estimate"]');
    expect(estimates.length).toBeGreaterThan(0);
    for (const e of estimates) {
      expect(e.textContent).toMatch(/^estimate about \$/);
      expect(e.textContent).toMatch(/\(.+\)$/);
    }
    // The headline value itself never carries a dollar sign.
    for (const f of inc.figures.filter((x) => x.headline)) {
      expect(f.basis).toBe('proved_onchain');
    }
  });

  it('renders an exact figure without "at least"', () => {
    render(<IncidentView incident={record(YIELDBLOX)} />);
    expect(screen.getByText(/162,378 USDC/).textContent).not.toMatch(
      /at least/,
    );
  });

  it('marks a lower bound and names what it leaves out', () => {
    const inc = record(YIELDBLOX);
    const bounded = {
      ...inc,
      figures: inc.figures.map((f) =>
        f.key === 'collateral_purchase_usdc'
          ? { ...f, lower_bound: true, excludes: 'a test exclusion' }
          : f,
      ),
    };
    render(<IncidentView incident={bounded} />);
    expect(screen.getByText(/at least 162,378 USDC/)).toBeTruthy();
    expect(screen.getByText(/Excludes a test exclusion/)).toBeTruthy();
  });

  it('links each timeline step to our own transaction page', () => {
    const inc = record(COMET);
    render(<IncidentView incident={inc} />);
    for (const e of inc.timeline) {
      const link = screen.getByTitle(e.tx_hash) as HTMLAnchorElement;
      expect(link.getAttribute('href')).toBe(`/transactions/${e.tx_hash}/`);
    }
  });

  it('puts outbound links only in the References footer', () => {
    for (const id of [YIELDBLOX, COMET]) {
      const inc = record(id);
      const { container, unmount } = render(<IncidentView incident={inc} />);
      const footer = container.querySelector('[data-testid="references"]')!;
      const outbound = [...container.querySelectorAll('a[href]')].filter((a) =>
        /^https?:/.test(a.getAttribute('href')!),
      );
      expect(outbound).toHaveLength(inc.references.length);
      for (const a of outbound) expect(footer.contains(a)).toBe(true);
      unmount();
    }
  });

  it('names affected contracts and links them to our pages', () => {
    render(<IncidentView incident={record(YIELDBLOX)} />);
    expect(
      screen.getByRole('link', { name: 'YieldBlox pool' }).getAttribute('href'),
    ).toBe(
      '/lending/CCCCIQSDILITHMM7PBSLVDT5MISSY7R26MNZXCX4H7J5JQ5FPIYOGYFS/',
    );
    expect(
      screen
        .getByRole('link', { name: 'Reflector DEX feed' })
        .getAttribute('href'),
    ).toBe(
      '/contracts/CALI2BYU2JE6WVRUFYTS6MSBNEHGJ35P4AVCZYF3B6QOE3QKOB2PLE6M/',
    );
  });
});

describe('incident links', () => {
  it('shows a notice on an affected pool and nothing elsewhere', () => {
    const { container, rerender } = render(
      <IncidentNotice
        incidents={incidentsForContract(
          'CCCCIQSDILITHMM7PBSLVDT5MISSY7R26MNZXCX4H7J5JQ5FPIYOGYFS',
        )}
      />,
    );
    expect(container.textContent).toBe(
      'Affected by the YieldBlox pool oracle exploit on 22 Feb 2026.',
    );
    expect(screen.getByRole('link').getAttribute('href')).toBe(
      `/incidents/${YIELDBLOX}/`,
    );
    rerender(<IncidentNotice incidents={[]} />);
    expect(container.innerHTML).toBe('');
  });

  it('lists a protocol’s incidents newest first', () => {
    render(
      <IncidentsPanel
        protocol="blend"
        incidents={incidentsForProtocol('blend')}
      />,
    );
    expect(
      screen
        .getAllByRole('link')
        .filter((a) => a.getAttribute('href')?.startsWith('/incidents/'))
        .map((a) => a.textContent),
    ).toEqual(['Comet pool exploit', 'YieldBlox pool oracle exploit']);
  });
});
