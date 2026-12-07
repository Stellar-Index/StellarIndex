-- 0249 up — per-market trade days, kept by a trigger.
--
-- The last-trade price fallback walks `trades` back over a long bound
-- for a market with no recent trade. Planning that walk touches every
-- chunk in the bound, so a dormant market costs tens of milliseconds
-- before it reads a row, and a batch of them misses the latency
-- objective.
--
-- trade_pair_days records the UTC days on which a (base_asset,
-- quote_asset) market traded, so a reader can skip the walk for a
-- market with no day in the bound, or bound it at the latest day.
--
-- The table is append-only and has NO unique key, on purpose. The
-- trigger checks for a row at or after the trade's day and inserts one
-- only when none is visible. A unique key or an upsert would make every
-- trade take the market's row lock (ON CONFLICT locks the row even when
-- its WHERE is false), serialising a busy market and letting two
-- batches that touch the same two markets in different order deadlock.
-- Without one, concurrent writers can only add duplicate rows, which
-- do not change max(day).
--
-- The table never under-reports: a row is skipped only when a visible
-- row already covers the day, and that row is either committed and
-- never deleted, or belongs to this transaction and rolls back with the
-- trade. It can over-report (a deleted trade, a rolled-back writer's
-- duplicate), which costs a reader one walk and nothing else.
--
-- The trigger fires on UPDATE OF base_asset, quote_asset, ts as well as
-- INSERT: the trades upsert can move a stored trade to another market.
--
-- Trades written before this migration are not in the table. A reader
-- may rely on a market's absence only once trade_pair_days_built holds
-- its row, which the one-off build writes after it has covered every
-- chunk. A load that bypasses triggers (replica role, data-only
-- restore) must delete that row and rebuild.
--
-- CREATE TRIGGER takes SHARE ROW EXCLUSIVE on trades and its chunks,
-- which waits for in-flight writers and blocks new ones for its
-- duration; lock_timeout fails the migration cleanly if it cannot get
-- there, and it is safe to retry.
--
-- Additive; old-binary-safe (rule 9): old binaries keep the walk and
-- their writes still pass through the trigger.

BEGIN;

SET LOCAL lock_timeout = '5s';

CREATE TABLE trade_pair_days (
    base_asset  text NOT NULL,
    quote_asset text NOT NULL,
    day         date NOT NULL
);

CREATE INDEX trade_pair_days_pair_day_idx
    ON trade_pair_days (base_asset, quote_asset, day DESC);

CREATE TABLE trade_pair_days_built (
    only_row boolean     PRIMARY KEY DEFAULT true CHECK (only_row),
    built_at timestamptz NOT NULL DEFAULT now()
);

CREATE FUNCTION trade_pair_days_track() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    d date := (NEW.ts AT TIME ZONE 'UTC')::date;
BEGIN
    IF TG_OP = 'UPDATE'
       AND NEW.base_asset = OLD.base_asset
       AND NEW.quote_asset = OLD.quote_asset
       AND NEW.ts = OLD.ts THEN
        RETURN NULL;
    END IF;
    IF NOT EXISTS (
        SELECT 1 FROM trade_pair_days
         WHERE base_asset = NEW.base_asset
           AND quote_asset = NEW.quote_asset
           AND day >= d
    ) THEN
        INSERT INTO trade_pair_days (base_asset, quote_asset, day)
        VALUES (NEW.base_asset, NEW.quote_asset, d);
    END IF;
    RETURN NULL;
END
$$;

CREATE TRIGGER trade_pair_days_track
    AFTER INSERT OR UPDATE OF base_asset, quote_asset, ts ON trades
    FOR EACH ROW EXECUTE FUNCTION trade_pair_days_track();

COMMIT;
