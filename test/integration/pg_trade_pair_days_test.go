//go:build integration

package integration_test

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/canonical"
	"github.com/Stellar-Index/StellarIndex/internal/sources/phoenix"
	"github.com/Stellar-Index/StellarIndex/internal/sources/soroswap"
	"github.com/Stellar-Index/StellarIndex/internal/storage/timescale"
)

// pairDayTrade builds a storable trade of pair at ts whose identity is unique per (source, n).
func pairDayTrade(t *testing.T, source string, n int, pair canonical.Pair, ts time.Time) canonical.Trade {
	t.Helper()
	return canonical.Trade{
		Source:      source,
		Ledger:      uint32(61_000_000 + n),
		TxHash:      hashLit(fmt.Sprintf("%x", 0xd0000000+n)),
		OpIndex:     0,
		Timestamp:   ts,
		Pair:        pair,
		BaseAmount:  amountLit(t, "842000000"),
		QuoteAmount: amountLit(t, "1242000000"),
	}
}

// pairDays returns the recorded days of pair, newest first, duplicates included.
func pairDays(t *testing.T, ctx context.Context, db *sql.DB, base, quote string) []string {
	t.Helper()
	rows, err := db.QueryContext(ctx, `SELECT day::text FROM trade_pair_days
		WHERE base_asset = $1 AND quote_asset = $2 ORDER BY day DESC`, base, quote)
	if err != nil {
		t.Fatalf("read trade_pair_days: %v", err)
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var d string
		if err := rows.Scan(&d); err != nil {
			t.Fatalf("scan day: %v", err)
		}
		out = append(out, d)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read trade_pair_days: %v", err)
	}
	return out
}

func wantPairDays(t *testing.T, ctx context.Context, db *sql.DB, what string, pair canonical.Pair, want ...string) {
	t.Helper()
	got := pairDays(t, ctx, db, pair.Base.String(), pair.Quote.String())
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("%s: trade_pair_days = %v, want %v", what, got, want)
	}
}

// cloneTradeSQL inserts a copy of the stored trade with tx_hash $1 under tx_hash $2 and base_asset $3: a raw write the
// test can run inside its own transaction.
const cloneTradeSQL = `INSERT INTO trades
	SELECT (jsonb_populate_record(NULL::trades, to_jsonb(t) || jsonb_build_object('tx_hash', $2::text, 'base_asset', $3::text))).*
	  FROM trades t WHERE t.tx_hash = $1 AND t.ts = $4`

// TestTradePairDays_EveryWritePathRecordsTheDay: each writer of trades, into a compressed chunk and across more rows than one
// statement holds, leaves the market's UTC day in trade_pair_days, once.
func TestTradePairDays_EveryWritePathRecordsTheDay(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	dsn := startTimescale(t, ctx)
	applyMigrations(t, dsn)
	store, err := timescale.OpenServing(ctx, dsn, 60*time.Second)
	if err != nil {
		t.Fatalf("OpenServing: %v", err)
	}
	defer func() { _ = store.Close() }()
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer func() { _ = db.Close() }()

	day := time.Now().UTC().Add(-30 * 24 * time.Hour).Truncate(24 * time.Hour).Add(6 * time.Hour)
	dayText := day.Format("2006-01-02")
	seedPair := mustPair(mustSorobanAsset(t, 0x51), mustSorobanAsset(t, 0x52))
	if err := store.InsertTrade(ctx, pairDayTrade(t, soroswap.SourceName, 1, seedPair, day)); err != nil {
		t.Fatalf("InsertTrade seed: %v", err)
	}
	wantPairDays(t, ctx, db, "single insert", seedPair, dayText)
	compressAllChunks(t, ctx, db, "trades", 1)

	// More rows than one INSERT statement carries, all one market on one day, into the compressed chunk.
	batchPair := mustPair(mustSorobanAsset(t, 0x53), mustSorobanAsset(t, 0x54))
	const batchRows = 5200
	batch := make([]canonical.Trade, 0, batchRows)
	for i := range batchRows {
		batch = append(batch, pairDayTrade(t, soroswap.SourceName, 100+i, batchPair, day.Add(time.Duration(i)*time.Second)))
	}
	if err := store.BatchInsertTrades(ctx, batch); err != nil {
		t.Fatalf("BatchInsertTrades into a compressed chunk: %v", err)
	}
	wantPairDays(t, ctx, db, "batch insert into a compressed chunk", batchPair, dayText)

	singlePair := mustPair(mustSorobanAsset(t, 0x55), mustSorobanAsset(t, 0x56))
	if err := store.InsertTrade(ctx, pairDayTrade(t, soroswap.SourceName, 9000, singlePair, day.Add(time.Hour))); err != nil {
		t.Fatalf("InsertTrade into a compressed chunk: %v", err)
	}
	wantPairDays(t, ctx, db, "single insert into a compressed chunk", singlePair, dayText)

	// The COPY path: a source with no stored row in the range.
	copyPair := mustPair(mustSorobanAsset(t, 0x57), mustSorobanAsset(t, 0x58))
	copyDay := day.Add(-45 * 24 * time.Hour)
	bulk := make([]canonical.Trade, 0, 300)
	for i := range 300 {
		bulk = append(bulk, pairDayTrade(t, phoenix.SourceName, 20000+i, copyPair, copyDay.Add(time.Duration(i)*time.Second)))
	}
	res, err := store.BulkBackfillTrades(ctx, bulk, timescale.BulkBackfillOptions{})
	if err != nil {
		t.Fatalf("BulkBackfillTrades: %v", err)
	}
	if res.Path != timescale.BulkBackfillPathCopy {
		t.Fatalf("bulk run fell back to %q (%s); the COPY path is what this asserts", res.Path, res.FallbackReason)
	}
	wantPairDays(t, ctx, db, "COPY", copyPair, copyDay.Format("2006-01-02"))

	// An older trade of a market that already has a later day adds nothing; a later one adds its day.
	if err := store.InsertTrade(ctx, pairDayTrade(t, soroswap.SourceName, 9001, seedPair, day.Add(-9*24*time.Hour))); err != nil {
		t.Fatalf("InsertTrade older: %v", err)
	}
	wantPairDays(t, ctx, db, "older trade after a later day", seedPair, dayText)
	later := day.Add(3 * 24 * time.Hour)
	if err := store.InsertTrade(ctx, pairDayTrade(t, soroswap.SourceName, 9002, seedPair, later)); err != nil {
		t.Fatalf("InsertTrade later: %v", err)
	}
	wantPairDays(t, ctx, db, "later trade", seedPair, later.Format("2006-01-02"), dayText)

	// A deleted trade keeps its day: the table may over-report, never under-report.
	if _, err := db.ExecContext(ctx, `DELETE FROM trades WHERE base_asset = $1 AND ts = $2`, seedPair.Base.String(), later); err != nil {
		t.Fatalf("delete trade: %v", err)
	}
	wantPairDays(t, ctx, db, "after a delete", seedPair, later.Format("2006-01-02"), dayText)
}

// TestTradePairDays_UpdateRollbackAndConcurrency: an update that moves a trade to another market records the new market;
// a rolled-back write leaves no day; two transactions writing the same two markets in opposite order both commit.
func TestTradePairDays_UpdateRollbackAndConcurrency(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	dsn := startTimescale(t, ctx)
	applyMigrations(t, dsn)
	store, err := timescale.OpenServing(ctx, dsn, 30*time.Second)
	if err != nil {
		t.Fatalf("OpenServing: %v", err)
	}
	defer func() { _ = store.Close() }()
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer func() { _ = db.Close() }()

	ts := time.Now().UTC().Add(-48 * time.Hour).Truncate(time.Second)
	dayText := ts.Format("2006-01-02")
	pair := mustPair(mustSorobanAsset(t, 0x61), mustSorobanAsset(t, 0x62))
	seed := pairDayTrade(t, soroswap.SourceName, 1, pair, ts)
	if err := store.InsertTrade(ctx, seed); err != nil {
		t.Fatalf("InsertTrade: %v", err)
	}
	quote := pair.Quote.String()
	days := func(base string) []string { return pairDays(t, ctx, db, base, quote) }

	// Rolled back, whole transaction and to a savepoint: no day survives.
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	if _, err := tx.ExecContext(ctx, cloneTradeSQL, seed.TxHash, hashLit("ab01"), "rolled-back", ts); err != nil {
		t.Fatalf("clone in tx: %v", err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatalf("rollback: %v", err)
	}
	if got := days("rolled-back"); len(got) != 0 {
		t.Fatalf("a rolled-back trade left days %v", got)
	}
	tx, err = db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	if _, err := tx.ExecContext(ctx, `SAVEPOINT s`); err != nil {
		t.Fatalf("savepoint: %v", err)
	}
	if _, err := tx.ExecContext(ctx, cloneTradeSQL, seed.TxHash, hashLit("ab02"), "savepoint-undone", ts); err != nil {
		t.Fatalf("clone in savepoint: %v", err)
	}
	if _, err := tx.ExecContext(ctx, `ROLLBACK TO SAVEPOINT s`); err != nil {
		t.Fatalf("rollback to savepoint: %v", err)
	}
	if _, err := tx.ExecContext(ctx, cloneTradeSQL, seed.TxHash, hashLit("ab03"), "savepoint-kept", ts); err != nil {
		t.Fatalf("clone after savepoint: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit: %v", err)
	}
	if got := days("savepoint-undone"); len(got) != 0 {
		t.Fatalf("a savepoint-undone trade left days %v", got)
	}
	if got := days("savepoint-kept"); fmt.Sprint(got) != fmt.Sprint([]string{dayText}) {
		t.Fatalf("committed trade after a savepoint rollback: days %v, want [%s]", got, dayText)
	}

	// An update that moves the trade to another market records it there.
	if _, err := db.ExecContext(ctx, `UPDATE trades SET base_asset = 'moved-here' WHERE tx_hash = $1 AND ts = $2`, hashLit("ab03"), ts); err != nil {
		t.Fatalf("move trade: %v", err)
	}
	if got := days("moved-here"); fmt.Sprint(got) != fmt.Sprint([]string{dayText}) {
		t.Fatalf("moved trade: days %v, want [%s]", got, dayText)
	}

	// Two transactions write markets A,B and B,A interleaved; neither blocks on the other, both commit.
	stepCtx, stepCancel := context.WithTimeout(ctx, 20*time.Second)
	defer stepCancel()
	tx1, err := db.BeginTx(stepCtx, nil)
	if err != nil {
		t.Fatalf("begin tx1: %v", err)
	}
	defer func() { _ = tx1.Rollback() }()
	tx2, err := db.BeginTx(stepCtx, nil)
	if err != nil {
		t.Fatalf("begin tx2: %v", err)
	}
	defer func() { _ = tx2.Rollback() }()
	steps := []struct {
		tx     *sql.Tx
		hash   string
		market string
	}{
		{tx1, hashLit("c101"), "market-a"},
		{tx2, hashLit("c201"), "market-b"},
		{tx1, hashLit("c102"), "market-b"},
		{tx2, hashLit("c202"), "market-a"},
	}
	for _, s := range steps {
		if _, err := s.tx.ExecContext(stepCtx, cloneTradeSQL, seed.TxHash, s.hash, s.market, ts); err != nil {
			t.Fatalf("interleaved write of %s: %v", s.market, err)
		}
	}
	if err := tx1.Commit(); err != nil {
		t.Fatalf("commit tx1: %v", err)
	}
	if err := tx2.Commit(); err != nil {
		t.Fatalf("commit tx2: %v", err)
	}
	for _, m := range []string{"market-a", "market-b"} {
		got := days(m)
		if len(got) == 0 || got[0] != dayText {
			t.Fatalf("%s after two concurrent writers: days %v, want %s at least once", m, got, dayText)
		}
	}
}

// TestTradePairDays_ChunksOlderThanTheMigrationGetTheTrigger: a chunk that existed, and was compressed, before 0249 records
// the days of trades written into it afterwards.
func TestTradePairDays_ChunksOlderThanTheMigrationGetTheTrigger(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	dsn := startTimescale(t, ctx)
	applyMigrationsUpTo(t, dsn, 248)
	store, err := timescale.OpenServing(ctx, dsn, 30*time.Second)
	if err != nil {
		t.Fatalf("OpenServing: %v", err)
	}
	defer func() { _ = store.Close() }()
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer func() { _ = db.Close() }()

	day := time.Now().UTC().Add(-20 * 24 * time.Hour).Truncate(24 * time.Hour).Add(6 * time.Hour)
	before := mustPair(mustSorobanAsset(t, 0x71), mustSorobanAsset(t, 0x72))
	if err := store.InsertTrade(ctx, pairDayTrade(t, soroswap.SourceName, 1, before, day)); err != nil {
		t.Fatalf("InsertTrade before 0249: %v", err)
	}
	compressAllChunks(t, ctx, db, "trades", 1)
	applyMigrations(t, dsn)

	wantPairDays(t, ctx, db, "a trade stored before the migration", before)
	after := mustPair(mustSorobanAsset(t, 0x73), mustSorobanAsset(t, 0x74))
	if err := store.InsertTrade(ctx, pairDayTrade(t, soroswap.SourceName, 2, after, day.Add(time.Hour))); err != nil {
		t.Fatalf("InsertTrade into the older chunk: %v", err)
	}
	wantPairDays(t, ctx, db, "a trade written into a chunk older than the migration", after, day.Format("2006-01-02"))
}
