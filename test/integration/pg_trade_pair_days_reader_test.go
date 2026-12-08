//go:build integration

package integration_test

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/canonical"
	"github.com/Stellar-Index/StellarIndex/internal/sources/soroswap"
	"github.com/Stellar-Index/StellarIndex/internal/storage/timescale"
)

// TestTradePairDays_ReaderMatchesTheFullWalk: once trade_pair_days is marked built, LatestTradesForPair answers a market with no recent
// trade from its latest recorded day, and returns exactly what the long walk returns for every history, bound and limit.
func TestTradePairDays_ReaderMatchesTheFullWalk(t *testing.T) {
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

	midnight := time.Now().UTC().Truncate(24 * time.Hour)
	ago := func(days, hour int) time.Time {
		return midnight.AddDate(0, 0, -days).Add(time.Duration(hour) * time.Hour)
	}
	quote := mustSorobanAsset(t, 0x7f)
	market := func(i int) canonical.Pair { return mustPair(mustSorobanAsset(t, byte(0x90+i)), quote) }
	flip := func(p canonical.Pair) canonical.Pair { return mustPair(p.Quote, p.Base) }

	const (
		oneOld = iota
		twoDays
		storedFlipped
		neverTraded
		zeroAmountLatest
		recentOnly
		bothDirections
		sameDay
		markets
	)
	n := 0
	put := func(p canonical.Pair, ts time.Time) canonical.Trade {
		n++
		tr := pairDayTrade(t, soroswap.SourceName, n, p, ts)
		if err := store.InsertTrade(ctx, tr); err != nil {
			t.Fatalf("InsertTrade: %v", err)
		}
		return tr
	}
	put(market(oneOld), ago(30, 6))
	put(market(twoDays), ago(60, 6))
	put(market(twoDays), ago(30, 6))
	put(flip(market(storedFlipped)), ago(30, 6))
	put(market(zeroAmountLatest), ago(40, 6))
	zero := put(market(zeroAmountLatest), ago(10, 6))
	put(market(recentOnly), ago(3, 6))
	put(market(bothDirections), ago(30, 6))
	put(flip(market(bothDirections)), ago(20, 6))
	for _, h := range []int{3, 6, 18} {
		put(market(sameDay), ago(30, h))
	}
	// The trigger recorded this day at insert; the walk skips a zero-amount trade.
	if _, err := db.ExecContext(ctx, `UPDATE trades SET base_amount = 0 WHERE tx_hash = $1`, zero.TxHash); err != nil {
		t.Fatalf("zero the latest trade: %v", err)
	}
	compressAllChunks(t, ctx, db, "trades", 4)

	bounds := map[string]time.Time{
		"unbounded":      {},
		"400 days":       ago(400, 0),
		"after the last": ago(25, 0),
		"inside the day": ago(30, 12),
		"day boundary":   ago(30, 0),
		"next midnight":  ago(29, 0),
	}
	read := func(s *timescale.Store) map[string]string {
		got := map[string]string{}
		for i := range markets {
			for _, p := range []canonical.Pair{market(i), flip(market(i))} {
				for name, since := range bounds {
					for _, limit := range []int{1, 3} {
						rows, err := s.LatestTradesForPair(ctx, p, limit, since)
						if err != nil {
							t.Fatalf("LatestTradesForPair market %d %s limit %d: %v", i, name, limit, err)
						}
						line := ""
						for _, r := range rows {
							line += fmt.Sprintf("%s@%s %s/%s %s;", r.TxHash, r.Timestamp.UTC().Format(time.RFC3339), r.Pair.Base, r.Pair.Quote, r.BaseAmount)
						}
						got[fmt.Sprintf("market %d flipped=%t since=%s limit=%d", i, p != market(i), name, limit)] = line
					}
				}
			}
		}
		return got
	}

	walk := read(store) // no marker: every miss of the recent window takes the long walk
	if got := walk[fmt.Sprintf("market %d flipped=false since=unbounded limit=1", oneOld)]; got == "" {
		t.Fatal("the long walk found no trade for the 30-day-old market")
	}
	if err := store.MarkTradePairDaysBuilt(ctx); err != nil {
		t.Fatalf("MarkTradePairDaysBuilt: %v", err)
	}
	fresh, err := timescale.OpenServing(ctx, dsn, 30*time.Second)
	if err != nil {
		t.Fatalf("OpenServing: %v", err)
	}
	defer func() { _ = fresh.Close() }()
	byDay := read(fresh)
	for k, want := range walk {
		if byDay[k] != want {
			t.Errorf("%s:\n  by day %q\n  walk   %q", k, byDay[k], want)
		}
	}

	// With the marker, a market absent from trade_pair_days reads as never traded: the table is what answers.
	if _, err := db.ExecContext(ctx, `DELETE FROM trade_pair_days WHERE base_asset = $1 AND quote_asset = $2`,
		market(oneOld).Base.String(), market(oneOld).Quote.String()); err != nil {
		t.Fatalf("delete the market's days: %v", err)
	}
	rows, err := fresh.LatestTradesForPair(ctx, market(oneOld), 1, time.Time{})
	if err != nil || len(rows) != 0 {
		t.Fatalf("market with no recorded day: %d rows, %v; want none", len(rows), err)
	}

	// Without the trigger the table can fall behind, so the marker alone is not trusted: the long walk answers again.
	if _, err := db.ExecContext(ctx, `DROP TRIGGER trade_pair_days_track ON trades`); err != nil {
		t.Fatalf("drop the trigger: %v", err)
	}
	rows, err = fresh.LatestTradesForPair(ctx, market(oneOld), 1, time.Time{})
	if err != nil || len(rows) != 1 {
		t.Fatalf("with the trigger gone: %d rows, %v; want the long walk's trade", len(rows), err)
	}
}
