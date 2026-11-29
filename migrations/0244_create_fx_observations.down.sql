-- 0244 down — drop the FX observation tables and converge the API role's
-- grants back on 0240's.
-- The observations are re-fetchable for the provider's own history window
-- only; a down on a populated database loses older generations.

BEGIN;

CREATE OR REPLACE FUNCTION apply_api_role_grants() RETURNS void
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
DECLARE
    rw_tables CONSTANT regclass[] := ARRAY[
        'accounts', 'api_keys', 'api_usage_events', 'customer_webhooks',
        'fx_fixings', 'fx_quotes', 'invites', 'login_code_lockouts',
        'magic_link_tokens', 'price_alerts', 'sessions', 'source_entry_counts',
        'status_notices', 'usage_daily', 'users', 'webauthn_credentials',
        'webhook_deliveries'
    ]::regclass[];
    tbl regclass;
    seq regclass;
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'stellarindex_api') THEN
        RETURN;
    END IF;

    REVOKE ALL ON ALL TABLES IN SCHEMA public FROM stellarindex_api; -- migration-compat:ok 0213's converge: re-granted below in this transaction, a superset of what the released binary has
    REVOKE ALL ON ALL SEQUENCES IN SCHEMA public FROM stellarindex_api; -- migration-compat:ok 0213's converge: re-granted below in this transaction, a superset of what the released binary has

    GRANT USAGE ON SCHEMA public TO stellarindex_api;
    GRANT SELECT ON ALL TABLES IN SCHEMA public TO stellarindex_api;
    ALTER DEFAULT PRIVILEGES IN SCHEMA public GRANT SELECT ON TABLES TO stellarindex_api;

    FOREACH tbl IN ARRAY rw_tables LOOP
        EXECUTE format('GRANT INSERT, UPDATE, DELETE ON %s TO stellarindex_api', tbl);
    END LOOP;
    GRANT INSERT, UPDATE ON audit_log TO stellarindex_api;
    GRANT INSERT ON erased_account_slugs TO stellarindex_api;
    -- The revenue rollup upserts and never deletes.
    GRANT INSERT, UPDATE ON lending_revenue_usd_daily, lending_revenue_usd_coverage TO stellarindex_api;
    -- The emissions rollup replaces a day's rows, so a line that left the day is deleted.
    GRANT INSERT, UPDATE, DELETE ON lending_emissions_usd_daily TO stellarindex_api;
    GRANT INSERT, UPDATE ON lending_emissions_usd_coverage TO stellarindex_api;

    FOR seq IN
        SELECT DISTINCT d.objid::regclass
          FROM pg_depend d
          JOIN pg_class s ON s.oid = d.objid AND s.relkind = 'S'
         WHERE d.classid = 'pg_class'::regclass
           AND d.refclassid = 'pg_class'::regclass
           AND d.deptype IN ('a', 'i')
           AND d.refobjid = ANY (rw_tables || ARRAY['audit_log', 'erased_account_slugs']::regclass[])
    LOOP
        EXECUTE format('GRANT USAGE ON SEQUENCE %s TO stellarindex_api', seq);
    END LOOP;
END;
$$;

COMMENT ON FUNCTION apply_api_role_grants() IS
    'Converges role stellarindex_api on SELECT everywhere in public plus '
    'the writes the API process makes, table by table. No-op '
    'while the role does not exist. Migrations 0213, 0239 and 0240.';

SELECT apply_api_role_grants();

DROP TABLE IF EXISTS fx_observations;
DROP TABLE IF EXISTS fx_observation_fetches;
DROP FUNCTION IF EXISTS fx_observations_append_only();

COMMIT;
