-- 0246 down — remove 0246's seed rows. The append-only trigger refuses
-- DELETE, so it is disabled for this transaction only (the migration role
-- owns the table); a policy row any later migration added is kept.

BEGIN;

ALTER TABLE fx_source_policy DISABLE TRIGGER fx_source_policy_append_only;

DELETE FROM fx_source_policy -- lint-down-delete:ok removes only 0246's own seed rows
 WHERE effective_from = TIMESTAMPTZ '1999-01-01 00:00:00+00'
    OR (ticker, effective_from) IN (('SVC', TIMESTAMPTZ '2001-01-01 00:00:00+00'), ('TMT', TIMESTAMPTZ '2009-01-01 00:00:00+00'),
                                    ('TMT', TIMESTAMPTZ '2015-01-01 00:00:00+00'), ('CUP', TIMESTAMPTZ '2021-01-01 00:00:00+00'));

ALTER TABLE fx_source_policy ENABLE TRIGGER fx_source_policy_append_only;

COMMIT;
