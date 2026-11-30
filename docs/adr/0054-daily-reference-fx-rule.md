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
2. `forex.primary` selects the fiat series: `massive` (the hourly series of ADR-0018) or `frankfurter` (daily reference rates). `frankfurter` takes effect at `forex.switch_at`, one UTC midnight shared by every host; before it every read is the `massive` read, and the switch in a running process equals a restart after it. The binaries accept a past `switch_at`, so a restart after the instant is unchanged. `stellarindex-ops config-check -live` refuses a `switch_at` that is not in the future unless the live file already carries it, and refuses any other `switch_at` on a host already switched (only `massive` leaves it): a serving host that missed the instant does not switch late, and the fleet converges by rolling back to `massive` everywhere, then setting one new future instant. A host with no live config accepts it, having served nothing. The archival-node role renders `frankfurter` only when `stellarindex_forex_switch_at` is set. In the 24 h before `switch_at` the worker writes the daily rows, binding no earlier than `switch_at` − 3 h, so the bucket ending at `switch_at` binds one and no earlier bucket does. Setting `massive` back and restarting is the rollback, bounded by Decision 7.
3. Per currency, the newest `fx_source_policy` row whose `effective_from` is not after the bucket's UTC day decides the source: `provider` (one central bank's series; the majors use the ECB reference rate), `blend` (the daily blend), `peg` (an official peg, written a day ahead and witnessed) or `withhold`. A currency with `withhold`, or with no row, is never served.
4. A daily row binds at its `binds_at`: the fix time for a provider series, the bar end plus the settle window for a blend, the day start for a USD peg; a cross peg follows its anchor's schedule. The bound row is the one with the greatest `COALESCE(binds_at, bar_end) <= E - 3h` (E as in ADR-0018), highest generation first, within 124 h. Rows from a source the policy excludes never bind.
5. Every served daily leg carries `fx_value_date` (the day the rate is for), `fx_rate_kind` (`reference`, `peg`, `official_dual_rate`) and `fx_confidence` (`normal`, `disputed`), merged across legs to the older date, the less exact kind and disputed if either is. A daily leg with no basis is withheld with `fx_leg_unavailable`. `/v1/price/tip` converts at the newest daily row already in force and labels it the same way. Under `massive` the fields are absent. One request reads one policy.
6. A daily leg is stale when the next publication after its value date is more than 6 h overdue: the next calendar day for a blend, the next TARGET business day for an ECB series or a peg crossed through it, the next weekday for another central bank's series (no per-bank holiday calendar: its holiday reads stale); a USD peg is never stale by age. `flags.stale` is the USD leg's stale OR this.
7. History before the flip is re-derived from the daily series once, after `switch_at`. The hourly rows stay in the tables as the archive of what was served; once flipped, the excluded-source filter keeps them from binding at any date. A rollback to `massive` does not restore every prior answer. No daily row in `fx_fixings` binds under it and no hourly bar was written while switched, so a closed fiat cross in [switch, rollback) binds the last pre-switch hourly bar within its lookback and is withheld beyond it. `massive` excludes nothing in `fx_quotes`, so the daily rows written since the switch are read there (the worker's seed, history) until hourly rows replace them. The re-derive overwrites `fx_quotes` in place after copying each original to `fx_quotes_archive`, so after it is applied a rollback serves the re-derived history for the buckets it overwrote; the hourly values there are kept only in the archive, and no tool restores them.

## Invariant

- Money stays exact decimal text end to end: `TestPriceClosedFX_DailyRatesCarryTheirBasis` in `internal/api/v1/fx_basis_test.go`.
- A daily rate is never served without its value date and kind, and a withheld or unresolved currency is withheld: same test.
- A disputed rate is flagged `fx_confidence: disputed`: same test.
- Before `switch_at` every answer equals the `massive` answer, at `switch_at` the daily row binds, and setting `massive` back reads under the hourly rule again (bounded as Decision 7 states): `TestForexPrimary_GoldenUnderBothValues` in `test/integration/pg_fx_switch_test.go`, `TestStoreFXReadPolicy_FlipsAtSwitchAt`, `TestWorker_SwitchPrimaryAt`, `TestFXFixingCache_DropsRowsWhenThePolicySwitches`, `TestSelectFXFixing_HourlyRuleNeverBindsDailyRows`, `TestTick_DailySnapPricesOnlyFromTheSwitch`.
- A switch in a running process serves what a restart would, and buckets from `switch_at` bind the staged daily row: `TestForexSwitch_InProcessEqualsRestart` in `cmd/stellarindex-api/internal/wiring`.
- After a re-derive a rollback serves the re-derived rows: `TestRederiveFXQuotes_RollbackServesTheRederivedHistory`.
- The switch is opt-in per host and never adopted late: `TestAnsibleForexStanza_OptsInWithTheSwitch`, `TestConfigCheck`, `TestFXFlipConfig_WantsAFutureSwitch`.
- One request reads one policy, and the tip labels its daily legs: `TestBindFXFixings_OnePolicyPerRequest`, `TestPriceClosedFX_DailyRatesCarryTheirBasis`.
- Daily staleness follows the publication calendar: `TestFXDailyStale`, `TestTARGETCalendar` in `internal/api/v1/fx_daily_stale_internal_test.go`.

## Consequences

- Closed fiat crosses carry up to a day of FX lag plus the 3 h fixing lag; intraday local-currency moves are not reflected. Accepted for display pricing; `/v1/price/tip` converts at the newest daily row in force, without the 3 h lag, answered from the API's last fixings load L only while L is at most 20 s (the fixing ingest slack) old and from the store after that, so a row committed at C is served by every tip read from C + 20 s.
- Currencies no daily source publishes, or whose official rate is in dispute without a usable reference, are withheld rather than served.
- Until the history re-derivation completes, fiat history older than the live window is withheld, not wrong.
- `fx_fixings.provider` names the central bank whose series a row follows: a provider-series row's own, and a cross peg's anchor's, whose calendar judges its staleness. It is NULL for a blend, a USD peg, a cross peg on a blend and the hourly series; migration 0247's column comment, which says NULL for every non-provider row, predates cross pegs carrying it.
- A row inserted after it could already bind makes regions disagree about the buckets in between; `stellarindex_fx_fixings_late_insert` reports it.

## Evidence

`internal/storage/timescale/fx_read_policy.go`, `fx_fixings.go`; `internal/api/v1/fx_basis.go`, `fx_daily_stale.go`; `internal/sources/external/forex/primary.go`; `internal/ops/diagnostics/fx_flip_check.go`; `docs/methodology/local-currency-pricing.md`.
