'use client';

import Link from 'next/link';
import type { ReactNode } from 'react';
import { useQuery } from '@tanstack/react-query';

import { Panel } from '@/components/reveal';
import { RWAHistoryPanel } from './RWAHistoryPanel';
import { RWAPremiumPanel } from './RWAPremiumPanel';
import { PremiumBars, ShareBars } from './RWACharts';
import { CuratedCompanies, FaceValuePanel } from './RWACuratedCompanies';
import { apiGet, asExample } from '@/api/client';
import type { Envelope } from '@/api/client';
import { useAssets } from '@/api/hooks';
import type { components } from '@/api/types';
import {
  formatCompactUnits,
  formatReadable,
  formatOraclePrice,
  formatPremiumPct,
  formatRelative,
  formatRelativeLong,
  subtractDecimalStrings,
} from '@/lib/format';
import { hasDirectoryScamFlag } from '@/lib/directory-tags';
import { assetHref } from '@/lib/fiat-slugs';
import { truncateMiddle } from '@/components/ui/Mono';
import { SUPPLY_FLOOR_HINT, VOLUME_FLOOR_HINT } from '@/lib/supplyFloor';
import {
  provenanceFromBasis,
  provenanceQualifier,
  type PriceBasis,
} from '@/app/assets/[slug]/priceProvenance';
import {
  Badge,
  Callout,
  EmptyState,
  Skeleton,
  Stat,
  StatCell,
  StatGrid,
  TBody,
  LinkRow,
  TR,
  Table,
  Td,
  Th,
  THead,
} from '@/components/ui';

type Schemas = components['schemas'];
type RWAAssetsView = Schemas['RWAAssetsView'];
type RWAAsset = Schemas['RWAAsset'];

const ENDPOINT = '/v1/rwa/assets';

/**
 * Why a valuation is not a number, in the words the surface uses. The
 * table renders the reason in place of the figure — never a dash on its
 * own, and never a zero, because a reader cannot tell a withheld
 * valuation from a worthless asset when both render as "$0.00".
 */
const VALUATION_REASON: Record<string, string> = {
  withheld_issuer_flagged:
    'Withheld — the issuer carries a scam-class directory flag, so no price or market cap is published for it anywhere on this site.',
  withheld_issuer_unchecked:
    'Withheld — the issuer could not be checked against the scam directory just now, so no price or market cap is shown until that check answers.',
  price_unmeasured:
    'Not measured — the market-depth check did not answer, so whether a servable price exists is unknown right now.',
  unpriced:
    'No served USD price — either the market produced none, or it is too thin to aggregate and the price is withheld.',
  withheld_low_liquidity:
    'Withheld — a price exists but its liquidity is below the floor at which a market cap would mean anything.',
  supply_unavailable:
    'A price exists but no circulating-supply reading does, so no market cap can be computed.',
  market_cap_withheld:
    'A price and a circulating supply both exist, but the market cap is withheld — for example on a derived or thin price, or a code that collides with a verified ticker. The API names the reason.',
  decimals_unavailable:
    "A price and a supply both exist, but this contract's own declared decimal scale does not, so there is no exponent to divide the supply by.",
};

/**
 * Why an asset is in the RWA set, in the words the surface uses. A basis
 * is admission evidence, not a valuation: an oracle feed for the code can
 * exist while the row stays unpriced (an underlying, or a fund NAV), so the
 * prose never says "priced by". Keyed on the server's `basis` enum (seven
 * values across the classic and contract arms).
 */
const BASIS_PROSE: Record<string, string> = {
  oracle_rwa_feed: 'an independent oracle publishes a feed for this code',
  sep1_isin_declaration: 'declared by the issuer under a registered ISIN',
  sep1_isin_vetted:
    'named by the issuer under a registered ISIN, transcribed and reviewed by hand',
  third_party_curated:
    'listed by a named third-party curator, not an attestation or a feed',
  curated_contract_instrument:
    'bound by a curated in-repo entry to a named real-world instrument',
  contract_oracle_rwa_feed:
    "an independent oracle publishes a feed for the contract's declared symbol",
};
const BASIS_PROSE_FALLBACK =
  'an independent oracle publishes a feed for this code';

/**
 * Why a premium or discount is not a number. Same rule as the valuation
 * column above it: the cell renders the reason, never a dash on its own
 * and never a zero — "0.00%" reads as "trades at par", which is a
 * finding, and a comparison that was never made is not that finding.
 */
const PREMIUM_REASON: Record<string, string> = {
  withheld_issuer_unchecked:
    'Withheld — the issuer could not be checked against the scam directory just now. Until that check answers it is treated as flagged, and no valuation is published for it.',
  withheld_issuer_flagged:
    'Withheld — the issuer carries a scam-class directory flag. No valuation is published for it, including an independent one: handing an impersonator the real instrument’s value would be a larger claim than the one the flag suppressed.',
  reference_not_bound:
    'This exact (code, issuer) is not one of the pairs bound to an oracle feed. A code alone is not an identity — anyone can issue a token under an instrument’s ticker — so no valuation of that instrument is attached to it.',
  reference_isin_mismatch:
    'The ISIN the issuer declares for this token contradicts the share class its constant NAV was verified against — either this token is bound to a different class, or the class it names is bound to another token. No valuation is published until the binding is re-verified: the row would otherwise name one security and be valued as another.',
  source_excluded:
    'Withheld — the operator has excluded the source of the oracle or fund-NAV reading this token would be valued at, so no valuation is published from it until the exclusion is lifted.',
  no_reference_feed:
    'This token is bound to an oracle feed, but no oracle is currently publishing that instrument.',
  reference_unavailable:
    'The oracle reading, or for a token no oracle feed covers the listing directory, could not be fetched or had nothing fresh, so nothing is known either way. This is an outage, not a statement that no valuation exists.',
  reference_expired:
    'The bound feed’s most recent reading is older than a week, so it is no longer treated as current.',
  reference_not_instrument_scoped:
    'An oracle prices an instrument of this name, but it prices an off-chain quantity in its own unit — a troy ounce of spot metal, one fund share — not one token. Their ratio would be a unit conversion, not a premium.',
  reference_not_usd_denominated:
    'The oracle’s value for this instrument is denominated in the reserve asset it is a claim on, not in dollars, so it is a ratio rather than a price. It is not converted here.',
  no_market_price:
    'An independent valuation exists, but no Stellar market price does, so there is nothing to compare it against.',
  market_price_not_observed:
    'The price on this row is a declared peg or a derived rate rather than a market observation. Measuring a premium against it would report the issuer’s own claim as a market finding.',
  reference_not_positive:
    'The oracle published a non-positive value, which cannot be a denominator.',
  market_outside_band:
    'The market price is more than three times, or under a third of, the oracle’s value — far enough off that it is treated as a bad print rather than a premium. The premium history refuses the same days.',
};

/**
 * Why there is no reference-priced valuation.
 *
 * The shared refusals are taken VERBATIM from PREMIUM_REASON rather
 * than reworded, because the server assigns one string to both fields
 * and two paraphrases of it on one page would read as two findings.
 * Only the two reasons that belong to the valuation alone are added.
 */
const REFERENCE_VALUE_REASON: Record<string, string> = {
  ...PREMIUM_REASON,
  reference_contract_not_bound:
    'This token is issued by a contract, and no reviewed binding ties its address to an oracle feed. The only available join is the symbol the contract declares about itself, and pricing a token by a self-declared ticker is exactly what this page refuses to do with a code.',
  supply_unavailable:
    'An independent valuation of the instrument exists, but no circulating-supply reading does, so there is no float to value.',
  reference_not_positive:
    'The oracle published a non-positive value. Multiplying a supply by it would produce a figure the oracle never claimed.',
};

/**
 * The membership requirements, phrased for a reader rather than a
 * consumer. The server serves its own machine-readable list; this is
 * the same rule in prose, kept beside the numbers instead of behind a
 * link, because the rule is what makes the numbers mean anything.
 */
const REQUIREMENT_PROSE = [
  'A classic asset with both a code and an issuer account. A code alone identifies nothing on Stellar — anyone can issue a token called USTRY.',
  'The issuer publishes a SEP-1 file at the domain its account names on chain, describing this exact asset under its own address.',
  'An independent directory recognises that issuing account, and has not flagged it.',
  'The asset is a real-world instrument — either the issuer declares the class, or an independent oracle publishes a net-asset-value feed for it.',
];

const REFUSAL_PROSE: Record<string, string> = {
  not_a_classic_asset: 'Not identified by a (code, issuer) pair',
  no_issuer_bound_sep1_entry:
    'No SEP-1 entry the issuer published about itself',
  issuer_scam_flagged: 'Issuer flagged by the independent directory',
  issuer_not_independently_recognised: 'Issuer recognised by nobody but itself',
  no_real_world_instrument_basis: 'Declares no real-world instrument',
};

/**
 * The funnel vocabulary in prose. A set this small invites "is that
 * all?", and the refusal tally alone cannot answer it: it counts only
 * the candidates that reached the definition, while most of the
 * population never gets that far. These are the stages that remove it.
 */
const FUNNEL_STAGE_PROSE: Record<string, string> = {
  issuers_with_home_domain: 'Issuers publishing a domain',
  issuers_with_sep1_attestation: 'Whose stellar.toml has been fetched',
  issuers_declaring_currencies: 'Declaring at least one asset',
  sep1_currency_entries: 'Asset declarations published',
  issuer_bound_entries: 'Declarations about the issuer’s own assets',
  candidate_assets_evaluated: 'Put to the four requirements',
  assets_admitted: 'Admitted',
  assets_served: 'Served above',
  curated_directory_entries: 'Addresses in the independent directory',
  directory_contract_addresses: 'Of those, token contracts',
  directory_recognised_contracts: 'Named as issuing or custodying value',
  contract_candidates_evaluated: 'Put to the four requirements',
  contract_assets_admitted: 'Admitted',
  contract_assets_served: 'Served above',
  directory_recognised_issuing_accounts:
    'Recognised issuers we hold no token for',
  assets_served_all_arms: 'Assets served above, both kinds',
  assets_reference_valued: 'Whose backing an independent oracle prices',
};

const FUNNEL_DROP_PROSE: Record<string, string> = {
  sep1_attestation_never_fetched: 'stellar.toml not fetched yet',
  // The one above counts issuers nothing has TRIED to fetch; this one
  // counts domains that were reached and served nothing usable. They
  // read alike as bare counts and are opposite findings, so the labels
  // have to keep them apart on the page too.
  domain_served_no_sep1_attestation: 'Domain served no stellar.toml',
  sep1_attestation_stale: 'stellar.toml not re-fetched in 30 days',
  sep1_payload_unreadable: 'Fetched file would not parse',
  sep1_declares_no_currencies: 'Declares no assets',
  entry_declares_no_asset_code: 'Names no asset code',
  entry_declares_no_issuer: 'Names no issuer',
  entry_declares_another_issuer: 'Declares somebody else’s asset',
  duplicate_declaration_of_the_same_asset: 'Same asset declared twice',
  over_issuer_cap: 'Beyond the per-rebuild issuer cap',
  admitted_but_never_observed_on_chain: 'Never observed on chain',
  issuer_asset_page_truncated: 'Issuers whose asset list was not read in full',
  directory_entry_names_an_account:
    'Names an entity, not a token contract we can value',
  contract_scam_flagged: 'Contract flagged by the independent directory',
  contract_named_without_issuing_tag:
    'Named, but as infrastructure rather than an issuer',
  no_real_world_instrument_basis_for_contract:
    'Declares no real-world instrument',
  contract_is_classic_member_sac: 'Contract form of an asset already counted',
  duplicate_directory_entry_for_contract: 'Same contract named twice',
  over_contract_scan_cap: 'Beyond the per-rebuild contract cap',
  // The valuation arm's drops are the statuses the rows carry, so the
  // labels here are the short form of the same reasons the table cells
  // spell out in full.
  withheld_issuer_flagged: 'Issuer flagged, so no valuation of any kind',
  withheld_issuer_unchecked: 'Issuer check did not answer, so no valuation',
  reference_unavailable: 'The oracle or listing-directory read did not answer',
  reference_contract_not_bound: 'No oracle feed bound to this contract',
  reference_not_instrument_scoped: 'The feed prices an ounce, not a token',
  reference_not_bound: 'No oracle feed bound to this (code, issuer)',
  reference_isin_mismatch: 'Declared ISIN contradicts the constant-NAV binding',
  source_excluded: 'The operator excluded the reading’s source',
  reference_not_usd_denominated: 'The feed is quoted in a reserve asset',
  no_reference_feed: 'Bound, but no oracle is publishing it',
  reference_expired: 'The feed has been silent for over a week',
  reference_outside_listing_bound: 'The value is 3x away from the listing price',
  reference_uncorroborated: 'No listing price to check the feed against',
  reference_not_positive: 'The oracle published a non-positive value',
  supply_unavailable: 'No circulating-supply reading',
  ...REFUSAL_PROSE,
};

/**
 * The two arms, and why there are two. An asset qualifies under one or
 * the other and never both, and the populations they narrow do not
 * overlap — so the counts reconcile within an arm and nowhere across
 * the boundary between them.
 */
const ARM_PROSE: Record<string, { title: string; lede: string }> = {
  classic: {
    title: 'Assets with an issuer account',
    lede: 'Every issuer that could publish a SEP-1 file, narrowed to the assets served.',
  },
  contract: {
    title: 'Tokens issued by a contract',
    lede: 'A separate population. A contract token has no issuer account for a SEP-1 file to describe, so the independent directory naming the exact contract takes that requirement’s place — and it is a harder thing to forge, not an easier one.',
  },
  valuation: {
    title: 'Whose backing is independently priced',
    lede: 'Not a membership narrowing — every asset here is already in the set. It continues past the served rows to say which of them an independent oracle prices the backing of, and why each of the others is not priced. Nothing in it admits or refuses an asset.',
  },
};

/** The valuation arm's copy once the reference total mixes provenances. */
const MIXED_VALUATION_ARM_PROSE = {
  title: 'Whose backing is valued by a published reference',
  lede: 'Not a membership narrowing — every asset here is already in the set. It continues past the served rows to say which of them carry a published reference valuation of their backing, and why each of the others does not. Nothing in it admits or refuses an asset.',
};

function armProse(
  arm: string,
  provenances: ReferenceProvenances,
): { title: string; lede: string } | undefined {
  if (arm === 'valuation' && !oracleOnly(provenances)) {
    return MIXED_VALUATION_ARM_PROSE;
  }
  return ARM_PROSE[arm];
}

/** Who can move a number, in the page's voice. */
const FUNNEL_ACTOR_PROSE: Record<string, string> = {
  operator: 'ours to fix',
  issuer: 'the issuer’s to fix',
  definition: 'the rule working',
};

const UNIT_PROSE: Record<string, string> = {
  issuer_accounts: 'issuers',
  sep1_currency_declarations: 'declarations',
  assets: 'assets',
  directory_addresses: 'addresses',
  contracts: 'contracts',
};

// The envelope, not just `data`: its flags say when a read behind the
// set did not answer, which an unwrapped payload cannot.
function useRWAAssets() {
  return useQuery<Envelope<RWAAssetsView>>({
    queryKey: [ENDPOINT],
    queryFn: () => apiGet<Envelope<RWAAssetsView>>(ENDPOINT),
    staleTime: 60_000,
    placeholderData: (prev) => prev,
  });
}

const utc = (iso: string) => `${iso.slice(0, 16).replace('T', ' ')} UTC`;

/**
 * What the API said about its own answer. `degraded` never reaches the
 * body (it is a cache header), so the page reads the three signals that
 * do: the stale flag, a failed rebuild, and a census that did not answer.
 */
function Availability({
  stale,
  unavailable,
  membership,
}: {
  stale: boolean;
  unavailable: boolean;
  membership: RWAAssetsView['membership'];
}) {
  const failedAt = membership?.stale ? membership.rebuild_failed_at : undefined;
  if (!stale && !unavailable && !failedAt) return null;
  return (
    <Callout
      tone="warn"
      title={
        unavailable
          ? 'The set of real-world assets could not be established'
          : stale
            ? 'Some reads behind this page did not answer'
            : 'This page may be out of date'
      }
    >
      {unavailable
        ? 'The reads that decide membership did not answer, so no set is shown. This is not a finding that the network holds no real-world assets. '
        : stale &&
          'Members, valuations or totals can be missing or lower than the true figure until the next build. '}
      {failedAt &&
        membership &&
        `The set of assets is as of ${utc(membership.built_at)}; the latest rebuild failed at ${utc(failedAt)}, so assets admitted or removed since then are not reflected.`}
    </Callout>
  );
}

/**
 * Money, from the served decimal string. `formatReadable` returns
 * null rather than a placeholder precisely so each surface decides what
 * absence looks like — here, absence is never a dash in a money cell.
 */
function usd(value: string | null | undefined): string | null {
  return formatReadable(value, true);
}

/** The floor marker: a glyph for the eye and words for a screen reader. */
function FloorMark() {
  return (
    <>
      <span className="text-ink-muted" aria-hidden="true">
        ≥{' '}
      </span>
      <span className="sr-only">at least </span>
    </>
  );
}

/** How many contributing rows scaled `figure` from a supply that is only a floor. */
function floorSupplies(
  assets: RWAAsset[],
  figure: (a: RWAAsset) => string | null | undefined,
): number {
  return assets.filter(
    (a) => a.circulating_supply_lower_bound && figure(a) != null,
  ).length;
}

/**
 * Why a served lower bound is one, for every cause the server ORs into the
 * flag; a "≥" with no stated reason reads as an exact total.
 */
function FloorReasons({
  unvalued,
  truncated,
  floors,
  unvaluedProse,
}: {
  unvalued: number;
  truncated: boolean;
  floors: number;
  unvaluedProse: ReactNode;
}) {
  return (
    <>
      {unvalued > 0 && unvaluedProse}
      {truncated && (
        <>
          {' '}
          The set itself may be missing members: a rebuild cap or an unanswered
          read bound it, as the basis below names.
        </>
      )}
      {floors > 0 && (
        <>
          {' '}
          {floors} contributing asset{floors === 1 ? '’s' : 's’'} circulating
          supply is only a floor — {SUPPLY_FLOOR_HINT}
        </>
      )}
      {unvalued === 0 && !truncated && floors === 0 && (
        <> The server marks this figure a lower bound.</>
      )}
    </>
  );
}

/**
 * RWAView — the /rwa data surface.
 *
 * Four states are kept distinct, the way the rest of the explorer keeps
 * them distinct: the fetch failed; the fetch succeeded and the set is
 * empty; a member has no publishable valuation; and the total itself is
 * unpublishable. None of them is allowed to render as a zero.
 */
export function RWAView() {
  const { data: env, isLoading, isError, error } = useRWAAssets();
  const data = env?.data;
  // The stablecoin arm, from the served catalogue. Its own query, so a
  // slow or failed stablecoin read degrades one tile instead of holding
  // the whole page — the real-world-asset set is a complete answer to
  // its own question without it.
  const stablecoins = useAssets('stablecoin', 100, '', undefined);

  if (isLoading && !data) return <Skeleton className="h-96 w-full" />;
  if (isError || !data) {
    return (
      <Callout tone="bad" title="Failed to load real-world assets">
        {error instanceof Error
          ? error.message
          : 'The request did not complete.'}
      </Callout>
    );
  }

  const {
    summary,
    assets,
    by_class: byClass,
    by_issuer: byIssuer,
    refused,
  } = data;
  // An empty stage list is the API's statement that the census did not
  // answer: the set is unknown, not empty.
  const unavailable = data.funnel?.stages.length === 0;
  const total = usd(summary.market_cap_usd);
  const referenceTotal = usd(summary.reference_valuation?.value_usd);

  const stableRows = stablecoins.data?.assets ?? [];
  const stableSum = sumStablecoins(stableRows);
  const stable: StablecoinTotals = {
    // Loading is not the same as unavailable, but for one tile it reads
    // the same and settles within a request — what must not happen is a
    // total published from an arm that has not answered.
    available: !stablecoins.isError && stablecoins.data != null,
    stale: stablecoins.data?.flags?.stale === true,
    ...stableSum,
  };

  return (
    <div className="space-y-6">
      <Availability
        stale={env?.flags?.stale === true}
        unavailable={unavailable}
        membership={data.membership}
      />
      <HeadlineStats
        summary={summary}
        assets={assets}
        total={total}
        referenceTotal={referenceTotal}
      />

      <SectorTotals
        summary={summary}
        stable={stable}
        provenances={summary.reference_valuation?.provenances}
      />

      {/* Everything else on this page is a snapshot. The set's whole
          claim is about real-world value on chain, and "is it growing"
          is the question a snapshot cannot answer. */}
      {byClass.length > 0 && (
        <div className="grid gap-6 lg:grid-cols-2">
          <Panel
            title="Value of backing by instrument class"
            hint="By reference valuation, not market value"
            headingLevel={2}
          >
            <ShareBars
              ariaLabel="Value of backing by instrument class, by reference valuation"
              rows={byClass.map((c) => ({
                key: c.class,
                label: CLASS_LABEL[c.class] ?? c.class,
                usd: c.reference_value_usd ?? null,
                unvalued: c.assets_reference_unvalued,
                lowerBound: c.reference_value_lower_bound,
              }))}
            />
          </Panel>
          <Panel
            title="Value of backing by issuer"
            hint="By reference valuation, not market value"
            headingLevel={2}
          >
            <ShareBars
              ariaLabel="Value of backing by issuer, by reference valuation"
              rows={byIssuer.map((i) => ({
                key: i.issuer,
                label:
                  i.name || i.home_domain || truncateMiddle(i.issuer, 6, 6),
                usd: i.reference_value_usd ?? null,
                unvalued: i.assets_reference_unvalued,
                lowerBound: i.reference_value_lower_bound,
              }))}
            />
          </Panel>
        </div>
      )}

      <RWAHistoryPanel />

      {/* And the other question a snapshot cannot answer: whether the
          market has been paying more or less than the instrument is
          worth. The premium column in the table below is one day of
          this line. */}
      <RWAPremiumPanel />

      <Panel
        title="The set"
        headingLevel={2}
        hint={`${assets.length} asset${assets.length === 1 ? '' : 's'} from ${summary.issuers} issuer${summary.issuers === 1 ? '' : 's'}`}
        source={asExample(ENDPOINT)}
        download={
          assets.length > 0
            ? {
                name: 'rwa-assets',
                columns: RWA_CSV_COLUMNS,
                rows: assets.map(rwaCsvRow),
              }
            : undefined
        }
        bodyClassName="-mx-4"
      >
        {assets.length === 0 ? (
          <EmptyState
            headingLevel={3}
            {...(unavailable
              ? {
                  title: 'The set could not be established',
                  description: summary.basis,
                }
              : {
                  title: 'No asset currently meets the definition',
                  description:
                    'An asset qualifies only when its issuer both declares the real-world anchor in its own SEP-1 file and is independently recognised. Nothing on this network clears both today — which is a statement about the evidence available, not about what issuers claim.',
                })}
          />
        ) : (
          <div className="overflow-x-auto">
            <PremiumBars assets={assets} />
            <AssetTable assets={assets} />
          </div>
        )}
      </Panel>

      {byClass.length > 0 && (
        <div className="grid gap-6 lg:grid-cols-2">
          <Panel
            title="By instrument class"
            headingLevel={2}
            bodyClassName="-mx-4"
          >
            <div className="overflow-x-auto">
              <GroupTable
                rows={byClass.map((c) => ({
                  key: c.class,
                  label: CLASS_LABEL[c.class] ?? c.class,
                  sub:
                    c.class === 'unclassified'
                      ? 'declared by an oracle feed, not by the issuer'
                      : undefined,
                  assets: c.assets,
                  unvalued: c.assets_unvalued,
                  usd: usd(c.market_cap_usd),
                  referenceUsd: usd(c.reference_value_usd),
                  referenceUnvalued: c.assets_reference_unvalued,
                  floor: c.market_cap_lower_bound === true,
                  referenceFloor: c.reference_value_lower_bound === true,
                }))}
                firstHeading="Class"
              />
            </div>
          </Panel>
          <Panel title="By issuer" headingLevel={2} bodyClassName="-mx-4">
            <div className="overflow-x-auto">
              <GroupTable
                rows={byIssuer.map((i) => ({
                  key: i.issuer,
                  label:
                    i.name || i.home_domain || truncateMiddle(i.issuer, 6, 6),
                  sub: i.name && i.home_domain ? i.home_domain : undefined,
                  assets: i.assets,
                  unvalued: i.assets_unvalued,
                  usd: usd(i.market_cap_usd),
                  referenceUsd: usd(i.reference_value_usd),
                  referenceUnvalued: i.assets_reference_unvalued,
                  floor: i.market_cap_lower_bound === true,
                  referenceFloor: i.reference_value_lower_bound === true,
                }))}
                firstHeading="Issuer"
              />
            </div>
          </Panel>
          <CuratedPanel
            curated={data.curated}
            rows={data.curated_assets ?? []}
            verifiedFloor={summary.reference_valuation?.lower_bound === true}
          />
          <FaceValuePanel faceValue={data.face_value} />
        </div>
      )}

      <DefinitionPanel
        builtAt={data.membership?.built_at}
        definition={data.definition}
        refused={refused}
        provenances={summary.reference_valuation?.provenances}
      />
      <CoveragePanel
        funnel={data.funnel}
        provenances={summary.reference_valuation?.provenances}
      />
      <UnreachedPanel entities={data.unreached_entities} />
    </div>
  );
}

/**
 * Where the population went. The set above is small; this is the only
 * place on the page that says how small a share of what it was drawn
 * from that is, and which stage removed the rest.
 *
 * Every drop names who can move it, because "nobody has fetched that
 * issuer's file yet" and "the rule refused an impersonator" are
 * opposite findings that a bare count renders identically.
 */
/**
 * The curated arm: what a named third-party curator counts, beside what
 * this index verifies, and their sum. Rendered APART from every panel
 * above it, because its rows are never in them. Three figures read
 * together so the comparison a reader came here to make — "why is your
 * number different from that dashboard's" — is one panel, not a
 * document.
 */
function CuratedPanel({
  curated,
  rows,
  verifiedFloor,
}: {
  curated?: Schemas['RWACuratedSummary'];
  rows: RWAAsset[];
  /** The verified figure repeats the reference total, which may be a floor. */
  verifiedFloor: boolean;
}) {
  if (!curated || curated.status === 'unwired') return null;
  const verifiedUsd = usd(curated.verified_value_usd);
  const verified =
    verifiedUsd != null && verifiedFloor ? `≥ ${verifiedUsd}` : verifiedUsd;
  const additional = usd(curated.additional_value_usd);
  const combined = usd(curated.combined_value_usd);
  const published = curated.published;
  const { lead, rest } = splitBasis(curated.basis);
  return (
    <Panel
      title={`As a third-party curator counts it (${curated.curator})`}
      headingLevel={2}
    >
      {curated.status === 'unavailable' ? (
        <p className="text-ink-muted text-sm">
          The curator&rsquo;s cache did not answer, or holds no row inside its
          recognition bound ({curated.census.stale} stale). Nothing is asserted
          either way.
        </p>
      ) : (
        <>
          {published && <PublishedTotals published={published} />}
          {curated.status === 'served' && (
            <div
              className={`grid gap-4 sm:grid-cols-3 ${published ? 'mt-4' : ''}`}
            >
              <StatCell>
                <div className="text-ink-muted text-[11px] font-medium tracking-wider uppercase">
                  Verified by this index
                </div>
                <div className="tnum text-ink mt-1 text-2xl font-semibold tracking-tight">
                  {verified ?? '—'}
                </div>
                <div className="text-ink-muted mt-0.5 text-xs">
                  the value-of-backing figure above
                </div>
              </StatCell>
              <StatCell>
                <div className="text-ink-muted text-[11px] font-medium tracking-wider uppercase">
                  Counted by the curator, not verified here
                </div>
                <div className="tnum text-ink mt-1 text-2xl font-semibold tracking-tight">
                  {additional != null && curated.additional_value_lower_bound
                    ? `≥ ${additional}`
                    : (additional ?? '—')}
                </div>
                <div className="text-ink-muted mt-0.5 text-xs">
                  {curated.assets - curated.also_verified} row
                  {curated.assets - curated.also_verified === 1 ? '' : 's'} the
                  verified set does not carry, at the curator&rsquo;s own price
                </div>
              </StatCell>
              <StatCell>
                <div className="text-ink-muted text-[11px] font-medium tracking-wider uppercase">
                  Combined, the way the curator counts
                </div>
                <div className="tnum text-ink mt-1 text-2xl font-semibold tracking-tight">
                  {combined != null && curated.combined_value_lower_bound
                    ? `≥ ${combined}`
                    : (combined ?? '—')}
                </div>
                <div className="text-ink-muted mt-0.5 text-xs">
                  published for comparison, not vouched for
                </div>
              </StatCell>
            </div>
          )}
          {lead && (
            <p className="text-ink-muted mt-3 text-xs leading-relaxed">
              {lead}
            </p>
          )}
          {rest && (
            <BasisDisclosure label="What this arm is, in full" text={rest} />
          )}
          {curated.status === 'served' && rows.length > 0 && (
            <div className="-mx-4 mt-4">
              <Table>
                <THead>
                  <TR>
                    <Th>Contract</Th>
                    <Th>Curator&rsquo;s label</Th>
                    <Th>Curator&rsquo;s class</Th>
                    <Th align="right">Curator&rsquo;s price</Th>
                    <Th align="right">Value at that price</Th>
                    <Th>In the verified set?</Th>
                  </TR>
                </THead>
                <TBody>
                  {rows.map((a) => (
                    <LinkRow
                      href={assetHref(a.slug || a.asset_id)}
                      key={a.asset_id}
                    >
                      <Td>
                        <Link
                          href={assetHref(a.slug || a.asset_id)}
                          className="hover:text-brand-600 font-medium"
                        >
                          {a.symbol ||
                            truncateMiddle(a.contract_id ?? a.asset_id, 6, 6)}
                        </Link>
                        <div className="text-ink-faint font-mono text-[11px]">
                          {truncateMiddle(a.contract_id ?? a.asset_id, 6, 6)}
                        </div>
                      </Td>
                      <Td>{a.curator?.company || '—'}</Td>
                      <Td>{a.curator?.subclass || '—'}</Td>
                      <Td align="right" className="tnum">
                        {usd(a.reference?.price_usd) ?? '—'}
                      </Td>
                      <Td align="right" className="tnum">
                        <CuratedValueCell asset={a} />
                      </Td>
                      <Td>
                        {a.curator?.also_verified ? (
                          <Badge tone="neutral">Yes — counted above</Badge>
                        ) : (
                          <Badge tone="neutral">No — curator only</Badge>
                        )}
                      </Td>
                    </LinkRow>
                  ))}
                </TBody>
              </Table>
            </div>
          )}
        </>
      )}
    </Panel>
  );
}

/**
 * What the curator PUBLISHES — its headline monthly total, the month it
 * is for, when the curator last computed it, and the signed gap to the
 * verified figure — followed by the curator's own subclass split. The
 * curator's per-asset list is private, so this is the comparison in
 * production: one published number against one verified number.
 */
function PublishedTotals({
  published,
}: {
  published: Schemas['RWACuratedPublished'];
}) {
  const total = usd(published.total_usd);
  // The served gap is taken against the history's exact total on as_of, so
  // that operand (not today's total) is the one shown beside it.
  const verified = usd(
    subtractDecimalStrings(published.total_usd, published.gap_vs_verified_usd),
  );
  const gap = signedUsd(published.gap_vs_verified_usd);
  const noExactTotal =
    'this index holds no exact verified total for that month-end';
  return (
    <>
      <div className="grid gap-4 sm:grid-cols-3">
        <StatCell>
          <div className="text-ink-muted text-[11px] font-medium tracking-wider uppercase">
            Published by the curator
          </div>
          <div className="tnum text-ink mt-1 text-2xl font-semibold tracking-tight">
            {total ?? '—'}
          </div>
          <div className="text-ink-muted mt-0.5 text-xs">
            for {monthLabel(published.as_of)}, computed{' '}
            {formatRelativeLong(published.executed_at)}
          </div>
        </StatCell>
        <StatCell>
          <div className="text-ink-muted text-[11px] font-medium tracking-wider uppercase">
            Verified by this index on {published.as_of}
          </div>
          <div className="tnum text-ink mt-1 text-2xl font-semibold tracking-tight">
            {verified ?? '—'}
          </div>
          <div className="text-ink-muted mt-0.5 text-xs">
            {verified == null
              ? noExactTotal
              : 'the same month-end, from this index’s history'}
          </div>
        </StatCell>
        <StatCell>
          <div className="text-ink-muted text-[11px] font-medium tracking-wider uppercase">
            Gap, published minus verified
          </div>
          <div className="tnum text-ink mt-1 text-2xl font-semibold tracking-tight">
            {gap ?? '—'}
          </div>
          <div className="text-ink-muted mt-0.5 text-xs">
            {gap == null
              ? `not drawn: ${noExactTotal}`
              : 'what the curator counts that this index did not verify on that day'}
          </div>
        </StatCell>
      </div>
      {published.by_subclass.length > 0 && (
        <div className="-mx-4 mt-4">
          <Table>
            <THead>
              <TR>
                <Th>Curator&rsquo;s class</Th>
                <Th align="right">
                  Published for {monthLabel(published.as_of)}
                </Th>
              </TR>
            </THead>
            <TBody>
              {published.by_subclass.map((s) => (
                <TR key={s.subclass}>
                  <Td>{s.subclass}</Td>
                  <Td align="right" className="tnum">
                    {usd(s.value_usd) ?? '—'}
                  </Td>
                </TR>
              ))}
            </TBody>
          </Table>
        </div>
      )}
      <p className="text-ink-faint mt-2 text-[11px]">
        {published.series.length} month
        {published.series.length === 1 ? '' : 's'} published ·{' '}
        {published.source}
      </p>
      <CuratedCompanies
        published={published}
        month={monthLabel(published.as_of)}
      />
    </>
  );
}

/**
 * A signed money figure. The served gap is a decimal string that may
 * carry a leading minus; the sign is rendered explicitly either way so a
 * reader never has to infer direction from a bare number.
 */
function signedUsd(value: string | null | undefined): string | null {
  if (value == null) return null;
  const negative = value.startsWith('-');
  const f = usd(negative ? value.slice(1) : value);
  if (f == null) return null;
  return negative ? `−${f}` : `+${f}`;
}

/** "2025-08-31" → "August 2025", in UTC so the day never rolls over. */
function monthLabel(asOf: string): string {
  const d = new Date(`${asOf}T00:00:00Z`);
  if (Number.isNaN(d.getTime())) return asOf;
  return d.toLocaleDateString('en-US', {
    month: 'long',
    year: 'numeric',
    timeZone: 'UTC',
  });
}

function CoveragePanel({
  funnel,
  provenances,
}: {
  funnel?: Schemas['RWAFunnel'];
  provenances: ReferenceProvenances;
}) {
  if (!funnel || funnel.stages.length === 0) return null;
  // Grouped by arm, in served order. The two arms narrow different
  // populations from different roots, so running them together as one
  // list would invite subtracting the last stage of one from the first
  // stage of the next — a comparison that relates nothing.
  const arms: { arm: string; stages: Schemas['RWAFunnelStage'][] }[] = [];
  for (const s of funnel.stages) {
    const tail = arms[arms.length - 1];
    if (tail && tail.arm === s.arm) tail.stages.push(s);
    else arms.push({ arm: s.arm, stages: [s] });
  }
  return (
    <Panel title="Where the population went" headingLevel={2}>
      <p className="text-ink-muted text-xs leading-relaxed">
        Each row is a stage; the indented lines are what it turned away, and who
        can change that.
        {!funnel.balanced &&
          ' Part of this accounting could not be measured, so the stages below do not reconcile.'}
      </p>
      {arms.map(({ arm, stages }) => (
        <section key={arm} className="mt-4">
          <h3 className="text-ink-body text-xs font-medium">
            {armProse(arm, provenances)?.title ?? arm}
          </h3>
          <p className="text-ink-faint mt-0.5 text-[11px] leading-relaxed">
            {armProse(arm, provenances)?.lede ?? ''}
          </p>
          <ol className="border-line mt-2 space-y-2 border-t pt-3 text-xs leading-relaxed">
            {stages.map((s) => (
              <li key={`${arm}-${s.stage}`}>
                <div className="flex justify-between gap-4">
                  <span className="text-ink-body">
                    {s.stage === 'assets_reference_valued' &&
                    !oracleOnly(provenances)
                      ? 'Whose backing carries a published reference valuation'
                      : (FUNNEL_STAGE_PROSE[s.stage] ?? s.stage)}
                  </span>
                  <span className="tnum text-ink-body font-medium">
                    {s.count.toLocaleString('en-US')}{' '}
                    <span className="text-ink-faint font-normal">
                      {UNIT_PROSE[s.unit] ?? s.unit}
                    </span>
                  </span>
                </div>
                {(s.dropped ?? []).length > 0 && (
                  <dl className="mt-1 ml-4 space-y-0.5 text-[11px]">
                    {(s.dropped ?? []).map((d) => (
                      <div
                        key={d.reason}
                        className="flex justify-between gap-4"
                      >
                        <dt className="text-ink-muted">
                          {FUNNEL_DROP_PROSE[d.reason] ?? d.reason}{' '}
                          <span className="text-ink-faint">
                            &mdash; {FUNNEL_ACTOR_PROSE[d.actor] ?? d.actor}
                          </span>
                        </dt>
                        <dd className="tnum text-ink-faint">
                          &minus;{d.count.toLocaleString('en-US')}
                        </dd>
                      </div>
                    ))}
                  </dl>
                )}
              </li>
            ))}
          </ol>
        </section>
      ))}
    </Panel>
  );
}

/**
 * Entities the independent directory recognises, that carry no warning
 * flag, and for which this index holds no Stellar token at all.
 *
 * They are not refused by anything. There is nothing to refuse — no
 * token of theirs was ever collected, so none was ever evaluated. The
 * panel exists so a reader can tell a real issuer this site cannot see
 * from one that does not exist, which a table of the assets we DO hold
 * can never say.
 */
function UnreachedPanel({
  entities,
}: {
  entities?: Schemas['RWAUnreachedEntity'][];
}) {
  if (!entities || entities.length === 0) return null;
  return (
    <Panel title="Recognised issuers we hold no token for" headingLevel={2}>
      <p className="text-ink-muted text-xs leading-relaxed">
        Named by an independent directory; no Stellar asset held.
      </p>
      <ul className="border-line mt-3 space-y-1.5 border-t pt-3 text-xs">
        {entities.map((e) => (
          <li key={e.address} className="flex justify-between gap-4">
            <span className="text-ink-body">{e.name || e.address}</span>
            <span className="text-ink-faint">
              {e.domain || truncateMiddle(e.address, 10, 6)}
            </span>
          </li>
        ))}
      </ul>
    </Panel>
  );
}

/**
 * The classes a CURATED CONTRACT BINDING may use that no SEP-1 declaration
 * can. The served `contract_anchor_classes` is a superset of
 * `anchor_classes`, so printing both in full would repeat four of five
 * words and bury the one that is actually different.
 *
 * Empty (and the whole clause omitted) when the server publishes no
 * contract vocabulary, which is every build before it existed.
 */
function contractOnlyClasses(definition: {
  anchor_classes: string[];
  contract_anchor_classes?: string[];
}): string[] {
  const classic = new Set(definition.anchor_classes);
  return (definition.contract_anchor_classes ?? []).filter(
    (c) => !classic.has(c),
  );
}

const CLASS_LABEL: Record<string, string> = {
  bond: 'Bonds and treasuries',
  stock: 'Equities',
  commodity: 'Commodities',
  realestate: 'Real estate',
  // A share in a pooled vehicle, where the exposure is the vehicle's own
  // objective rather than any asset type it happens to hold. It is the one
  // class no issuer can declare — only a reviewed in-repo binding produces
  // it — which is why it reads as a fund rather than as a holding.
  fund: 'Funds',
  unclassified: 'Unclassified',
};

/**
 * Exact cents from a served USD decimal string, or null when there is
 * no figure to read.
 *
 * Money is summed in integer cents rather than in floats, the same rule
 * the server sums by: these are already-rounded 2-decimal strings
 * (ADR-0003), and a float total of a page of them is a figure nobody
 * published.
 */
function usdCents(value: string | null | undefined): bigint | null {
  if (value == null) return null;
  const t = value.trim();
  if (!/^\d+(\.\d+)?$/.test(t)) return null;
  const [whole, frac = ''] = t.split('.');
  return BigInt(whole) * 100n + BigInt(`${frac}00`.slice(0, 2));
}

/**
 * Sums served USD strings exactly, and counts what it could not read.
 *
 * Returns a null total when NOTHING was readable, never "0.00" — the
 * same rule every money figure on this page follows. A total over some
 * of the rows is a floor, and `unvalued` is what says so.
 */
export function sumUsd(values: (string | null | undefined)[]): {
  total: string | null;
  valued: number;
  unvalued: number;
} {
  let cents = 0n;
  let valued = 0;
  let unvalued = 0;
  for (const v of values) {
    const c = usdCents(v);
    if (c == null) {
      unvalued += 1;
      continue;
    }
    cents += c;
    valued += 1;
  }
  if (valued === 0) return { total: null, valued, unvalued };
  return {
    total: `${cents / 100n}.${(cents % 100n).toString().padStart(2, '0')}`,
    valued,
    unvalued,
  };
}

/**
 * Totals the stablecoin catalogue across BOTH bases it can be valued on,
 * and reports how much of the total came from the weaker one.
 *
 * A row's figure is its observed `market_cap_usd` whenever there is one.
 * Where there is not — because the dust-liquidity guard suppressed it, or
 * because no market price survived the substance gate — the row may still
 * carry `listing_valuation`: its supply valued at an independent listing
 * platform's own USD price for that exact Stellar address, published by
 * the server under `provenance: listing_platform_price`.
 *
 * Preferring the observed cap is not a detail. The two are different
 * kinds of claim, an observed one is the stronger, and a total that
 * silently replaced a gated figure with a third party's would be worse
 * than one that omits the third party entirely.
 *
 * `listingPriced` is what the tile's copy keys off. The moment it is
 * non-zero the published total mixes two bases, and a total that mixes
 * bases without saying so is the defect the combined tile beside it
 * already exists to avoid.
 *
 * USDT0 is the live case: on Stellar it trades about a hundred dollars a
 * day, so this index refuses to derive a market cap from that market —
 * and a listing platform prices the same token at a dollar, against
 * 2.58M tokens the lake can see. Omitting it made the tile a floor with
 * an invisible hole in it.
 */
// A yield-bearing wrapper is backed by a stablecoin already counted, so
// summing it counts that backing twice; /v1/stablecoins leaves it out too.
// Keyed on the catalogue slug: that is the asset_id a stablecoin listing row carries.
const YIELD_BEARING_WRAPPERS = new Set(['yusdc']);

export function sumStablecoins(
  rows: {
    asset_id?: string;
    market_cap_usd?: string | null;
    market_cap_lower_bound?: boolean;
    listing_valuation?: {
      status: string;
      value_usd?: string | null;
      value_lower_bound?: boolean;
    } | null;
  }[],
): {
  total: string | null;
  valued: number;
  unvalued: number;
  listingPriced: number;
  floor: boolean;
  wrappers: number;
} {
  let listingPriced = 0;
  let floor = false;
  const wrappers = rows.filter(
    (r) => r.asset_id != null && YIELD_BEARING_WRAPPERS.has(r.asset_id),
  ).length;
  const summed = rows.filter(
    (r) => r.asset_id == null || !YIELD_BEARING_WRAPPERS.has(r.asset_id),
  );
  const values = summed.map((r) => {
    if (r.market_cap_usd != null) {
      if (r.market_cap_lower_bound === true) floor = true;
      return r.market_cap_usd;
    }
    const lv = r.listing_valuation;
    if (lv?.status === 'published' && lv.value_usd != null) {
      listingPriced += 1;
      if (lv.value_lower_bound === true) floor = true;
      return lv.value_usd;
    }
    return null;
  });
  return { ...sumUsd(values), listingPriced, floor, wrappers };
}

/**
 * Splits a served basis into the part the page shows without asking and
 * the part behind a disclosure.
 *
 * The basis is a paragraph, and a headline this size may not carry its
 * meaning in a tooltip — a figure nobody hovers is a figure read on its
 * label alone. So the opening claims render inline and the remainder
 * sits one click away.
 *
 * The split is taken from the SERVED text rather than restated here, so
 * there is one authority for what the number means. A client-side gloss
 * would keep saying whatever it said on the day it was written, however
 * the server later revised the basis.
 */
export function splitBasis(
  basis: string | null | undefined,
  leadSentences = 2,
): { lead: string; rest: string } {
  const text = (basis ?? '').trim();
  if (!text) return { lead: '', rest: '' };
  // Slice the original at the boundary so no character can be dropped,
  // whatever the heuristic decides about a mid-token period.
  let end = -1;
  let seen = 0;
  for (const m of text.matchAll(/\.(?:\s+|$)/g)) {
    seen += 1;
    if (seen === leadSentences) {
      end = m.index + m[0].length;
      break;
    }
  }
  if (end < 0 || end >= text.length) return { lead: text, rest: '' };
  return { lead: text.slice(0, end).trim(), rest: text.slice(end).trim() };
}

/**
 * The headline's provenance claim. "An independent oracle's valuation"
 * is only true when EVERY contributing row is `oracle_instrument_nav` —
 * the total can also mix in listing-platform prices (a claim about the
 * TOKEN, not the backing) and prospectus constant-NAV declarations,
 * each a different kind of claim than an oracle feed
 * (`RWAReferenceSummary.provenances`, `basis` spells out the mix in
 * full below this line). Falls back to the same "independent oracle"
 * phrasing when `provenances` is absent (a summary predating this
 * field, or the degenerate zero-contributor case) rather than
 * asserting a mix that isn't confirmed.
 */
function referenceBasisPhrase(provenances: ReferenceProvenances): string {
  return oracleOnly(provenances)
    ? "an independent oracle's valuation"
    : 'the published reference valuation';
}

type ReferenceProvenances = Schemas['RWAReferenceSummary']['provenances'];

/** Whether every copy line may call the reference total an oracle's. */
function oracleOnly(provenances: ReferenceProvenances): boolean {
  return (
    provenances == null ||
    provenances.length === 0 ||
    provenances.every((p) => p === 'oracle_instrument_nav')
  );
}

/** The value-of-backing definition once the total mixes provenances. */
const MIXED_REFERENCE_PROSE =
  "the published reference value of one unit — an oracle's valuation of the underlying instrument, the NAV per share the issuer publishes through its own API, the fund's own published NAV per share, a listing platform's price for the token, or the NAV the fund's prospectus fixes, depending on the row";

const PROVENANCE_SOURCE_PROSE: Record<string, string> = {
  oracle_instrument_nav: 'oracle feeds',
  issuer_nav_api: 'NAVs the issuer publishes through its own API',
  fund_nav: 'fund NAVs published to the cent',
  listing_platform_price: 'listing-platform prices for the token',
  prospectus_constant_nav: 'constant NAV fixed by the fund’s prospectus',
};

/**
 * The contributing publishers grouped by the kind of claim each made,
 * read off the rows because the summary's flat `sources` list cannot say
 * which kind a publisher contributed. A prospectus row's `source` is a
 * sentence naming its NAV page, so that kind is counted rather than
 * listed. Null when any contributing row carries no provenance, so the
 * caller falls back to the flat list rather than dropping a publisher.
 */
export function referenceSourcesByProvenance(
  assets: RWAAsset[],
): { provenance: string; sources: string[]; rows: number }[] | null {
  const groups = new Map<string, { sources: Set<string>; rows: number }>();
  for (const a of assets) {
    const ref = a.reference;
    if (a.reference_valuation.value_usd == null || !ref?.source) continue;
    if (!ref.provenance) return null;
    const g = groups.get(ref.provenance) ?? { sources: new Set(), rows: 0 };
    g.sources.add(ref.source);
    g.rows++;
    groups.set(ref.provenance, g);
  }
  if (groups.size === 0) return null;
  return [...groups.entries()]
    .sort(([a], [b]) => a.localeCompare(b))
    .map(([provenance, g]) => ({
      provenance,
      sources: [...g.sources].sort(),
      rows: g.rows,
    }));
}

/** The full basis, one click away from the figure it describes. */
function BasisDisclosure({ label, text }: { label: string; text: string }) {
  return (
    <details className="mt-2">
      <summary className="text-ink-muted hover:text-ink cursor-pointer text-xs font-medium underline decoration-dotted underline-offset-2">
        {label}
      </summary>
      <p className="text-ink-muted mt-2 text-xs leading-relaxed">{text}</p>
    </details>
  );
}

/**
 * The lead figure: what the backing behind the set is worth.
 *
 * It leads because it is the question the page is asked. Market cap
 * requires an observed on-chain price, and a tokenized treasury is
 * bought and held — so on the live set the two largest instruments by
 * far, a $535.90M and a $439.46M fund, contribute NOTHING to market cap
 * while carrying $975M of backing between them. A page that headlined
 * the market figure published $17.13M for a sector holding $992.49M and
 * invited exactly one reading: that this is a sector of no consequence.
 *
 * What must not follow from leading with it is the reader taking it for
 * a market capitalisation. Nobody was observed paying this, and none of
 * the gates behind the market figure can check it. So the basis is on
 * the page beside the number rather than in a tooltip, the count of
 * assets it could not value is stated, and the market figure keeps its
 * own tile at full size rather than being demoted to a footnote.
 */
function ReferenceHeadline({
  summary,
  assets,
  referenceTotal,
}: {
  summary: Schemas['RWASummary'];
  assets: RWAAsset[];
  referenceTotal: string | null;
}) {
  const reference = summary.reference_valuation;
  const { lead, rest } = splitBasis(reference?.basis);
  const unvalued = reference?.assets_unvalued ?? 0;
  return (
    <StatCell className="lg:col-span-2">
      <div className="text-ink-muted text-[11px] font-medium tracking-wider uppercase">
        Value of the backing
      </div>
      <div className="tnum text-ink mt-1 text-3xl font-semibold tracking-tight sm:text-4xl">
        {referenceTotal == null ? (
          <span className="text-ink-muted text-2xl sm:text-3xl">
            Not published
          </span>
        ) : (
          <>
            {reference?.lower_bound && <FloorMark />}
            {referenceTotal}
          </>
        )}
      </div>
      <div className="text-ink-muted mt-0.5 text-sm">
        {referenceTotal == null
          ? 'No member carries an independent valuation of its instrument'
          : `Circulating supply × ${referenceBasisPhrase(reference?.provenances)} of the instrument — ${reference?.assets_valued ?? 0} of ${summary.assets} assets`}
      </div>
      {/* The floor, stated rather than implied by the "≥". A reader who
          reads past the glyph still has to be told the total is short
          of the sector, and by how many assets. */}
      {referenceTotal != null && reference?.lower_bound && (
        <details className="text-ink-muted mt-2 text-xs">
          <summary className="cursor-pointer">
            <strong className="text-ink">A floor, not a total.</strong>
            {unvalued > 0 && <> {unvalued} unvalued</>}
          </summary>
          <FloorReasons
            unvalued={unvalued}
            truncated={summary.truncated === true}
            floors={floorSupplies(
              assets,
              (a) => a.reference_valuation.value_usd,
            )}
            unvaluedProse={
              <>
                {' '}
                {unvalued} of {summary.assets} asset
                {summary.assets === 1 ? '' : 's'} in the set carr
                {unvalued === 1 ? 'ies' : 'y'} no reference valuation — no bound
                and current oracle feed, or no circulating-supply reading — and
                contribute{unvalued === 1 ? 's' : ''} nothing to this figure.
              </>
            }
          />{' '}
          The sector is worth at least this much, not exactly this much.
        </details>
      )}
      {lead && (
        <p className="text-ink-muted mt-2 text-xs leading-relaxed">{lead}</p>
      )}
      {rest && (
        <BasisDisclosure label="What this figure is, in full" text={rest} />
      )}
    </StatCell>
  );
}

/**
 * The second figure, at full size beside the first and never folded
 * into it. It is the only one of the two that somebody was observed
 * paying, which is precisely why it may not be dropped: it is the
 * number with evidence behind it, over the rows that have any.
 */
function MarketCapHeadline({
  summary,
  assets,
  total,
}: {
  summary: Schemas['RWASummary'];
  assets: RWAAsset[];
  total: string | null;
}) {
  const { lead, rest } = splitBasis(summary.basis);
  const derived = assets.filter(
    (a) =>
      a.valuation.market_cap_usd != null && a.valuation.price_basis != null,
  ).length;
  return (
    <StatCell>
      <Stat
        label={
          derived > 0
            ? 'Market cap (traded prices)'
            : 'Market cap (observed trades)'
        }
        size="lg"
        value={
          total == null ? (
            <span className="text-ink-muted">Not published</span>
          ) : (
            <>
              {summary.lower_bound && <FloorMark />}
              {total}
            </>
          )
        }
        sub={
          total == null
            ? 'No asset in the set publishes a market valuation'
            : `${summary.assets_valued} of ${summary.assets} valued at traded prices` +
              (derived > 0
                ? `, ${derived} through a derived price, not a direct market`
                : '')
        }
      />
      {total != null && summary.lower_bound && (
        <details className="text-ink-muted mt-2 text-xs">
          <summary className="cursor-pointer">
            <strong className="text-ink">Also a floor.</strong>
            {summary.assets_unvalued > 0 && (
              <> {summary.assets_unvalued} unvalued</>
            )}
          </summary>
          <FloorReasons
            unvalued={summary.assets_unvalued}
            truncated={summary.truncated === true}
            floors={floorSupplies(assets, (a) => a.valuation.market_cap_usd)}
            unvaluedProse={
              <>
                {' '}
                {summary.assets_unvalued} asset
                {summary.assets_unvalued === 1 ? '' : 's'} publish
                {summary.assets_unvalued === 1 ? 'es' : ''} no market valuation
                and contribute{summary.assets_unvalued === 1 ? 's' : ''} nothing
                here — mostly because a tokenized instrument is bought and held,
                not traded.
              </>
            }
          />
        </details>
      )}
      {lead && (
        <p className="text-ink-muted mt-2 text-xs leading-relaxed">{lead}</p>
      )}
      {rest && (
        <BasisDisclosure label="What this figure is, in full" text={rest} />
      )}
    </StatCell>
  );
}

/**
 * What the stablecoin arm knows, or that it does not know it.
 *
 * `available: false` is held apart from a zero total on purpose: a
 * failed fetch and an empty sector are opposite findings, and the
 * combined figure below may not be published from one arm when the
 * other did not answer.
 */
export type StablecoinTotals = {
  available: boolean;
  total: string | null;
  valued: number;
  unvalued: number;
  /** True when a contributing row's own figure is a floor. */
  floor: boolean;
  /**
   * How many of the valued rows were priced by an independent listing
   * platform rather than by observed trades. Non-zero means the
   * published total MIXES TWO BASES, and both tiles' copy says so — a
   * mixed total that reads as one measurement is the whole defect the
   * combined tile was built to avoid.
   */
  listingPriced: number;
  /** Yield-bearing wrappers left out of the total. */
  wrappers: number;
  /** The listing envelope flagged a read past its freshness limit. */
  stale?: boolean;
};

function StaleNote() {
  return (
    <p className="text-ink-muted mt-2 text-xs">
      <strong className="text-ink">May be out of date.</strong> The stablecoin
      catalogue reports a read past its freshness limit behind this figure.
    </p>
  );
}

/**
 * The sector strip: stablecoins, and the two arms added.
 *
 * Fiat-backed tokens sit OUTSIDE the real-world-asset definition and
 * always have — a dollar in a custodian's bank account is not a
 * tokenized instrument with a net asset value, and the membership rule
 * refuses the whole `fiat` anchor class for that reason. So this figure
 * never joins the one above it, and the combined tile states that it is
 * two bases added rather than one total measured.
 *
 * It is published because the alternative is worse. "Tokenized value on
 * Stellar" is commonly quoted as the two together, and a reader holding
 * such a figure beside a real-world-asset-only headline is comparing a
 * whole against a part without being told. Naming all three is what
 * makes the comparison a like-for-like one.
 *
 * Identity comes from the served catalogue, never from the code string.
 * PYUSD, USDT, USDC and XLM are each worn by impersonators on this
 * network — one carrying a 920-billion fake balance — so "the token
 * called USDC" is not a set anybody should sum.
 */
function SectorTotals({
  summary,
  stable,
  provenances,
}: {
  summary: Schemas['RWASummary'];
  stable: StablecoinTotals;
  provenances: ReferenceProvenances;
}) {
  const reference = summary.reference_valuation;
  const backing = oracleOnly(provenances)
    ? 'An oracle’s valuation of the backing'
    : 'The published reference valuation of the backing';
  const rwaTotal = reference?.value_usd ?? null;
  const stableTotal = stable.available ? stable.total : null;
  // Combined needs BOTH arms. One arm missing makes the sum a smaller
  // claim wearing a bigger name, so it is withheld rather than guessed.
  const combined =
    rwaTotal != null && stableTotal != null
      ? sumUsd([rwaTotal, stableTotal]).total
      : null;
  const combinedFloor =
    (reference?.lower_bound ?? false) || stable.unvalued > 0 || stable.floor;
  return (
    <div className="space-y-2">
      <p className="text-ink-muted text-[11px] font-medium tracking-wider uppercase">
        The wider tokenized sector
      </p>
      <StatGrid cols={2}>
        <StatCell>
          <Stat
            label="Stablecoins"
            size="lg"
            value={
              stableTotal == null ? (
                <span className="text-ink-muted">
                  {stable.available ? 'Not published' : 'Unavailable'}
                </span>
              ) : (
                <>
                  {(stable.unvalued > 0 || stable.floor) && <FloorMark />}
                  {usd(stableTotal)}
                </>
              )
            }
            sub={
              stableTotal == null
                ? 'The stablecoin catalogue did not answer'
                : `${stable.valued} fiat-backed token${stable.valued === 1 ? '' : 's'} issued on Stellar` +
                  (stable.listingPriced > 0
                    ? `, ${stable.listingPriced} of them listing-priced`
                    : '') +
                  (stable.wrappers > 0
                    ? `; ${stable.wrappers} yield-bearing wrapper${stable.wrappers === 1 ? '' : 's'} left out, ${stable.wrappers === 1 ? 'its' : 'their'} backing already counted`
                    : '')
            }
          />
          <details className="text-ink-muted mt-2 text-xs">
            <summary className="cursor-pointer">
              <strong className="text-ink">Not a real-world asset.</strong>
            </summary>{' '}
            A fiat-anchored token is a claim on a bank balance, not a tokenized
            instrument with a net asset value, so the definition above refuses
            the whole class and this figure is never part of it. Market caps as
            the asset pages serve them, over the issuer-bound identities in the
            served catalogue — never over a token code, which anyone can mint.
          </details>
          {stableTotal != null && stable.stale && <StaleNote />}
          {stable.listingPriced > 0 && (
            <details className="text-ink-muted mt-2 text-xs">
              <summary className="cursor-pointer">
                <strong className="text-ink">
                  This total mixes two bases.
                </strong>
              </summary>{' '}
              {stable.listingPriced} of the {stable.valued} tokens are valued at
              a listing platform&rsquo;s price, not an observed trade (
              <code>provenance: listing_platform_price</code>).
            </details>
          )}
        </StatCell>
        <StatCell>
          <Stat
            label="Combined"
            size="lg"
            value={
              combined == null ? (
                <span className="text-ink-muted">Not published</span>
              ) : (
                <>
                  {combinedFloor && <FloorMark />}
                  {usd(combined)}
                </>
              )
            }
            sub={
              combined == null
                ? 'Published only when both arms answer'
                : 'Real-world assets plus stablecoins'
            }
          />
          {combined != null && stable.stale && <StaleNote />}
          <details className="text-ink-muted mt-2 text-xs">
            <summary className="cursor-pointer">How Combined is built</summary>
            {stable.listingPriced > 0 ? (
              <>
                <strong className="text-ink">Three bases, added.</strong>{' '}
                {backing}, plus observed stablecoin market caps, plus{' '}
                {stable.listingPriced} stablecoin
                {stable.listingPriced === 1 ? '' : 's'} valued at an independent
                listing platform&rsquo;s price because this index will not
                publish a market cap from the thin market it observed.
              </>
            ) : (
              <>
                <strong className="text-ink">Two bases, added.</strong>{' '}
                {backing} plus observed stablecoin market caps.
              </>
            )}{' '}
            It is not a market capitalisation, and it is not the
            real-world-asset figure — it is the size of the arms together, which
            is the quantity usually meant by tokenized value on Stellar. Read it
            against the arms, never in place of them.
          </details>
        </StatCell>
      </StatGrid>
    </div>
  );
}

/**
 * The headline strip. Both money tiles follow the same three-state rule
 * the DEX TVL headline follows: a plain figure; a figure prefixed "≥"
 * when any member is unvalued; and, when nothing publishes a valuation
 * at all, the words "Not published" — never "$0.00", which would read
 * as a real total of zero dollars.
 */
function HeadlineStats({
  summary,
  assets,
  total,
  referenceTotal,
}: {
  summary: Schemas['RWASummary'];
  assets: RWAAsset[];
  total: string | null;
  referenceTotal: string | null;
}) {
  const reference = summary.reference_valuation;
  const both = summary.both_bases;
  const oracle = oracleOnly(reference?.provenances);
  const byProvenance = referenceSourcesByProvenance(assets);
  return (
    <div className="space-y-3">
      {/* The two bases, in the order a reader should meet them, and
          never added together. */}
      <div className="rounded-card border-line bg-line grid grid-cols-1 gap-px overflow-hidden border lg:grid-cols-3">
        <ReferenceHeadline
          summary={summary}
          assets={assets}
          referenceTotal={referenceTotal}
        />
        <MarketCapHeadline summary={summary} assets={assets} total={total} />
      </div>
      <StatGrid cols={3}>
        <StatCell>
          <Stat
            label="Assets"
            value={summary.assets.toLocaleString('en-US')}
            sub="meeting all four requirements"
          />
        </StatCell>
        <StatCell>
          <Stat
            label="Issuers"
            value={summary.issuers.toLocaleString('en-US')}
            sub="independently recognised"
          />
        </StatCell>
        <StatCell>
          <Stat
            label="On chain since"
            value={
              summary.earliest_first_seen_ledger ? (
                `ledger ${summary.earliest_first_seen_ledger.toLocaleString('en-US')}`
              ) : (
                <span className="text-ink-muted">—</span>
              )
            }
            sub="first sighting, from an index complete since genesis"
          />
        </StatCell>
      </StatGrid>
      <details className="text-ink-muted text-xs">
        <summary className="cursor-pointer">
          <strong>Two different kinds of number.</strong>
        </summary>{' '}
        The value of the backing is{' '}
        {oracle
          ? 'what an independent oracle says the underlying instrument is worth'
          : MIXED_REFERENCE_PROSE}
        , multiplied by the tokens in circulation — nobody was seen paying it,
        and no gate here can check it. The market cap is what buyers were
        observed paying, under the same price, liquidity and trust gates the
        asset pages apply. A tokenized treasury is bought and held, so most of
        this set has no market price at all and the two figures cover different
        assets. They are never added together.{' '}
        {both != null && both.assets > 0 && (
          <>
            <strong>Where both exist.</strong> {both.assets} of {summary.assets}{' '}
            carry both figures and a published premium:{' '}
            {both.lower_bound && <FloorMark />}
            {usd(both.reference_value_usd)} at the reference against{' '}
            {both.lower_bound && <FloorMark />}
            {usd(both.market_cap_usd)} at traded prices. That gap, per asset, is
            the premium or discount column below.{' '}
            {both.lower_bound && <>Both are floors: {SUPPLY_FLOOR_HINT} </>}
          </>
        )}
        {summary.assets_with_reference > 0 && (
          <>
            <strong>Compared against the instrument.</strong>{' '}
            {summary.assets_with_reference} of {summary.assets} carry{' '}
            {oracle
              ? 'an independent oracle valuation of the instrument they anchor to'
              : 'a published reference valuation'}
            , and {summary.assets_compared} of those also have a Stellar market
            price to measure it against. The rest state which requirement
            stopped the comparison rather than showing a zero.{' '}
          </>
        )}
        {reference?.sources != null && reference.sources.length > 0 && (
          <>
            <strong>Where the reference comes from.</strong>{' '}
            {byProvenance == null
              ? reference.sources.join(', ')
              : byProvenance
                  .map(
                    (g) =>
                      `${PROVENANCE_SOURCE_PROSE[g.provenance] ?? g.provenance}: ${
                        g.provenance === 'prospectus_constant_nav'
                          ? `${g.rows} ${g.rows === 1 ? 'asset' : 'assets'}, each row naming its NAV page`
                          : g.sources.join(', ')
                      }`,
                  )
                  .join('; ')}
            {reference.provenances != null &&
            reference.provenances.length > 1 ? (
              <>
                {' '}
                — {reference.provenances.length} different kinds of claim, not
                all oracle feeds; the figure above says which is which.{' '}
              </>
            ) : (
              <>
                {' '}
                — each row names its own feed and the moment that feed
                published.{' '}
              </>
            )}
          </>
        )}
      </details>
    </div>
  );
}

const RWA_CSV_COLUMNS = [
  'asset_id',
  'code',
  'issuer',
  'anchor_class',
  'anchor_asset',
  'basis',
  'circulating_supply',
  'circulating_supply_lower_bound',
  'market_cap_usd',
  'market_cap_status',
  'price_usd',
  'price_basis',
  'reference_value_usd',
  'reference_value_status',
  'reference_price_usd',
  'reference_source',
  'reference_provenance',
  'reference_as_of',
  'premium_pct',
  'premium_status',
  'volume_24h_usd',
  'volume_lower_bound',
  'isin_declared_by_issuers',
  'vetted_isin_review_due',
] as const;

/** One CSV row per asset, statuses beside each value so a withheld figure stays explained. */
export function rwaCsvRow(a: RWAAsset): Record<string, string> {
  return {
    asset_id: a.asset_id,
    code: a.code,
    issuer: a.issuer,
    anchor_class: a.anchor_class ?? '',
    anchor_asset: a.anchor_asset ?? '',
    basis: a.basis,
    circulating_supply: a.circulating_supply ?? '',
    circulating_supply_lower_bound: a.circulating_supply_lower_bound
      ? 'true'
      : 'false',
    market_cap_usd: a.valuation.market_cap_usd ?? '',
    market_cap_status: a.valuation.status,
    price_usd: a.valuation.price_usd ?? '',
    price_basis: a.valuation.price_basis ?? '',
    reference_value_usd: a.reference_valuation.value_usd ?? '',
    reference_value_status: a.reference_valuation.status,
    reference_price_usd: a.reference?.price_usd ?? '',
    reference_source: a.reference?.source ?? '',
    reference_provenance: a.reference?.provenance ?? '',
    reference_as_of: a.reference?.as_of ?? '',
    premium_pct: a.premium.pct ?? '',
    premium_status: a.premium.status,
    volume_24h_usd: a.volume_24h_usd ?? '',
    volume_lower_bound: a.volume_lower_bound ? 'true' : 'false',
    isin_declared_by_issuers: a.isin_collision
      ? String(a.isin_collision.declared_by_issuers)
      : '',
    vetted_isin_review_due:
      a.vetted_isin == null ? '' : a.vetted_isin.review_due ? 'true' : 'false',
  };
}

function AssetTable({ assets }: { assets: RWAAsset[] }) {
  return (
    <Table>
      <THead>
        <TR>
          <Th>Asset</Th>
          <Th>Issuer</Th>
          <Th>Anchor</Th>
          {/* Same order as the headline: the basis most of this set
              actually has, then the one most of it does not. */}
          <Th align="right">Value of backing</Th>
          <Th align="right">Market cap</Th>
          <Th align="right">Price</Th>
          <Th align="right">Reference value</Th>
          <Th align="right">vs instrument</Th>
          <Th align="right">24h volume</Th>
          <Th align="right">First seen</Th>
        </TR>
      </THead>
      <TBody>
        {assets.map((a) => (
          <AssetRow key={a.asset_id} asset={a} />
        ))}
      </TBody>
    </Table>
  );
}

function AssetRow({ asset }: { asset: RWAAsset }) {
  const cap = usd(asset.valuation.market_cap_usd);
  const price = usd(asset.valuation.price_usd);
  const volume =
    asset.volume_24h_usd == null
      ? null
      : formatCompactUnits(asset.volume_24h_usd);
  const flagged = hasDirectoryScamFlag(asset.issuer_directory_tags);
  const reason = VALUATION_REASON[asset.valuation.status];

  return (
    <LinkRow href={assetHref(asset.slug || asset.asset_id)}>
      <Td>
        <Link
          href={assetHref(asset.slug || asset.asset_id)}
          className="hover:text-brand-600 font-medium"
        >
          {asset.code ||
            asset.symbol ||
            asset.name ||
            truncateMiddle(asset.contract_id ?? asset.asset_id, 6, 6)}
        </Link>
        {asset.name && (
          <div className="text-ink-muted text-xs">{asset.name}</div>
        )}
      </Td>
      <Td>
        <div className="flex items-center gap-1.5">
          <span>
            {asset.issuer_directory_name ||
              asset.home_domain ||
              truncateMiddle(asset.issuer || asset.contract_id || '', 6, 6)}
          </span>
          {flagged && <Badge tone="bad">Flagged</Badge>}
        </div>
        {/* The G-address is the identity; the label above is a
            third-party convenience. Showing both keeps a reader from
            confusing the two. */}
        <div className="text-ink-faint font-mono text-[11px]">
          {truncateMiddle(asset.issuer || asset.contract_id || '', 6, 6)}
        </div>
      </Td>
      <Td>
        <div>
          {asset.anchor_asset || CLASS_LABEL[asset.anchor_class ?? ''] || '—'}
        </div>
        <div className="text-ink-muted text-xs">
          {asset.basis === 'sep1_anchor_declaration'
            ? `declared by the issuer${asset.anchor_class ? ` as ${asset.anchor_class}` : ''}`
            : asset.basis === 'sep1_isin_vetted' &&
                asset.vetted_isin?.review_due
              ? 'named by the issuer under a registered ISIN, transcribed by hand; its review is overdue'
              : (asset.basis && BASIS_PROSE[asset.basis]) ||
                BASIS_PROSE_FALLBACK}
        </div>
        <IsinCaveats asset={asset} />
      </Td>
      <Td align="right">
        <ReferenceValueCell asset={asset} />
      </Td>
      <Td align="right">
        {cap == null ? (
          <Withheld reason={reason} />
        ) : (
          <>
            <PriceBasisMark basis={asset.valuation.price_basis} />
            <SupplyScaled value={cap} asset={asset} />
          </>
        )}
      </Td>
      <Td align="right">
        {price == null ? (
          <Withheld reason={reason} />
        ) : (
          <>
            <PriceBasisMark basis={asset.valuation.price_basis} />
            {price}
          </>
        )}
      </Td>
      <Td align="right">
        <ReferenceCell asset={asset} />
      </Td>
      <Td align="right">
        <PremiumCell premium={asset.premium} />
      </Td>
      <Td align="right">
        {volume == null ? (
          <span
            className="text-ink-faint"
            title="No USD-denominated trades in the window"
          >
            —
          </span>
        ) : asset.volume_lower_bound ? (
          <span title={VOLUME_FLOOR_HINT}>≥ ${volume}</span>
        ) : (
          `$${volume}`
        )}
      </Td>
      <Td align="right">
        {asset.first_seen_ledger ? (
          asset.first_seen_ledger.toLocaleString('en-US')
        ) : (
          <span className="text-ink-faint">—</span>
        )}
      </Td>
    </LinkRow>
  );
}

/**
 * A valuation the platform will not publish. It reads as a word, not a
 * dash and never a number: a dash in a money column beside real figures
 * is read as zero, and zero is the one reading that is certainly wrong.
 */
const PRICE_BASIS_LABEL: Record<NonNullable<PriceBasis>, string> = {
  declared_peg: 'pegged',
  global_market: 'global',
  transitive: 'two-hop',
};

/** Names a price that is not a direct Stellar market observation, and anything valued from it. */
function PriceBasisMark({ basis }: { basis: PriceBasis }) {
  if (basis == null) return null;
  return (
    <span
      className="text-ink-muted mr-1.5 text-[11px]"
      title={`${provenanceQualifier(provenanceFromBasis(basis, 'listing'))} — not a price observed in a direct Stellar market`}
    >
      {PRICE_BASIS_LABEL[basis]}
    </span>
  );
}

/**
 * A declared ISIN is a claim: say so when other issuers declare the same
 * one, or when a hand-vetted binding is past its review date.
 */
function IsinCaveats({ asset }: { asset: RWAAsset }) {
  const collision = asset.isin_collision;
  const vetted = asset.vetted_isin;
  return (
    <>
      {collision != null && (
        <div
          className="text-warn-500 text-xs"
          title="At most one issuer can hold this security; a declared ISIN is a claim, not proof of holding it."
        >
          Shared ISIN: declared by {collision.declared_by_issuers} issuers
        </div>
      )}
      {vetted?.review_due && (
        <div className="text-warn-500 text-xs">
          Review overdue: verified {vetted.verified_on.slice(0, 10)}, due{' '}
          {vetted.review_by.slice(0, 10)}
        </div>
      )}
    </>
  );
}

/** A row figure scaled by its circulating supply: "≥" when that supply is a floor. */
function SupplyScaled({ value, asset }: { value: string; asset: RWAAsset }) {
  if (!asset.circulating_supply_lower_bound) return <>{value}</>;
  return <span title={SUPPLY_FLOOR_HINT}>≥ {value}</span>;
}

function CuratedValueCell({ asset }: { asset: RWAAsset }) {
  const value = usd(asset.reference_valuation.value_usd);
  if (value == null) {
    return (
      <Withheld
        reason={REFERENCE_VALUE_REASON[asset.reference_valuation.status]}
      />
    );
  }
  return <SupplyScaled value={value} asset={asset} />;
}

function Withheld({ reason }: { reason?: string }) {
  return (
    <span
      className="text-ink-muted text-xs font-medium"
      title={reason ?? 'Not available'}
    >
      Unavailable
    </span>
  );
}

/**
 * The circulating supply valued at the reference price — what the
 * backing behind the tokens in issue is CLAIMED to be worth.
 *
 * It sits beside the market cap on purpose. A tokenized treasury is
 * bought and held, so for most of this set the market-cap column is
 * empty and this one is not, and a reader who saw only the market
 * column would take the sector for a fraction of its size. What must
 * not follow from putting them side by side is the reader treating them
 * as the same kind of figure, so this cell says whose claim it is
 * rather than only what it says, and the reason is on the cell even
 * when there IS a number.
 */
function ReferenceValueCell({ asset }: { asset: RWAAsset }) {
  const rv = asset.reference_valuation;
  const value = usd(rv?.value_usd);
  if (value == null) {
    return (
      <Withheld
        reason={
          REFERENCE_VALUE_REASON[rv?.status ?? ''] ??
          'No independent valuation of this instrument is available.'
        }
      />
    );
  }
  return (
    <div>
      <div
        className="tnum"
        title={`Circulating supply times ${referenceValueWhose(asset.reference)}. Not a market capitalisation: nobody was observed paying this, and the liquidity and price gates behind the market-cap column cannot check it.${asset.circulating_supply_lower_bound ? ` ${SUPPLY_FLOOR_HINT}` : ''}`}
      >
        {asset.circulating_supply_lower_bound ? '≥ ' : ''}
        {value}
      </div>
      <div className="text-ink-faint text-[11px]">at reference price</div>
    </div>
  );
}

/** Whose per-unit value a row's reference valuation multiplies. */
function referenceValueWhose(ref: RWAAsset['reference']): string {
  // A prospectus row's `source` is a sentence naming its NAV page, not a publisher.
  switch (ref?.provenance) {
    case 'prospectus_constant_nav':
      return 'the NAV fixed by the fund’s prospectus';
    case 'fund_nav':
      return `the fund’s published NAV per share (via ${ref.source})`;
    case 'issuer_nav_api':
      return `${issuerNAVWhose(ref)} NAV per share as it publishes it${ref.issuer_nav && ref.issuer_nav.currency !== 'USD' ? `, ${ref.issuer_nav.value} ${ref.issuer_nav.currency} converted at ${ref.issuer_nav.fx_rate_usd ?? '?'} USD` : ''}`;
    case 'listing_platform_price':
      return `${ref.source}’s price for the token`;
    default:
      return `${ref?.source ?? 'an oracle'}’s value for the instrument`;
  }
}

/**
 * An independent oracle's valuation of the instrument the token declares
 * it anchors to — deliberately NOT labelled as the token's price. The
 * publisher and the vintage sit under the figure because a valuation
 * whose age is invisible invites a comparison it cannot support.
 */
/** What the figure is, by provenance: a listing platform's token price is not an instrument value. */
function referenceCaption(ref: NonNullable<RWAAsset['reference']>): string {
  switch (ref.provenance) {
    case 'prospectus_constant_nav':
      return 'prospectus NAV';
    case 'issuer_nav_api':
      return `${issuerNAVWhose(ref)} NAV of ${ref.as_of.slice(0, 10)}`;
    case 'listing_platform_price':
      return `${ref.source}’s price for the token`;
    default:
      return ref.source;
  }
}

/** The issuer an issuer-NAV row names, by its credit (the vendor name) rather than the source key. */
function issuerNAVWhose(ref: NonNullable<RWAAsset['reference']>): string {
  return `${ref.credit ?? ref.source}’s`;
}

function ReferenceCell({ asset }: { asset: RWAAsset }) {
  const ref = asset.reference;
  if (!ref) {
    return <Withheld reason={PREMIUM_REASON[asset.premium.status]} />;
  }
  return (
    <div>
      <div className="tnum">${formatOraclePrice(ref.price_usd)}</div>
      <div className="text-ink-faint text-[11px]">
        {referenceCaption(ref)} · {formatRelative(ref.as_of)}
        {ref.stale && (
          <span
            className="text-ink-muted ml-1"
            title={
              ref.provenance === 'issuer_nav_api'
                ? 'More than one business day has passed since the NAV’s date with no newer NAV published, or the binding is past its review date. Shown, not withheld: past five days it is refused.'
                : "Older than 72 hours — the longest ordinary gap between two strikes of a real-world instrument's value. Shown, not withheld: a value struck last week is still the last one published."
            }
          >
            stale
          </span>
        )}
      </div>
    </div>
  );
}

/**
 * The gap between what the market pays for the token and what an
 * independent party says the instrument is worth — the number a holder
 * of a tokenized treasury actually needs.
 *
 * A refused comparison renders as a word, never as "0.00%": par is a
 * finding, and a comparison that was never made is not that finding.
 */
function PremiumCell({ premium }: { premium: RWAAsset['premium'] }) {
  if (premium.status !== 'published' || premium.pct == null) {
    return <Withheld reason={PREMIUM_REASON[premium.status]} />;
  }
  const pct = Number(premium.pct);
  if (!Number.isFinite(pct)) {
    return <Withheld reason={PREMIUM_REASON[premium.status]} />;
  }
  const tone = pct > 0 ? 'text-up' : pct < 0 ? 'text-down' : 'text-ink-body';
  return (
    <span
      className={`tnum font-medium ${tone}`}
      title={`${
        pct === 0
          ? 'The market price equals the independent valuation.'
          : pct > 0
            ? 'The token trades ABOVE the independent valuation of the instrument.'
            : 'The token trades BELOW the independent valuation of the instrument.'
      } Served figure: ${premium.pct}%.`}
    >
      {pct > 0 ? '+' : ''}
      {formatPremiumPct(pct)}%
    </span>
  );
}

/**
 * A premium at enough precision that a non-zero gap never displays as
 * zero.
 *
 * Two decimals is the site's percentage convention, but the gaps this
 * column measures are fractions of a percent by nature — a tokenized
 * treasury near its instrument's value trades within basis points of it.
 * At two decimals a real −0.004% discount renders "0.00%", which reads
 * as "trades at par": the same wrong reading a blank cell would give,
 * arrived at from the other direction. The served figure carries four
 * decimals, so widening to those is enough for any non-zero value.
 *
 * An exact zero keeps two decimals. It IS par, and saying so plainly is
 * the honest rendering of that case.
 */
function GroupTable({
  rows,
  firstHeading,
}: {
  rows: {
    key: string;
    label: string;
    sub?: string;
    assets: number;
    unvalued: number;
    usd: string | null;
    referenceUsd: string | null;
    referenceUnvalued: number;
    /** The API's lower-bound flags: set by unvalued members or a floor supply. */
    floor: boolean;
    referenceFloor: boolean;
  }[];
  firstHeading: string;
}) {
  return (
    <Table>
      <THead>
        <TR>
          <Th>{firstHeading}</Th>
          <Th align="right">Assets</Th>
          {/* Same order as the headline and the asset table. */}
          <Th align="right">Value of backing</Th>
          <Th align="right">Market cap</Th>
        </TR>
      </THead>
      <TBody>
        {rows.map((r) => (
          <TR key={r.key}>
            <Td>
              <div>{r.label}</div>
              {r.sub && <div className="text-ink-muted text-xs">{r.sub}</div>}
            </Td>
            <Td align="right">{r.assets.toLocaleString('en-US')}</Td>
            {/* The group on the reference basis. Split from the market
                column rather than merged because the two bases admit
                different assets: a group can be empty on one and full on
                the other, and a single column would hide which. */}
            <Td align="right">
              {r.referenceUsd == null ? (
                <Withheld reason="No asset in this group carries an independent valuation of its instrument." />
              ) : (
                <>
                  {(r.referenceFloor || r.referenceUnvalued > 0) && (
                    <span className="text-ink-muted">≥ </span>
                  )}
                  {r.referenceUsd}
                </>
              )}
              {r.referenceUnvalued > 0 ? (
                <div className="text-ink-muted text-[11px]">
                  {r.referenceUnvalued} unvalued
                </div>
              ) : (
                r.referenceFloor &&
                r.referenceUsd != null && (
                  <div className="text-ink-muted text-[11px]">
                    includes a floor supply
                  </div>
                )
              )}
            </Td>
            <Td align="right">
              {r.usd == null ? (
                <Withheld reason="No asset in this group publishes a market valuation." />
              ) : (
                <>
                  {(r.floor || r.unvalued > 0) && (
                    <span className="text-ink-muted">≥ </span>
                  )}
                  {r.usd}
                </>
              )}
              {r.unvalued > 0 ? (
                <div className="text-ink-muted text-[11px]">
                  {r.unvalued} unvalued
                </div>
              ) : (
                r.floor &&
                r.usd != null && (
                  <div className="text-ink-muted text-[11px]">
                    includes a floor supply
                  </div>
                )
              )}
            </Td>
          </TR>
        ))}
      </TBody>
    </Table>
  );
}

/**
 * The rule, and what it turned away. Both belong on the page: a set
 * this small invites the question "is that all?", and the honest answer
 * is a count of the candidates each requirement refused.
 */
function DefinitionPanel({
  definition,
  refused,
  provenances,
  builtAt,
}: {
  definition: Schemas['RWADefinition'];
  refused: Schemas['RWARefusal'][];
  provenances: ReferenceProvenances;
  builtAt?: string;
}) {
  const refusedTotal = refused.reduce((n, r) => n + r.assets, 0);
  return (
    <Panel title="What qualifies, and what does not" headingLevel={2}>
      <details className="text-ink-muted text-xs">
        <summary className="cursor-pointer">
          Definition, refusals and valuation bases
        </summary>
        <ol className="text-ink-body ml-4 list-decimal space-y-1.5 text-sm leading-relaxed">
          {REQUIREMENT_PROSE.map((r) => (
            <li key={r}>{r}</li>
          ))}
        </ol>
        <p className="text-ink-muted mt-3 text-xs leading-relaxed">
          Failing any requirement removes an asset from this page; its own asset
          page remains. Recognised classes:{' '}
          <span className="font-mono">
            {definition.anchor_classes.join(', ')}
          </span>
          {contractOnlyClasses(definition).length > 0 ? (
            <>
              {' '}
              — plus{' '}
              <span className="font-mono">
                {contractOnlyClasses(definition).join(', ')}
              </span>{' '}
              on a contract, where the class is this index&rsquo;s own statement
              from a primary source rather than something an issuer declared
            </>
          ) : null}
          . Fiat-anchored tokens are stablecoins and are counted elsewhere.
        </p>
        <div className="text-ink-muted mt-3 text-xs leading-relaxed">
          <p>
            <strong className="text-ink-body">
              Which tokens are compared against an instrument.
            </strong>{' '}
            Only the exact <span className="font-mono">(code, issuer)</span>{' '}
            pairs below; anyone can issue a token called USTRY.
          </p>
          {definition.bound_instruments.length > 0 && (
            <ul className="mt-2 space-y-0.5">
              {definition.bound_instruments.map((b) => (
                <li
                  key={`${b.code}-${b.issuer}`}
                  className="font-mono text-[11px]"
                >
                  {b.code}
                  <span className="text-ink-faint">
                    -{truncateMiddle(b.issuer, 6, 6)}
                  </span>{' '}
                  <span aria-hidden>&rarr;</span> {b.feed}
                </li>
              ))}
            </ul>
          )}
        </div>
        {refusedTotal > 0 && (
          <details className="group border-line mt-3 rounded-lg border">
            <summary className="text-ink-body marker:text-ink-faint hover:text-brand-600 cursor-pointer px-3 py-1.5 text-xs font-medium select-none">
              Candidates refused{' '}
              <span className="text-ink-faint">
                ({refusedTotal.toLocaleString('en-US')})
              </span>
            </summary>
            <dl className="border-line space-y-1.5 border-t px-3 py-2 text-[11px] leading-relaxed">
              {refused.map((r) => (
                <div key={r.reason} className="flex justify-between gap-4">
                  <dt className="text-ink-body">
                    {REFUSAL_PROSE[r.reason] ?? r.reason}
                  </dt>
                  <dd className="tnum text-ink-muted">
                    {r.assets.toLocaleString('en-US')}
                  </dd>
                </div>
              ))}
            </dl>
          </details>
        )}
        <div className="text-ink-muted mt-3 text-xs leading-relaxed">
          <p>
            <strong className="text-ink-body">
              Two valuations, kept apart on purpose.
            </strong>{' '}
            <em>Market cap</em> is supply times an observed trade price.{' '}
            <em>Value of backing</em> is supply times{' '}
            {oracleOnly(provenances)
              ? 'an independent oracle price for the underlying'
              : MIXED_REFERENCE_PROSE}
            . The two are never added together.
          </p>
        </div>
        <p className="text-ink-muted mt-3 text-[11px] leading-relaxed">
          Live data from <span className="font-mono">{ENDPOINT}</span>
          {builtAt && `, asset set built ${utc(builtAt)}`}. Full definition in
          the{' '}
          <Link href="/methodology" className="hover:text-brand-600 underline">
            methodology
          </Link>
          .
        </p>
      </details>
    </Panel>
  );
}
