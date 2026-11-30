-- 0245 up — fx_source_policy: how each fiat ticker's reference rate is
-- resolved under the daily FX primary.
--
-- One row per (ticker, effective_from); the row with the greatest
-- effective_from at or before an instant governs it. Policy changes only by
-- migration, so every region resolves identically.
--
--   kind blend     — the provider's blended reference rate.
--   kind provider  — one named contributor's series (provider_key), e.g. a
--                    home central bank or the ECB.
--   kind peg       — peg_ticker_units of ticker = peg_anchor_units of
--                    peg_anchor, exactly. Two exact decimals because a peg
--                    such as 1000 XPF = 8.38 EUR has no finite decimal
--                    rate; the resolver divides with big.Rat.
--   kind withhold  — no rate is served.
--
-- witness_providers are the series a peg row is checked against before it
-- is written. settle_hours is how long a value date's rate may still be
-- revised before it binds (0 for ECB and pegs). Every row cites where its
-- rule comes from; the CHECK refuses an empty citation.
--
-- The table is append-only (trigger from 0244): a policy change is a new
-- effective_from. Lock: new table only. Old-binary-safe (rule 9): the
-- previous binary does not read it.

BEGIN;

CREATE TABLE fx_source_policy (
    ticker             text        NOT NULL CHECK (ticker ~ '^[A-Z]{3}$'),
    effective_from     timestamptz NOT NULL,
    kind               text        NOT NULL CHECK (kind IN ('blend', 'peg', 'provider', 'withhold')),
    peg_anchor         text        CHECK (peg_anchor ~ '^[A-Z]{3}$'),
    peg_ticker_units   numeric     CHECK (peg_ticker_units > 0),
    peg_anchor_units   numeric     CHECK (peg_anchor_units > 0),
    provider_key       text        CHECK (provider_key <> ''),
    witness_providers  text[]      NOT NULL DEFAULT '{}',
    rate_kind          text        NOT NULL DEFAULT 'reference'
                                   CHECK (rate_kind IN ('reference', 'peg', 'official_dual_rate')),
    confidence         text        NOT NULL DEFAULT 'normal' CHECK (confidence IN ('normal', 'disputed')),
    settle_hours       integer     NOT NULL DEFAULT 24 CHECK (settle_hours BETWEEN 0 AND 72),
    citation           text        NOT NULL CHECK (btrim(citation) <> ''),
    note               text,
    CHECK ((kind = 'peg') = (peg_anchor IS NOT NULL)),
    CHECK ((kind = 'peg') = (peg_ticker_units IS NOT NULL AND peg_anchor_units IS NOT NULL)),
    CHECK ((kind = 'provider') = (provider_key IS NOT NULL)),
    CHECK (peg_anchor IS DISTINCT FROM ticker),
    PRIMARY KEY (ticker, effective_from)
);

COMMENT ON TABLE fx_source_policy IS
    'Per-ticker resolution rule for the daily FX primary (blend, provider, '
    'peg or withhold), versioned by effective_from and changed only by '
    'migration. Append-only. Migration 0245.';

CREATE TRIGGER fx_source_policy_append_only  -- migration-compat:ok table created in this migration; no released binary writes it
    BEFORE UPDATE OR DELETE ON fx_source_policy
    FOR EACH ROW EXECUTE FUNCTION fx_observations_append_only();

CREATE TRIGGER fx_source_policy_no_truncate  -- migration-compat:ok table created in this migration; no released binary writes it
    BEFORE TRUNCATE ON fx_source_policy
    FOR EACH STATEMENT EXECUTE FUNCTION fx_observations_append_only();

COMMIT;
