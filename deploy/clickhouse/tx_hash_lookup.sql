-- si-apply-scope: operator
--
-- NOT applied by any bootstrap. An operator runs this against an EXISTING
-- deployment. A FRESH host's deploy/clickhouse/tier1_schema.sql already
-- declares everything below.
--
-- stellar.tx_hash_lookup replaces stellar.tx_hash_index: the same rows keyed on
-- the raw 32-byte hash instead of 64 hex characters. The reader serves
-- GET /v1/tx/{hash} from it only while stellar.tx_hash_lookup_coverage holds a
-- row; otherwise it takes the bloom scan, which is right but slow. The row
-- vouches for every OUTER hash in its range; a fee bump's inner hash is indexed
-- only where stellar.transactions carries inner_tx_hash.
--
-- *** ORDERING *** on a deployment with history. The indexer, the aggregator, the
-- api and stellarindex-ops all read or fill this table.
--   1. Apply this file. The views index every later transaction.
--   2. With a stellarindex-ops of the release that reads the new table (an older one
--      fills tx_hash_index instead):
--        stellarindex-ops ch-txindex-backfill -full -write
--      It refuses a lake with a missing ledger, and writes the coverage row when it
--      completes. A run resumed with -from writes none: insert it by hand once step 3
--      passes, with <tip> the last ledger compared:
--        INSERT INTO stellar.tx_hash_lookup_coverage (covered_from, covered_to) VALUES (2, <tip>);
--   3. Run the comparison at the bottom. If it differs, TRUNCATE the coverage table.
--      If it matches, check that the coverage table holds a row: without one every
--      lookup takes the scan.
--   4. Deploy the release. A process that started before step 1 keeps "table absent"
--      until it is restarted.
--   5. Once no older binary runs or may be rolled back to, drop the old objects, views first:
--        DROP VIEW stellar.tx_hash_index_mv;
--        DROP VIEW stellar.tx_hash_index_inner_mv;
--        DROP TABLE stellar.tx_hash_index;
--        DROP TABLE stellar.tx_hash_index_coverage;
--
-- Whenever tx_hash_lookup is dropped and recreated, TRUNCATE
-- stellar.tx_hash_lookup_coverage too: a stale marker over an emptied index
-- makes every historical hash lookup answer not-found.

CREATE TABLE IF NOT EXISTS stellar.tx_hash_lookup_coverage
(
    covered_from UInt32,
    covered_to   UInt32,
    completed_at DateTime DEFAULT now()
)
ENGINE = MergeTree
ORDER BY (covered_from, covered_to);

CREATE TABLE IF NOT EXISTS stellar.tx_hash_lookup
(
    tx_hash     FixedString(32),
    ledger_seq  UInt32,
    tx_index    UInt32,
    ingested_at DateTime DEFAULT now()
)
ENGINE = ReplacingMergeTree(ingested_at)
ORDER BY tx_hash;

CREATE MATERIALIZED VIEW IF NOT EXISTS stellar.tx_hash_lookup_mv
TO stellar.tx_hash_lookup AS
SELECT unhex(tx_hash) AS tx_hash, ledger_seq, tx_index FROM stellar.transactions;

CREATE MATERIALIZED VIEW IF NOT EXISTS stellar.tx_hash_lookup_inner_mv
TO stellar.tx_hash_lookup AS
SELECT unhex(inner_tx_hash) AS tx_hash, ledger_seq, tx_index FROM stellar.transactions
WHERE inner_tx_hash != '';

-- Verify (step 3). Both queries must print the same three columns for every
-- million ledgers up to the covered tip: equal counts and checksums mean the
-- table holds exactly the hashes, ledgers and positions the transactions do.
-- Each is one pass over about 11 B rows on r1, so run them under the heavy-job wrapper.
-- SELECT intDiv(ledger_seq, 1000000) AS m, count(),
--        sum(cityHash64(toFixedString(unhex(h), 32), ledger_seq, tx_index))
--   FROM stellar.transactions FINAL ARRAY JOIN arrayFilter(x -> x != '', [tx_hash, inner_tx_hash]) AS h
--  WHERE ledger_seq <= {tip:UInt32} GROUP BY m ORDER BY m;
-- SELECT intDiv(ledger_seq, 1000000) AS m, count(), sum(cityHash64(tx_hash, ledger_seq, tx_index))
--   FROM stellar.tx_hash_lookup FINAL WHERE ledger_seq <= {tip:UInt32} GROUP BY m ORDER BY m;
