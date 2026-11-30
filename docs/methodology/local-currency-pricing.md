---
title: Local-currency pricing
last_verified: 2026-11-30
status: current
---

# Local-currency pricing

How Stellar Index produces a price in your currency, and what that
number does and does not mean.

## The short version

For most currencies there is no market to observe. Nobody runs an
XLM/BRL order book of any size. So we compose two things we *do*
observe:

```
price(asset, BRL) = price(asset, USD) × rate_usd[BRL]
```

The USD price comes from our own aggregation across the venues we
ingest. The USD→BRL rate comes from our foreign-exchange feed. The
result is a derived value, and we label it as one.

## When you get an observed price instead

Three currencies have real markets in our data: **USD**, **EUR** and
**GBP** — Kraken quotes XLM directly in all three. USD and EUR also
trade on Binance, Bitstamp and Coinbase; GBP trades on Bitstamp too
(Binance has no XLM/GBP product). Every other currency, AUD, CAD and
CHF included, is derived.

Where a market backed by two or more venues exists, **you get the
market**. So `XLM/EUR` is a real volume-weighted average of real
trades, not `XLM/USD × USD→EUR`.

Where the only direct market is **one venue's** book, `/v1/price`,
`/v1/price/batch` and `/v1/oracle/x_last_price` serve the derivation instead, provided its USD leg
comes from at least two venues and neither leg is stale. One exchange's
book is weaker evidence than the aggregated USD price converted at an
FX fixing. If the derivation cannot be formed, the single-venue book is
served as before. Operators can turn this off with
`pricing_guard.disable_fiat_basis`.

You can tell which you received:

```json
"flags": { "triangulated": true }
```

`triangulated: true` means the number was composed rather than
observed. `false` means it came from trades.

## Provenance

A derived price credits both legs in `sources`:

```json
"sources": ["binance", "frankfurter", "sdex"]
```

`frankfurter` is the FX feed (daily central-bank reference rates;
`massive` on a deployment still on the hourly series); the rest are the
venues that set the USD price. If you are reconciling a number, those
are the inputs.

## Freshness, and what this is not for

The two legs have different clocks, and this matters:

- The **USD leg** is a closed-bucket aggregate, typically seconds old.
- The **FX rate** on `/v1/price` is a **daily reference rate** bound
  to the USD bucket's end: the newest rate that became binding at least
  3 hours before it. Each currency has a published source policy: the
  majors use the European Central Bank's reference rate, fixed on TARGET
  business days; a pegged currency uses its official peg; most others use
  a daily blend of central-bank reference rates that becomes binding once
  the day has settled. The same bucket therefore converts at the same
  rate whenever and wherever you ask. A rate can be over a day old (an
  ECB rate fixed on Friday serves until Monday's fix). After 124 hours
  without a newer rate the price is withheld (`errors/price-withheld`,
  "FX leg unavailable") rather than composed from a stale or a live
  rate. `/v1/price/tip` converts at the newest daily rate already
  binding, without the 3-hour lag, and labels it the same way.

`observed_at` on the response is the USD leg's timestamp — the market
observation the price derives from. The FX side is on the row itself:

```json
"fx_rate": "5.1837", "fx_as_of": "2026-09-30T16:00:00Z",
"fx_source": "frankfurter", "fx_resolution": "daily",
"fx_value_date": "2026-09-30", "fx_rate_kind": "reference", "fx_confidence": "normal",
"usd_leg": { "price": "0.2", "observed_at": "2026-10-01T12:01:00Z", "sources": ["sdex"] }
```

`usd_leg.price × fx_rate` is `price`. `fx_value_date` is the day the
rate is for. `fx_rate_kind` is `reference`, `peg` or
`official_dual_rate` (a country with more than one official rate).
`fx_confidence: disputed` marks a currency whose published rates
disagree materially; treat its local-currency price as indicative.
`flags.stale` is set when the USD leg is stale, or when the rate's next
publication is more than 6 hours overdue on its publisher's calendar
(TARGET business days for the ECB, weekdays for another central bank,
every day for the blend).
A deployment still on the hourly series binds an hourly close instead
(`fx_resolution: hourly`, no value-date fields), stale when it trails
its bind point by more than 4 hours outside the weekend close.

For displaying a balance in someone's local currency — the thing
wallets do — a daily FX fix is normal and is what you would get
anywhere else. **It is not a settlement rate.** Do not use it to
price a conversion you are about to execute, or to mark a book you
have to defend. For those, use an execution venue's own quote.

## What you will not get

- **A price we are withholding.** If a price is withheld — a
  scam-flagged issuer, a failed decimals check — it stays withheld in
  every currency. The conversion is not a way around it. You will get
  `errors/price-withheld`, whose title and detail name the gate that
  fired. Only a too-thin market points you at the raw surfaces
  (`/v1/observations`, `/v1/ohlc`, `/v1/history`) to judge it
  yourself; a flagged issuer's trades are not a price signal.
- **An invented rate.** A currency with no FX rate within the
  lookback of the bucket gets a 404 (`errors/price-withheld`, "FX leg
  unavailable") rather than a guess or today's live rate.
- **A rate with no reliable source.** Under daily reference rates, a
  currency with no reliable daily reference rate (JMD and CUP at
  present) is withheld in every currency surface, as is one with no
  source policy.
- **A price for an asset we cannot value in USD.** The USD leg is the
  anchor; without it there is nothing to convert.

## The XLM cross

This XLM cross is not limited to the series surfaces. When a declared
USD-pegged classic asset has no USD-quoted market under any spelling,
`/v1/price` derives it through XLM too — inside the same USD-leg
resolution a non-USD price for that asset depends on — so a BRL price
for such an asset can carry an XLM leg the formula above doesn't show.
It is flagged `triangulated` either way.

The series surfaces (`/v1/chart`, `/v1/history/since-inception`) carry
the same exception: when no USD-quoted market exists under any
spelling or declared-peg proxy, a series is derived through XLM — the
asset's XLM series multiplied bucket by bucket by XLM's series in the
requested fiat. The USD peg's own USD series can only come from
there.

## Currency coverage

133 currency codes are accepted (the ADR-0010 allow-list); roughly
109 carry live FX rates. A code that parses but has no rate returns
404 rather than a fabricated number.

## Design record

The decision, the alternatives, and why USD is the anchor:
[ADR-0051](../adr/0051-usd-anchored-fiat-derivation.md); when a
single-venue book yields to the derivation:
[ADR-0053](../adr/0053-fiat-price-basis-rule.md); how the daily FX rate
is chosen, labelled and judged stale:
[ADR-0054](../adr/0054-daily-reference-fx-rule.md).
