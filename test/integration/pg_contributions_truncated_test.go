//go:build integration

package integration_test

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/storage/timescale"
)

// Migration 0243 on real TimescaleDB over a COMPRESSED chunk: a pre-0243 row reads truncated=false with no covered_from, an
// old-binary insert (no new columns) still lands, the writer stores a truncated breakdown with its covered_from and an upsert
// carries the mark, and the down drops both columns.
func TestPriceSourceContributions_Migration0243Truncated(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	dsn := startTimescale(t, ctx)
	if err := migrateUpToErr(dsn, 242); err != nil {
		t.Fatalf("migrate to 242: %v", err)
	}
	db := openContributionsDB(t, dsn)
	const oldIns = `INSERT INTO price_source_contributions (asset_id, quote_id, window_seconds, bucket, source, weight, trade_count) VALUES `
	execAll(t, ctx, db, oldIns+`('crypto:BTC','fiat:USD',3600,TIMESTAMPTZ '2025-01-15 00:00:00Z','binance',1,7)`)
	if n := scalarInt(t, ctx, db, `SELECT count(*) FROM (SELECT compress_chunk(c) FROM show_chunks('price_source_contributions') c) s`); n < 1 {
		t.Fatalf("compressed %d chunks, want the legacy chunk compressed", n)
	}

	if err := migrateUpToErr(dsn, 243); err != nil {
		t.Fatalf("migrate to 243 over a compressed chunk: %v", err)
	}
	if n := scalarInt(t, ctx, db, `SELECT count(*) FROM price_source_contributions
		 WHERE bucket = '2025-01-15 00:00:00Z' AND truncated = false AND covered_from IS NULL`); n != 1 {
		t.Fatalf("pre-0243 row: %d rows read truncated=false/covered_from NULL, want 1", n)
	}
	execAll(t, ctx, db, oldIns+`('crypto:BTC','fiat:USD',300,now(),'kraken',1,1)`) // old binary, new schema

	store, err := timescale.Open(ctx, dsn)
	if err != nil {
		t.Fatalf("store open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	bucket := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	coveredFrom := bucket.Add(-90 * time.Second)
	vol := "1234.5"
	rows := []timescale.PriceSourceContribution{
		{
			AssetID: "crypto:ETH", QuoteID: "fiat:USD", Window: 24 * time.Hour, Bucket: bucket, Source: "binance", Weight: "1",
			VolumeUSD: &vol, TradeCount: 10000, Truncated: true, CoveredFrom: &coveredFrom,
		},
		{AssetID: "crypto:ETH", QuoteID: "fiat:USD", Window: time.Hour, Bucket: bucket, Source: "binance", Weight: "1", TradeCount: 9},
	}
	if err := store.InsertPriceSourceContributions(ctx, rows); err != nil {
		t.Fatalf("insert: %v", err)
	}
	read := func(window int) (bool, sql.NullTime) {
		t.Helper()
		var trunc bool
		var from sql.NullTime
		if err := db.QueryRowContext(ctx, `SELECT truncated, covered_from FROM price_source_contributions
			 WHERE asset_id = 'crypto:ETH' AND window_seconds = $1 AND bucket = $2`, window, bucket).Scan(&trunc, &from); err != nil {
			t.Fatalf("read %d: %v", window, err)
		}
		return trunc, from
	}
	if trunc, from := read(86400); !trunc || !from.Valid || !from.Time.Equal(coveredFrom) {
		t.Errorf("truncated breakdown read back as truncated=%v covered_from=%v, want true %s", trunc, from, coveredFrom)
	}
	if trunc, from := read(3600); trunc || from.Valid {
		t.Errorf("complete breakdown read back as truncated=%v covered_from=%v, want false NULL", trunc, from)
	}
	rows[1].Truncated, rows[1].CoveredFrom = true, &coveredFrom
	if err := store.InsertPriceSourceContributions(ctx, rows[1:]); err != nil {
		t.Fatalf("upsert: %v", err)
	}
	if trunc, from := read(3600); !trunc || !from.Valid {
		t.Errorf("upsert left truncated=%v covered_from=%v, want the new mark", trunc, from)
	}

	if err := migrateUpToErr(dsn, 242); err != nil {
		t.Fatalf("migrate down to 242: %v", err)
	}
	if n := scalarInt(t, ctx, db, `SELECT count(*) FROM information_schema.columns
		 WHERE table_name = 'price_source_contributions' AND column_name IN ('truncated', 'covered_from')`); n != 0 {
		t.Errorf("down left %d of the 0243 columns", n)
	}
	execAll(t, ctx, db, oldIns+`('crypto:BTC','fiat:USD',300,now() + interval '1 second','kraken',1,1)`)
}
