import { protocolMeta } from '@/app/protocols/registry';
import { truncateMiddle } from '@/lib/format';

export interface PoolMeta {
  protocol: 'blend' | 'blnt';
  /** Curated name; absent when none is known, so the on-chain name shows. */
  name?: string;
  note?: string;
  deployedAt?: string;
  initiator?: string;
}

// Curated annotations for every lending mainnet contract we track, keyed by
// contract id. Blend rows: docs/operations/wasm-audits/blend.md (Phase 4 walk).
export const LENDING_POOL_META: Record<string, PoolMeta> = {
  CAQQR5SWBXKIGZKPBZDH3KM5GQ5GUTPKB7JAFCINLZBC5WXPJKRG3IM7: {
    protocol: 'blend',
    name: 'Backstop V2',
    note: 'Backstops every pool from Pool Factory V2, permanently. Its BLND-USDC Comet pool was drained in the Comet pool exploit of 25 August 2026, and its reward zone is empty.',
    deployedAt: '2025-04-14',
    initiator: 'GAX2VVWVHU5YQY5J3NJBXKHI3FFKZN54BE6GRJCWSIKSBZTQWJJNJMPC',
  },
  CDSYOAVXFY7SM5S64IZPPPYB4GVGGLMQVFREPSQQEZVIWXX5R23G4QSU: {
    protocol: 'blend',
    name: 'Pool Factory V2',
    note: 'Spawns new isolated lending-pool contracts. Each user-facing pool (with its own reserves and risk parameters) is a child of this factory.',
    deployedAt: '2025-04-14',
    initiator: 'GAX2VVWVHU5YQY5J3NJBXKHI3FFKZN54BE6GRJCWSIKSBZTQWJJNJMPC',
  },
  CAJJZSGMMM3PD7N33TAPHGBUGTB43OC73HVIK2L2G6BNGGGYOSSYBXBD: {
    protocol: 'blend',
    name: 'Pool #1 (genesis)',
    note: 'First pool deployed by the Pool Factory V2, ~4 minutes after the factory itself. Initiator overlaps with the protocol team — likely a reference/genesis pool.',
    deployedAt: '2025-04-14',
    initiator: 'GAX2VVWVHU5YQY5J3NJBXKHI3FFKZN54BE6GRJCWSIKSBZTQWJJNJMPC',
  },
  CBNR7PYFY775UG7W37B4OJG2OBBUKLFW6VIBHFDKKLR2HECPRMRZMDK3: {
    protocol: 'blend',
    deployedAt: '2025-04-15',
    initiator: 'GBCAS7XIGDRZY4BMABJMGGW7J3YTITRRV5BTEMFQE5ZZSSVWHHX2ZSS4',
  },
  CCCCIQSDILITHMM7PBSLVDT5MISSY7R26MNZXCX4H7J5JQ5FPIYOGYFS: {
    protocol: 'blend',
    name: 'YieldBlox',
    deployedAt: '2025-04-17',
    initiator: 'GBCAS7XIGDRZY4BMABJMGGW7J3YTITRRV5BTEMFQE5ZZSSVWHHX2ZSS4',
  },
  CB4OFHAY2TAEYUVPOJS36S657C6NYMSIFUNCCA5AHYT46Y5XUID3O2ED: {
    protocol: 'blend',
    deployedAt: '2025-05-01',
    initiator: 'GBIWJGAOSFC4KUPHXM573TKTWHMI7VW7D4GCHYZYH243Q6HVBV7ORBIT',
  },
  CAE7QVOMBLZ53CDRGK3UNRRHG5EZ5NQA7HHTFASEMYBWHG6MDFZTYHXC: {
    protocol: 'blend',
    deployedAt: '2025-05-01',
    initiator: 'GBIWJGAOSFC4KUPHXM573TKTWHMI7VW7D4GCHYZYH243Q6HVBV7ORBIT',
  },
  CBYOBT7ZCCLQCBUYYIABZLSEGDPEUWXCUXQTZYOG3YBDR7U357D5ZIRF: {
    protocol: 'blend',
    deployedAt: '2025-07-13',
    initiator: 'GCCI7K6QU6FVVIXWSLKRPTBKJCFBLEJKPTZMP27A2KL37N4ZL3OCM3GI',
  },
  CALRF5I2OCJCU577R6MZBCY5IIXNMAAG6PNMN7GUKEYIXBJCJN2FJRVI: {
    protocol: 'blend',
    deployedAt: '2025-11-22',
    initiator: 'GDH3FRHOOWXYXEASH43N2VOVFOPJSVJF3EQFSLBLJYFPHOUAF4N4AETH',
  },
  CADR6Q2UOCDJAGXMAB2E6SRT35STLZ2IGLZUCXJQG7TC2LNKCU5RTQVY: {
    protocol: 'blend',
    deployedAt: '2025-11-25',
    initiator: 'GDH3FRHOOWXYXEASH43N2VOVFOPJSVJF3EQFSLBLJYFPHOUAF4N4AETH',
  },
  CDMAVJPFXPADND3YRL4BSM3AKZWCTFMX27GLLXCML3PD62HEQS5FPVAI: {
    protocol: 'blend',
    deployedAt: '2025-11-25',
    initiator: 'GDH3FRHOOWXYXEASH43N2VOVFOPJSVJF3EQFSLBLJYFPHOUAF4N4AETH',
  },
  // The tenth Pool Factory V2 child (docs/protocols/blend.md).
  CDZVHCO7LDUJZSME3PJPJXAKT7F6W5IXSOXTJ2QEK3Y2X2CDUREBUMUY: {
    protocol: 'blend',
  },
  CCS4AZ5ORM6VLLPJTJUFRNXWBMHOO3L5WHHRPL2ZMILE35ZDMQFHOQMJ: {
    protocol: 'blend',
    name: 'Backstop v2.1',
    note: 'The v2.1 deployment’s backstop: the audited V2 backstop code, holding LP shares of the new BLND-USDC Comet pool. Its emissions are credited but unfunded: it holds no BLND.',
    deployedAt: '2026-09-30',
  },
  CACUXRNBUFV7BFPKUDLVJFQI6H7EHHNSJPOFJSCWJCYUUYMORM6C63AL: {
    protocol: 'blend',
    name: 'Pool Factory v2.1',
    note: 'The audited V2 pool factory, redeployed; every pool it creates is backstopped by Backstop v2.1. Pools from the V2 factory keep Backstop V2.',
    deployedAt: '2026-09-30',
  },
  CBAKAZUEJBAFA2DCGBRS2WKJT3FNIMJBHTFL76AY7XMAVEINQNNIQWAO: {
    protocol: 'blend',
    name: 'Fixed v2.1',
    note: 'The one pool deployed by Pool Factory v2.1, backstopped by Backstop v2.1.',
    deployedAt: '2026-09-30',
  },

  CACSQWCMKG45TUHCQ3LXHOB7YEEJH4W376ZHQPXH2IZ3TE4NJHFZMCY7: {
    protocol: 'blnt',
    name: 'BLNT Fixed pool',
  },
  CAUTPSQDAJEUV5XEU3EXFVYRGDJLEJGVTFJCFZCSPTDCREAMZ573VF4D: {
    protocol: 'blnt',
    name: 'BLNT Yield pool',
  },
  CAKLFWAHB2RIYRBSPUL6EH43AIQ5ILBEM7HTMWYSJRL7PHZQ676KMCV5: {
    protocol: 'blnt',
    name: 'BLNT Pool Factory',
  },
  CAHCUKBPTW5DR5RNXOHCTJD5U76A6EEZXYZAQFRQEEQRXQ3CRUZ6Z3MO: {
    protocol: 'blnt',
    name: 'BLNT Backstop',
  },
};

export interface ProtocolDisplay {
  slug: string;
  name: string;
  website?: string;
}

/** Display name and links for a row's `protocol`; null when it is absent or not in the registry. */
export function lendingProtocol(
  protocol: string | null | undefined,
): ProtocolDisplay | null {
  const meta = protocol ? protocolMeta(protocol) : undefined;
  if (!meta) return null;
  return { slug: meta.name, name: meta.label, website: meta.links?.website };
}

/** Curated protocol first, else the listing row's `protocol` field. */
export function poolProtocol(
  pool: string,
  rowProtocol?: string | null,
): ProtocolDisplay | null {
  return lendingProtocol(LENDING_POOL_META[pool]?.protocol ?? rowProtocol);
}

export interface PoolDisplayName {
  text: string;
  /** The text is the deployer's unverified on-chain name, not a curated one. */
  onChain: boolean;
  /** text, plus the short id when it is an on-chain name; for charts and aria labels. */
  label: string;
}

/** Tooltip for a name that came from the pool's own storage. */
export const ON_CHAIN_NAME_TITLE =
  'On-chain name set by the deployer; not verified';

/** Words an on-chain name may not start with: they would pass it off as the protocol's own or as vetted. */
const RESERVED_NAME_PREFIXES = [
  'blend',
  'blnt',
  'backstop',
  'verified',
  'official',
];

const normalizeName = (s: string) =>
  s.normalize('NFKC').toLowerCase().replace(/\s+/g, ' ').trim();

const curatedNames = new Set(
  Object.values(LENDING_POOL_META).flatMap((m) =>
    m.name ? [normalizeName(m.name)] : [],
  ),
);

// Exact and prefix matches only; look-alike scripts are left to the visible marker and id.
function impersonates(name: string): boolean {
  const n = normalizeName(name);
  return (
    curatedNames.has(n) || RESERVED_NAME_PREFIXES.some((w) => n.startsWith(w))
  );
}

/**
 * A pool's name: curated, else the API's sanitised on-chain `name` unless it
 * impersonates a curated or protocol name, else "<Protocol> pool <short id>".
 * The on-chain name is untrusted text: render it as a React text child only.
 */
export function poolDisplayName(
  pool: string,
  apiName?: string | null,
  rowProtocol?: string | null,
): PoolDisplayName {
  const curated = LENDING_POOL_META[pool]?.name;
  if (curated) return { text: curated, onChain: false, label: curated };
  const short = truncateMiddle(pool, 4, 4);
  const onChain = apiName?.trim();
  if (onChain && !impersonates(onChain)) {
    return { text: onChain, onChain: true, label: `${onChain} ${short}` };
  }
  const protocol = poolProtocol(pool, rowProtocol)?.name ?? 'Lending';
  const text = `${protocol} pool ${short}`;
  return { text, onChain: false, label: text };
}
