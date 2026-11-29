-- 0246 up — seed fx_source_policy for every known fiat code except USD
-- (the base). Nothing reads it while forex.primary is massive.
--
--   provider ECB — the ECB's 29 reference-rate currencies (EUR included).
--   provider     — a home central bank instead of the blend: LBP (BDL),
--                  GMD (CBG), BWP (BOB), SCR (CBSSC), FJD (RBF); CDF (BCCCD)
--                  flagged disputed.
--   peg          — only pegs whose level the cited providers' published
--                  series match (to the precision each publishes).
--                  BHD (CBKKW 0.37608 vs SAMA 0.37705) and NPR (NRB's
--                  1.60075 midpoint, not 1.6) do not match and stay on
--                  the blend.
--   withhold     — JMD (BOJA's counter rate and the blend differ by about
--                  2.8%) and the withdrawn codes absent from the provider's
--                  current currency list.
--   blend        — everything else; DOP and DZD flagged disputed.
--
-- Dual-rate currencies carry rate_kind official_dual_rate: the rate is the
-- official one, not the parallel market's.
-- effective_from is 1999-01-01 (the start of the re-derived history) except
-- where a peg began later: SVC 2001-01-01, TMT 2009-01-01 at 2.85 then
-- 2015-01-01 at 3.5, CUP 2021-01-01. Before its first row a ticker has no
-- policy, so its rate is withheld.
-- Lock: inserts into 0245's empty table only. Old-binary-safe (rule 9).

BEGIN;

INSERT INTO fx_source_policy (ticker, effective_from, kind, provider_key, rate_kind, settle_hours, citation)
SELECT t, TIMESTAMPTZ '1999-01-01 00:00:00+00', 'provider', 'ECB', 'reference', 0,
       'European Central Bank euro foreign exchange reference rates (Frankfurter provider ECB, reference rate), '
       'https://www.ecb.europa.eu/stats/policy_and_exchange_rates/euro_reference_exchange_rates/html/index.en.html'
  FROM unnest(ARRAY[
      'AUD', 'BRL', 'CAD', 'CHF', 'CNY', 'CZK', 'DKK', 'EUR', 'GBP', 'HKD',
      'HUF', 'IDR', 'ILS', 'INR', 'ISK', 'JPY', 'KRW', 'MXN', 'MYR', 'NOK',
      'NZD', 'PHP', 'PLN', 'RON', 'SEK', 'SGD', 'THB', 'TRY', 'ZAR'
  ]) AS t;

INSERT INTO fx_source_policy (ticker, effective_from, kind, provider_key, rate_kind, confidence, settle_hours, citation, note) VALUES
    ('LBP', '1999-01-01 00:00:00+00', 'provider', 'BDL', 'official_dual_rate', 'normal', 24,
     'Banque du Liban official rate (Frankfurter provider BDL), https://www.bdl.gov.lb/currentrate.php',
     'The blend runs about 0.8% above BDL, pulled by cross-rate providers.'),
    ('GMD', '1999-01-01 00:00:00+00', 'provider', 'CBG', 'reference', 'normal', 24,
     'Central Bank of The Gambia indicative rate (Frankfurter provider CBG)',
     'The blend runs 1.2-1.4% above CBG.'),
    ('BWP', '1999-01-01 00:00:00+00', 'provider', 'BOB', 'reference', 'normal', 24,
     'Bank of Botswana daily rate (Frankfurter provider BOB); IMF, BIS and UST agree with it',
     'The blend runs 0.8-1.7% above BOB.'),
    ('SCR', '1999-01-01 00:00:00+00', 'provider', 'CBSSC', 'reference', 'normal', 24,
     'Central Bank of Seychelles mid rate (Frankfurter provider CBSSC)',
     'The blend runs about 1.6% below CBSSC.'),
    ('FJD', '1999-01-01 00:00:00+00', 'provider', 'RBF', 'reference', 'normal', 24,
     'Reserve Bank of Fiji mid rate (Frankfurter provider RBF)',
     'The blend runs about 0.6% from RBF.'),
    ('CDF', '1999-01-01 00:00:00+00', 'provider', 'BCCCD', 'reference', 'disputed', 24,
     'Banque Centrale du Congo indicative rate (Frankfurter provider BCCCD)',
     'Undetermined: the blend is about 0.8% from BCCCD and no second official series matches either.');

INSERT INTO fx_source_policy (ticker, effective_from, kind, peg_anchor, peg_ticker_units, peg_anchor_units,
                              witness_providers, rate_kind, settle_hours, citation) VALUES
    ('SAR', '1999-01-01 00:00:00+00', 'peg', 'USD', 3.75, 1, '{SAMA,IMF}', 'peg', 0,
     'Saudi Central Bank (Frankfurter provider SAMA, home) publishes 3.75 SAR per USD on every value date; IMF 3.75'),
    ('OMR', '1999-01-01 00:00:00+00', 'peg', 'USD', 1, 2.6008, '{CBO,IMF}', 'peg', 0,
     'Central Bank of Oman (Frankfurter provider CBO, home) publishes 0.3845 OMR per USD, 1/2.6008 at its 4 dp; IMF agrees'),
    ('QAR', '1999-01-01 00:00:00+00', 'peg', 'USD', 3.64, 1, '{IMF,BIS,UST}', 'peg', 0,
     'IMF, BIS and US Treasury (Frankfurter providers) publish 3.64 QAR per USD'),
    ('AED', '1999-01-01 00:00:00+00', 'peg', 'USD', 3.6725, 1, '{IMF}', 'peg', 0,
     'IMF representative rate (Frankfurter provider IMF) publishes 3.6725 AED per USD'),
    ('DJF', '1999-01-01 00:00:00+00', 'peg', 'USD', 177.721, 1, '{BDI}', 'peg', 0,
     'Banca d''Italia (Frankfurter provider BDI) publishes 177.72 DJF per USD, 177.721 at its 2 dp'),
    ('BSD', '1999-01-01 00:00:00+00', 'peg', 'USD', 1, 1, '{BDI,CBKKW,BIS,INFOREURO,HMRC}', 'peg', 0,
     'BDI, CBKKW, BIS, INFOREURO and HMRC (Frankfurter providers) publish 1 BSD per USD'),
    ('PAB', '1999-01-01 00:00:00+00', 'peg', 'USD', 1, 1, '{BDI,BIS,INFOREURO,HMRC}', 'peg', 0,
     'BDI, BIS, INFOREURO and HMRC (Frankfurter providers) publish 1 PAB per USD'),
    ('BBD', '1999-01-01 00:00:00+00', 'peg', 'USD', 2, 1, '{BDI,BIS,HMRC}', 'peg', 0,
     'BDI, BIS and HMRC (Frankfurter providers) publish 2 BBD per USD'),
    ('BZD', '1999-01-01 00:00:00+00', 'peg', 'USD', 2, 1, '{BDI,BIS}', 'peg', 0,
     'BDI and BIS (Frankfurter providers) publish 2 BZD per USD'),
    ('KYD', '1999-01-01 00:00:00+00', 'peg', 'USD', 1, 1.2, '{BIS}', 'peg', 0,
     'BIS (Frankfurter provider) publishes 0.83333 KYD per USD, 1/1.2 at its 5 dp; BDI''s 0.82 disagrees'),
    ('AWG', '1999-01-01 00:00:00+00', 'peg', 'USD', 1.79, 1, '{BDI,BIS,HMRC}', 'peg', 0,
     'BDI, BIS and HMRC (Frankfurter providers) publish 1.79 AWG per USD'),
    ('SVC', '2001-01-01 00:00:00+00', 'peg', 'USD', 8.75, 1, '{BDI,HMRC}', 'peg', 0,
     'Ley de Integracion Monetaria fixes 8.75 SVC per USD from 2001-01-01; BDI and HMRC (Frankfurter providers) publish 8.75'),
    ('TMT', '2009-01-01 00:00:00+00', 'peg', 'USD', 2.85, 1, '{CBR,CBU,BIS,INFOREURO}', 'official_dual_rate', 0,
     'Central Bank of Turkmenistan: the manat redenominated as TMT on 2009-01-01 at the official 2.85 TMT per USD'),
    ('TMT', '2015-01-01 00:00:00+00', 'peg', 'USD', 3.5, 1, '{CBR,CBU,BIS,INFOREURO}', 'official_dual_rate', 0,
     'Central Bank of Turkmenistan official rate 3.5 TMT per USD from 2015-01-01; CBR, CBU, BIS and INFOREURO (Frankfurter providers) publish 3.5'),
    ('CUP', '2021-01-01 00:00:00+00', 'peg', 'USD', 24, 1, '{CBR,CBU,INFOREURO,HMRC}', 'official_dual_rate', 0,
     'Banco Central de Cuba official rate 24 CUP per USD from the 2021-01-01 monetary unification; CBR, CBU, INFOREURO and HMRC (Frankfurter providers) publish 24; BCC''s other series is the informal market rate'),
    ('BAM', '1999-01-01 00:00:00+00', 'peg', 'EUR', 1.95583, 1, '{CBBH,NBS}', 'peg', 0,
     'Central Bank of Bosnia and Herzegovina (Frankfurter provider CBBH, home) middle rate holds 1.95583 BAM per EUR; NBS agrees'),
    ('XPF', '1999-01-01 00:00:00+00', 'peg', 'EUR', 1000, 8.38, '{BDI}', 'peg', 0,
     'Banca d''Italia (Frankfurter provider BDI) publishes 119.332 XPF per EUR, 1000/8.38 at its 3 dp'),
    ('KMF', '1999-01-01 00:00:00+00', 'peg', 'EUR', 491.96775, 1, '{BDI}', 'peg', 0,
     'Banca d''Italia (Frankfurter provider BDI) publishes 491.968 KMF per EUR, 491.96775 at its 3 dp'),
    ('CVE', '1999-01-01 00:00:00+00', 'peg', 'EUR', 110.265, 1, '{BDI,BNA}', 'peg', 0,
     'BDI and BNA (Frankfurter providers) publish 110.265 CVE per EUR'),
    ('MOP', '1999-01-01 00:00:00+00', 'peg', 'HKD', 1.03, 1, '{AMCM}', 'peg', 0,
     'Autoridade Monetaria de Macau (Frankfurter provider AMCM, home) publishes 1.03 MOP per HKD'),
    ('BND', '1999-01-01 00:00:00+00', 'peg', 'SGD', 1, 1, '{BNM,IMF,BDI}', 'peg', 0,
     'BNM, IMF and BDI (Frankfurter providers) publish 1 BND per SGD'),
    ('LSL', '1999-01-01 00:00:00+00', 'peg', 'ZAR', 1, 1, '{BDI}', 'peg', 0,
     'Banca d''Italia (Frankfurter provider BDI) publishes 1 LSL per ZAR'),
    ('NAD', '1999-01-01 00:00:00+00', 'peg', 'ZAR', 1, 1, '{BOTA,BDI}', 'peg', 0,
     'BOTA and BDI (Frankfurter providers) publish 1 NAD per ZAR'),
    ('SZL', '1999-01-01 00:00:00+00', 'peg', 'ZAR', 1, 1, '{BM,BDI}', 'peg', 0,
     'BM and BDI (Frankfurter providers) publish 1 SZL per ZAR');

INSERT INTO fx_source_policy (ticker, effective_from, kind, rate_kind, confidence, settle_hours, citation)
SELECT t, TIMESTAMPTZ '1999-01-01 00:00:00+00', 'blend', 'official_dual_rate', 'normal', 24,
       'Frankfurter v2 blended reference rate, https://api.frankfurter.dev/v2/rates; official rate, not the parallel market'
  FROM unnest(ARRAY['ARS', 'BOB', 'EGP', 'ETB', 'IQD', 'LYD', 'NGN', 'SDG']) AS t;

INSERT INTO fx_source_policy (ticker, effective_from, kind, rate_kind, confidence, settle_hours, citation)
SELECT t, TIMESTAMPTZ '1999-01-01 00:00:00+00', 'blend', 'reference', 'disputed', 24,
       'Frankfurter v2 blended reference rate, https://api.frankfurter.dev/v2/rates; no official series matches it'
  FROM unnest(ARRAY['DOP', 'DZD']) AS t;

INSERT INTO fx_source_policy (ticker, effective_from, kind, rate_kind, settle_hours, citation)
SELECT t, TIMESTAMPTZ '1999-01-01 00:00:00+00', 'blend', 'reference', 24,
       'Frankfurter v2 blended reference rate, https://api.frankfurter.dev/v2/rates'
  FROM unnest(ARRAY[
      'ALL', 'BDT', 'BHD', 'BIF', 'CLP', 'CNH', 'COP', 'CRC', 'GHS', 'GNF',
      'GTQ', 'GYD', 'HNL', 'HTG', 'KES', 'KHR', 'KWD', 'KZT', 'LAK', 'LKR',
      'LRD', 'MAD', 'MDL', 'MGA', 'MKD', 'MUR', 'MVR', 'MWK', 'MZN', 'NIO',
      'NPR', 'PEN', 'PGK', 'PKR', 'PYG', 'RSD', 'RUB', 'RWF', 'SOS', 'TJS',
      'TND', 'TTD', 'TWD', 'TZS', 'UAH', 'UGX', 'UYU', 'UZS', 'VES', 'VND',
      'YER', 'ZMW'
  ]) AS t;

INSERT INTO fx_source_policy (ticker, effective_from, kind, settle_hours, citation, note) VALUES
    ('JMD', '1999-01-01 00:00:00+00', 'withhold', 0,
     'Bank of Jamaica counter rate (Frankfurter provider BOJA) and the Frankfurter blend differ by about 2.8%',
     'Withheld until a BOJA series is chosen as the official rate.');

INSERT INTO fx_source_policy (ticker, effective_from, kind, settle_hours, citation)
SELECT t, TIMESTAMPTZ '1999-01-01 00:00:00+00', 'withhold', 0,
       'Withdrawn ISO 4217 code: absent from the Frankfurter /v2/currencies current list'
  FROM unnest(ARRAY['BGN', 'CYP', 'EEK', 'HRK', 'LTL', 'LVL', 'MTL', 'ROL', 'SIT', 'SKK', 'TRL']) AS t;

COMMIT;
