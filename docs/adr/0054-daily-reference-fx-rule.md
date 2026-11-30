---
adr: 0054
title: Daily reference FX rule — closed surfaces bind settled daily central-bank reference rates under a source policy
status: Accepted
date: 2026-11-30
supersedes: [0018]
superseded_by: null
---

# ADR-0054: Daily reference FX rule

## Context

ADR-0018 bound every closed-surface fiat cross to an hourly vendor series. Fiat reference rates move to daily central-bank reference rates, which publish once a day, settle after publication and differ per currency in who publishes them.
The three-surface contract is unchanged; only how a fiat leg is chosen, labelled and judged stale changes.

## Decision

1. ADR-0018's three surfaces, their URLs, consistency contracts, `flags.stale` semantics and URL discipline stand unchanged: `/v1/price` closed-bucket, `/v1/price/tip` rolling window, `/v1/observations` raw per source. This ADR replaces only its "Forex in chained rates" section.
2. `forex.primary` selects the fiat series: `massive` (the hourly series of ADR-0018) or `frankfurter` (daily reference rates). `frankfurter` takes effect at `forex.switch_at`, one UTC instant shared by every host; before it every read is the `massive` read, and a host given `frankfurter` with no future `switch_at` is refused by `stellarindex-ops config-check`. Setting `massive` back and restarting is the rollback.
3. Per currency, the newest `fx_source_policy` row whose `effective_from` is not after the bucket's UTC day decides the source: `provider` (one central bank's series; the majors use the ECB reference rate), `blend` (the daily blend), `peg` (an official peg, written a day ahead and witnessed) or `withhold`. A currency with `withhold`, or with no row, is never served.
4. A daily row binds at its `binds_at`: the fix time for a provider series, the bar end plus the settle window for a blend, the day start for a USD peg; a cross peg follows its anchor's schedule. The bound row is the one with the greatest `COALESCE(binds_at, bar_end) <= E - 3h` (E as in ADR-0018), highest generation first, within 124 h. Rows from a source the policy excludes never bind.
5. Every served daily leg carries `fx_value_date` (the day the rate is for), `fx_rate_kind` (`reference`, `peg`, `official_dual_rate`) and `fx_confidence` (`normal`, `disputed`), merged across legs to the older date, the less exact kind and disputed if either is. A daily leg with no basis is withheld with `fx_leg_unavailable`. Under `massive` the fields are absent.
6. A daily leg is stale when the next publication after its value date is more than 6 h overdue: the next calendar day for a blend, the next TARGET business day for an ECB series or a peg crossed through it; a USD peg is never stale by age. `flags.stale` is the USD leg's stale OR this.
7. History before the flip is re-derived from the daily series once, after `switch_at`. The hourly rows stay in the tables as the archive of what was served; once flipped, the excluded-source filter keeps them from binding at any date.

## Invariant

- Money stays exact decimal text end to end: `TestPriceClosedFX_DailyRatesCarryTheirBasis` in `internal/api/v1/fx_basis_test.go`.
- A daily rate is never served without its value date and kind, and a withheld or unresolved currency is withheld: same test.
- A disputed rate is flagged `fx_confidence: disputed`: same test.
- Before `switch_at` every answer equals the `massive` answer, at `switch_at` the daily row binds, and setting `massive` back restores the prior answers: `TestForexPrimary_GoldenUnderBothValues` in `test/integration/pg_fx_switch_test.go`, `TestStoreFXReadPolicy_FlipsAtSwitchAt`, `TestWorker_SwitchPrimaryAt`, `TestFXFixingCache_DropsRowsWhenThePolicySwitches`.
- The flip is refused on a host without a future `switch_at`: `TestAnsibleForexStanza_RefusesTheDailyPrimaryWithoutASwitch`, `TestFXFlipConfig_WantsAFutureSwitch`.
- Daily staleness follows the publication calendar: `TestFXDailyStale`, `TestTARGETCalendar` in `internal/api/v1/fx_daily_stale_internal_test.go`.

## Consequences

- Closed fiat crosses carry up to a day of FX lag plus the 3 h fixing lag; intraday local-currency moves are not reflected. Accepted for display pricing; `/v1/price/tip` keeps the freshest live rate.
- Currencies no daily source publishes, or whose official rate is in dispute without a usable reference, are withheld rather than served.
- Until the history re-derivation completes, fiat history older than the live window is withheld, not wrong.
- A row inserted after it could already bind makes regions disagree about the buckets in between; `stellarindex_fx_fixings_late_insert` reports it.

## Evidence

`internal/storage/timescale/fx_read_policy.go`, `fx_fixings.go`; `internal/api/v1/fx_basis.go`, `fx_daily_stale.go`; `internal/sources/external/forex/primary.go`; `internal/ops/diagnostics/fx_flip_check.go`; `docs/methodology/local-currency-pricing.md`.
