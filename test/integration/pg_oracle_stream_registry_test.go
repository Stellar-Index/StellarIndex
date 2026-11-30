//go:build integration

package integration_test

import (
	"context"
	"database/sql"
	"io"
	"log/slog"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/Stellar-Index/StellarIndex/internal/aggregate/oraclestreams"
	"github.com/Stellar-Index/StellarIndex/internal/canonical"
	"github.com/Stellar-Index/StellarIndex/internal/obs"
	"github.com/Stellar-Index/StellarIndex/internal/sources/external/scale"
	"github.com/Stellar-Index/StellarIndex/internal/storage/timescale"
)

const (
	regSource   = "redstone-registry-it"
	regOffchain = "coingecko-registry-it"
	regC1       = "CA526YREGISTRYFIXTUREONE"
	regC2       = "CBMGLKREGISTRYFIXTURETWO"
)

func insertOracleUpdate(t *testing.T, ctx context.Context, db *sql.DB, source string, contract any, ledger int, asset, quote string, ts time.Time) {
	t.Helper()
	hash := strings.Repeat("0", 56) + ts.Format("15040500")[:8]
	if _, err := db.ExecContext(ctx, `
		INSERT INTO oracle_updates (source, contract_id, ledger, tx_hash, op_index, ts, asset, quote, price, decimals)
		VALUES ($1, $2, $3, $4, 0, $5, $6, $7, 1, 8)`,
		source, contract, ledger, hash, ts, asset, quote); err != nil {
		t.Fatalf("insert oracle_updates %s %s/%s: %v", source, asset, quote, err)
	}
}

type streamRegistryRow struct {
	contract string
	ledger   int
	mapped   bool
	acked    bool
	lastSeen time.Time
}

func readStreamRegistry(t *testing.T, ctx context.Context, db *sql.DB) map[string]streamRegistryRow {
	t.Helper()
	rows, err := db.QueryContext(ctx, `SELECT source, contract_id, asset, quote, first_seen_ledger, mapped,
		acknowledged_at IS NOT NULL, last_seen_ts FROM oracle_stream_registry`)
	if err != nil {
		t.Fatalf("read registry: %v", err)
	}
	defer func() { _ = rows.Close() }()
	out := map[string]streamRegistryRow{}
	for rows.Next() {
		var src, asset, quote string
		var r streamRegistryRow
		if err := rows.Scan(&src, &r.contract, &asset, &quote, &r.ledger, &r.mapped, &r.acked, &r.lastSeen); err != nil {
			t.Fatalf("scan registry: %v", err)
		}
		out[src+"|"+r.contract+"|"+asset+"|"+quote] = r
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestOracleStreamRegistry_SeedThenFirstSightings(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	dsn := startTimescale(t, ctx)
	applyMigrations(t, dsn)
	store, err := timescale.Open(ctx, dsn)
	if err != nil {
		t.Fatalf("store open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	db := store.DB()

	now := time.Now().UTC().Truncate(time.Second)
	insertOracleUpdate(t, ctx, db, regSource, regC1, 1000, "crypto:BTC", "fiat:USD", now.Add(-48*time.Hour))
	insertOracleUpdate(t, ctx, db, regSource, regC2, 1001, "crypto:BTC", "fiat:USD", now.Add(-47*time.Hour))
	insertOracleUpdate(t, ctx, db, regSource, regC1, 1002, "raw:USPC", "fiat:USD", now.Add(-46*time.Hour))
	insertOracleUpdate(t, ctx, db, regOffchain, nil, 0, "crypto:ETH", "fiat:USD", now.Add(-45*time.Hour))
	insertOracleUpdate(t, ctx, db, regSource, regC1, 900, "crypto:OLD", "fiat:USD", now.Add(-10*24*time.Hour))

	w := oraclestreams.New(store, oraclestreams.Options{Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err := w.RunOnce(ctx); err != nil {
		t.Fatalf("seed run: %v", err)
	}
	seeded := readStreamRegistry(t, ctx, db)
	if len(seeded) != 4 {
		t.Fatalf("seed wrote %d rows, want 4 (the 10-day-old stream is outside the bounded lookback): %v", len(seeded), seeded)
	}
	for k, r := range seeded {
		if !r.acked {
			t.Errorf("seeded row %s is not pre-acknowledged", k)
		}
	}
	if r, ok := seeded[regOffchain+"||crypto:ETH|fiat:USD"]; !ok || r.ledger != 0 {
		t.Errorf("off-chain stream = %+v (present %v), want contract_id '' and ledger 0", r, ok)
	}
	if r := seeded[regSource+"|"+regC1+"|raw:USPC|fiat:USD"]; r.mapped {
		t.Error("raw:USPC registered as mapped")
	}
	if got := testutil.ToFloat64(obs.OracleStreamFirstSeenTotal.WithLabelValues(regSource, "false")); got != 0 {
		t.Errorf("seed counted %v unmapped first sightings, want 0", got)
	}

	// A new unmapped feed and a later publication of a held stream.
	insertOracleUpdate(t, ctx, db, regSource, regC1, 2000, "raw:NEWFEED", "fiat:USD", now.Add(-time.Minute))
	insertOracleUpdate(t, ctx, db, regSource, regC2, 2001, "crypto:BTC", "fiat:USD", now.Add(-30*time.Second))
	if err := w.RunOnce(ctx); err != nil {
		t.Fatalf("second run: %v", err)
	}
	after := readStreamRegistry(t, ctx, db)
	newRow, ok := after[regSource+"|"+regC1+"|raw:NEWFEED|fiat:USD"]
	if !ok || newRow.acked || newRow.mapped || newRow.ledger != 2000 {
		t.Fatalf("new raw stream = %+v (present %v), want unacknowledged, unmapped, first_seen_ledger 2000", newRow, ok)
	}
	if got := after[regSource+"|"+regC2+"|crypto:BTC|fiat:USD"].lastSeen; !got.Equal(now.Add(-30 * time.Second)) {
		t.Errorf("held stream last_seen_ts = %s, want it advanced to %s", got, now.Add(-30*time.Second))
	}
	if got := testutil.ToFloat64(obs.OracleStreamFirstSeenTotal.WithLabelValues(regSource, "false")); got != 1 {
		t.Errorf("unmapped first sightings = %v, want 1", got)
	}
	if got := testutil.ToFloat64(obs.OracleUnmappedStreams.WithLabelValues(regSource)); got != 1 {
		t.Errorf("unmapped gauge = %v, want 1", got)
	}

	checkRegistryInsertReturning(t, ctx, store, now)

	// The runbook's acknowledge statement clears the gauge on the next run.
	if _, err := db.ExecContext(ctx, `UPDATE oracle_stream_registry SET acknowledged_at = now()
		WHERE source = $1 AND contract_id = $2 AND asset = $3 AND quote = $4 AND acknowledged_at IS NULL`,
		regSource, regC1, "raw:NEWFEED", "fiat:USD"); err != nil {
		t.Fatalf("acknowledge: %v", err)
	}
	if err := w.RunOnce(ctx); err != nil {
		t.Fatalf("third run: %v", err)
	}
	if got := testutil.ToFloat64(obs.OracleUnmappedStreams.WithLabelValues(regSource)); got != 0 {
		t.Errorf("unmapped gauge after acknowledge = %v, want 0", got)
	}
}

// OracleStreamFirstSeen returns each registry row's first_seen_ts under its (source, contract, asset, quote) key (empty
// contract for an off-chain source), and omits a stream the registry never held.
func TestOracleStreamRegistry_FirstSeenRead(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	dsn := startTimescale(t, ctx)
	applyMigrations(t, dsn)
	store, err := timescale.Open(ctx, dsn)
	if err != nil {
		t.Fatalf("store open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	first := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
	_, err = store.RegisterOracleStreams(ctx, []timescale.OracleStream{
		{Source: regSource, ContractID: regC1, Asset: "crypto:BTC", Quote: "fiat:USD", FirstLedger: 10, FirstTS: first, LastTS: first.Add(time.Hour), Mapped: true},
		{Source: regOffchain, Asset: "raw:NOTACOIN", Quote: "fiat:USD", FirstLedger: 0, FirstTS: first.Add(time.Minute), LastTS: first.Add(time.Minute)},
	}, nil)
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	got, err := store.OracleStreamFirstSeen(ctx)
	if err != nil {
		t.Fatalf("OracleStreamFirstSeen: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("read %d rows, want 2: %v", len(got), got)
	}
	if ts := got[timescale.OracleStreamKey{Source: regSource, ContractID: regC1, Asset: "crypto:BTC", Quote: "fiat:USD"}]; !ts.Equal(first) {
		t.Errorf("on-chain first_seen = %s, want %s (not last_seen_ts)", ts, first)
	}
	if ts := got[timescale.OracleStreamKey{Source: regOffchain, Asset: "raw:NOTACOIN", Quote: "fiat:USD"}]; !ts.Equal(first.Add(time.Minute)) {
		t.Errorf("off-chain first_seen = %s, want %s", ts, first.Add(time.Minute))
	}
	if _, ok := got[timescale.OracleStreamKey{Source: regSource, ContractID: regC1, Asset: "crypto:ETH", Quote: "fiat:USD"}]; ok {
		t.Error("a stream the registry never held was returned")
	}

	// Forget deletes exactly the named rows, matching the empty contract of an off-chain row, and skips a key not held.
	n, err := store.ForgetOracleStreams(ctx, []timescale.OracleStreamKey{
		{Source: regOffchain, Asset: "raw:NOTACOIN", Quote: "fiat:USD"},
		{Source: regOffchain, Asset: "raw:NEVERHELD", Quote: "fiat:USD"},
	})
	if err != nil || n != 1 {
		t.Fatalf("ForgetOracleStreams = %d, %v; want 1 row", n, err)
	}
	if got, err = store.OracleStreamFirstSeen(ctx); err != nil || len(got) != 1 {
		t.Fatalf("after forget: %d rows, %v; want only the on-chain row", len(got), err)
	}
}

// OracleSeriesWindow returns every row of the named streams inside the trailing 7 days and up to now, none of another
// source, quote or asset, none older and none future-dated.
func TestOracleSeriesWindow(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	dsn := startTimescale(t, ctx)
	applyMigrations(t, dsn)
	store, err := timescale.Open(ctx, dsn)
	if err != nil {
		t.Fatalf("store open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	now := time.Now().UTC().Truncate(time.Second)
	raw, err := canonical.NewOracleRawAsset("EUROB")
	if err != nil {
		t.Fatal(err)
	}
	row := func(source, ccy string, price int64, at time.Time) canonical.OracleUpdate {
		return canonical.OracleUpdate{
			Source: source, TxHash: scale.SyntheticTxHash(source + ccy + at.String()), Timestamp: at,
			Asset: raw, Quote: canonical.Asset{Type: canonical.AssetFiat, Code: ccy}, Price: canonical.NewAmount(big.NewInt(price)), Decimals: 8,
		}
	}
	for _, u := range []canonical.OracleUpdate{
		row("etherfuse", "EUR", 103380600, now.Add(-2*time.Hour)),
		row("etherfuse", "EUR", 103380600, now.Add(-time.Hour)),
		row("etherfuse", "EUR", 103380000, now.Add(-8*24*time.Hour)),
		row("etherfuse", "EUR", 999900000, now.Add(48*time.Hour)),
		row("etherfuse", "USD", 103380600, now.Add(-time.Hour)),
		row("spiko", "EUR", 103380600, now.Add(-time.Hour)),
	} {
		if err := store.InsertOracleUpdate(ctx, u); err != nil {
			t.Fatalf("insert: %v", err)
		}
	}
	got, err := store.OracleSeriesWindow(ctx, []timescale.OracleStreamKey{{Source: "etherfuse", Asset: "raw:EUROB", Quote: "fiat:EUR"}})
	if err != nil {
		t.Fatalf("OracleSeriesWindow: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("rows = %+v, want the two etherfuse EUR rows inside the window", got)
	}
	for _, u := range got {
		if u.Source != "etherfuse" || u.Quote.Code != "EUR" || u.Asset != raw || u.Decimals != 8 || u.Price.String() != "103380600" {
			t.Errorf("row %+v", u)
		}
	}
}

// RETURNING yields only rows the call inserted, the read honours its bounds, and the CHECK refuses a raw row marked mapped.
func checkRegistryInsertReturning(t *testing.T, ctx context.Context, store *timescale.Store, now time.Time) {
	t.Helper()
	recent, err := store.OracleStreamsObserved(ctx, now.Add(-time.Hour), now)
	if err != nil {
		t.Fatalf("OracleStreamsObserved: %v", err)
	}
	if len(recent) != 2 {
		t.Fatalf("bounded read returned %d streams, want the 2 published in the last hour: %+v", len(recent), recent)
	}
	for i := range recent {
		recent[i].Mapped = oraclestreams.Mapped(recent[i].Asset, recent[i].Quote)
	}
	again, err := store.RegisterOracleStreams(ctx, recent, nil)
	if err != nil || len(again) != 0 {
		t.Fatalf("re-registering held streams returned %+v, %v; want none", again, err)
	}
	fresh := timescale.OracleStream{
		Source: regSource, ContractID: regC2, Asset: "crypto:SOL", Quote: "fiat:USD",
		FirstLedger: 3000, FirstTS: now, LastTS: now, Mapped: true,
	}
	added, err := store.RegisterOracleStreams(ctx, append(recent, fresh), nil)
	if err != nil || len(added) != 1 || added[0].Asset != "crypto:SOL" || added[0].FirstLedger != 3000 {
		t.Fatalf("registering one new stream returned %+v, %v; want exactly crypto:SOL", added, err)
	}
	bad := fresh
	bad.Asset, bad.Mapped = "raw:LIE", true
	if _, err := store.RegisterOracleStreams(ctx, []timescale.OracleStream{bad}, nil); err == nil {
		t.Fatal("a raw: stream marked mapped was accepted; the mapped CHECK is missing")
	}
}
