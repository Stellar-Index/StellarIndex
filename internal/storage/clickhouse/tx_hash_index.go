package clickhouse

import (
	"context"
	"fmt"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
)

// txHashIndexBackfillQuery backs BackfillTxHashIndex's per-window INSERT...SELECT. FINAL on the source: stellar.transactions is
// ReplacingMergeTree(ingested_at), so a re-ingested window can hold un-merged duplicate PARTS and without FINAL the INSERT
// would index the STALE tx_hash beside the corrected one; FINAL is bounded by the ledger_seq window. The ARRAY JOIN indexes a
// fee bump's inner hash beside its outer one, as tx_hash_lookup_inner_mv does.
const txHashIndexBackfillQuery = `INSERT INTO stellar.tx_hash_lookup (tx_hash, ledger_seq, tx_index)
	SELECT unhex(h), ledger_seq, tx_index FROM stellar.transactions FINAL
	ARRAY JOIN arrayFilter(x -> x != '', [tx_hash, inner_tx_hash]) AS h
	WHERE ledger_seq >= ? AND ledger_seq <= ?`

// BackfillTxHashIndex fills stellar.tx_hash_lookup from stellar.transactions in inclusive windows via server-side INSERT...SELECT; an interrupt loses at most one window and a re-run is idempotent.
func BackfillTxHashIndex(ctx context.Context, addr string, from, to, window uint32, logf func(format string, args ...any)) error {
	if from == 0 || to < from || window == 0 {
		return fmt.Errorf("clickhouse: tx-hash-index backfill: need 0 < from <= to and window > 0 (got from=%d to=%d window=%d)", from, to, window)
	}
	conn, err := openRead(ctx, addr)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()

	return runWindowedBackfill(ctx, conn, from, to, window, "tx-hash-index",
		func(ctx context.Context, conn driver.Conn, lo, hi uint32) error {
			return conn.Exec(ctx, txHashIndexBackfillQuery, lo, hi)
		}, logf)
}

// TxHashLookupViews is the state of the two views feeding tx_hash_lookup.
type TxHashLookupViews struct {
	Complete bool          // both exist
	Identity string        // changes when either is dropped, recreated or altered
	Age      time.Duration // since the later one was created or altered, by the server's clock
}

// ReadTxHashLookupViews reads TxHashLookupViews.
func ReadTxHashLookupViews(ctx context.Context, addr string) (TxHashLookupViews, error) {
	var v TxHashLookupViews
	conn, err := openRead(ctx, addr)
	if err != nil {
		return v, err
	}
	defer func() { _ = conn.Close() }()
	var n uint64
	var age int64
	if err := conn.QueryRow(ctx, `SELECT count(),
			arrayStringConcat(arraySort(groupArray(concat(name, ' ', toString(uuid), ' ', toString(metadata_modification_time)))), ', '),
			toInt64(dateDiff('second', max(metadata_modification_time), now()))
		FROM system.tables WHERE database = 'stellar' AND name IN ('tx_hash_lookup_mv', 'tx_hash_lookup_inner_mv')`).Scan(&n, &v.Identity, &age); err != nil {
		return v, fmt.Errorf("clickhouse: tx_hash_lookup views: %w", err)
	}
	v.Complete, v.Age = n == 2, time.Duration(age)*time.Second
	return v, nil
}

// MarkTxHashIndexCovered records that tx_hash_lookup holds every transaction in [from, to] so an index miss is authoritative; call only after a genesis-to-tip BackfillTxHashIndex succeeded.
func MarkTxHashIndexCovered(ctx context.Context, addr string, from, to uint32) error {
	conn, err := openRead(ctx, addr)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	if err := conn.Exec(ctx,
		`INSERT INTO stellar.tx_hash_lookup_coverage (covered_from, covered_to) VALUES (?, ?)`, from, to); err != nil {
		return fmt.Errorf("clickhouse: tx-hash-index coverage marker: %w", err)
	}
	return nil
}

// runWindowedBackfill walks [from, to] in windows of `window` ledgers, running exec once per window and reporting the exact resume point.
// Shared by BackfillTxHashIndex and BackfillContractInstanceChanges; keep the resume wording identical: operators paste `-from %d` back
// in on restart.
func runWindowedBackfill(ctx context.Context, conn driver.Conn, from, to, window uint32, label string, exec func(ctx context.Context, conn driver.Conn, lo, hi uint32) error, logf func(format string, args ...any)) error {
	start := time.Now()
	for lo := from; ; {
		hi := ledgerWindowHi(lo, to, window)
		wStart := time.Now()
		if err := exec(ctx, conn, lo, hi); err != nil {
			return fmt.Errorf("clickhouse: %s window [%d,%d]: %w — resume with -from %d", label, lo, hi, err, lo)
		}
		logf("window [%d,%d] done in %s (total %s; resume point -from %d)",
			lo, hi, time.Since(wStart).Round(time.Second), time.Since(start).Round(time.Second), hi+1)
		if hi >= to {
			return nil
		}
		lo = hi + 1
	}
}
