//go:build integration

package integration_test

import (
	"context"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	v1 "github.com/Stellar-Index/StellarIndex/internal/api/v1"
	"github.com/Stellar-Index/StellarIndex/internal/canonical"
	"github.com/Stellar-Index/StellarIndex/internal/storage/timescale"
)

// countingMarketsAdapter counts the store listing scans behind the API cache.
type countingMarketsAdapter struct {
	apiMarketsAdapter
	scans atomic.Int64
}

func (r *countingMarketsAdapter) AllPools(ctx context.Context, filter timescale.PoolsFilter, cursor string, limit int, order timescale.MarketsOrder) ([]v1.Pool, string, error) {
	r.scans.Add(1)
	return r.apiMarketsAdapter.AllPools(ctx, filter, cursor, limit, order)
}

// TestPoolsAssetPagesFromSnapshotMatchFilteredQuery: a /v1/pools first page filtered by asset, base, quote or base+quote and cut in
// memory from the DEX-wide snapshot holds exactly the rows, order (ties included), fields and next cursor of the store's filtered
// query, for every XLM alias form, both orientations of a pair and an asset with no pools.
func TestPoolsAssetPagesFromSnapshotMatchFilteredQuery(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	dsn := startTimescale(t, ctx)
	applyMigrations(t, dsn)
	store, err := timescale.Open(ctx, dsn)
	if err != nil {
		t.Fatalf("store open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	db := store.DB()

	const (
		usdc = "USDC-GA5ZSEJYB37JRC5AVCIA5MOP4RHTM335X2KGX3IHOJAPP5RE34K4KZVN"
		aqua = "AQUA-GBNZILSTVQZ4R7IKQDGHYGY2QXL5QOFJYQMXPKWRRM5PAV7Y4M67AQUA"
		zero = "ZERO-GA5ZSEJYB37JRC5AVCIA5MOP4RHTM335X2KGX3IHOJAPP5RE34K4KZVN"
	)
	xlmSAC := canonical.NativeSACContractID()
	now := time.Now().UTC()
	// Three XLM/USDC pools tie at $30 across both orientations and the SAC spelling.
	for i := range 3 {
		seedGrainTrade(t, ctx, db, 600+i, "sdex", now.Add(-30*time.Minute), "native", usdc, "10", "1", "10")
	}
	seedGrainTrade(t, ctx, db, 610, "soroswap", now.Add(-25*time.Minute), xlmSAC, usdc, "30", "3", "30")
	seedGrainTrade(t, ctx, db, 611, "aquarius", now.Add(-20*time.Minute), usdc, "native", "3", "30", "30")
	// Two AQUA pools tie at $5; a third has no USD volume.
	seedGrainTrade(t, ctx, db, 620, "sdex", now.Add(-15*time.Minute), aqua, "native", "50", "5", "5")
	seedGrainTrade(t, ctx, db, 621, "soroswap", now.Add(-15*time.Minute), aqua, usdc, "50", "5", "5")
	seedGrainTrade(t, ctx, db, 622, "phoenix", now.Add(-15*time.Minute), aqua, "native", "50", "5", "0")
	// crypto:XLM is an XLM alias the fold leaves unfolded, so it is its own pool but every XLM spelling's page lists it.
	seedGrainTrade(t, ctx, db, 623, "sdex", now.Add(-15*time.Minute), "crypto:XLM", aqua, "1", "10", "2")
	seedGrainTrade(t, ctx, db, 630, "sdex", now.Add(-10*time.Minute), "crypto:ETH", "fiat:USD", "1", "20", "20")
	if _, err := db.ExecContext(ctx, `CALL refresh_continuous_aggregate('pools_per_source_1h', NULL, NULL)`); err != nil {
		t.Fatalf("refresh pools_per_source_1h: %v", err)
	}

	direct := apiMarketsAdapter{s: store}
	up := &countingMarketsAdapter{apiMarketsAdapter: direct}
	cache := v1.NewCachedMarketsReader(up, time.Minute)
	order := timescale.MarketsOrderVolume24hDesc
	sources := v1.DexSourceNames()
	served := map[string]int{}
	assets := []string{"native", xlmSAC, "crypto:XLM", usdc, aqua, zero}
	var filters []timescale.PoolsFilter
	for _, a := range assets {
		filters = append(filters, timescale.PoolsFilter{Sources: sources, Asset: a},
			timescale.PoolsFilter{Sources: sources, Base: a}, timescale.PoolsFilter{Sources: sources, Quote: a})
		for _, b := range assets {
			filters = append(filters, timescale.PoolsFilter{Sources: sources, Base: a, Quote: b})
		}
	}
	for _, filter := range filters {
		for _, limit := range []int{1, 2, 3, 100} {
			want, wantNext, err := direct.AllPools(ctx, filter, "", limit, order)
			if err != nil {
				t.Fatalf("filter=%+v limit=%d: filtered query: %v", filter, limit, err)
			}
			got, gotNext, err := cache.AllPools(ctx, filter, "", limit, order)
			if err != nil {
				t.Fatalf("filter=%+v limit=%d: snapshot: %v", filter, limit, err)
			}
			if !reflect.DeepEqual(got, want) || gotNext != wantNext {
				t.Errorf("filter=%+v limit=%d:\n snapshot %+v next %q\n filtered %+v next %q", filter, limit, got, gotNext, want, wantNext)
			}
			if limit == 100 {
				served[filter.Asset+"|"+filter.Base+"|"+filter.Quote] = len(got)
			}
		}
	}
	for key, n := range map[string]int{
		"native||": 6, xlmSAC + "||": 6, "crypto:XLM||": 6, usdc + "||": 4, aqua + "||": 4, zero + "||": 0,
		"|native|" + usdc: 3, "|" + usdc + "|" + xlmSAC: 3, "||" + usdc: 4, "|" + usdc + "|": 0, "|" + zero + "|native": 0,
	} {
		if served[key] != n {
			t.Errorf("asset|base|quote=%s: %d pools, want %d (fixture)", key, served[key], n)
		}
	}
	if n := up.scans.Load(); n != 1 {
		t.Errorf("store listing scans = %d, want 1 snapshot for every filtered page", n)
	}

	// Page 2, read through the per-key cursor path with the snapshot's page-1 cursor, continues it with no gap or repeat.
	for _, filter := range []timescale.PoolsFilter{
		{Sources: sources, Asset: "native"},
		{Sources: sources, Quote: usdc},
		{Sources: sources, Base: "crypto:XLM"},
		{Sources: sources, Base: usdc, Quote: "native"},
	} {
		all, _, err := direct.AllPools(ctx, filter, "", 100, order)
		if err != nil {
			t.Fatal(err)
		}
		first, next, err := cache.AllPools(ctx, filter, "", 2, order)
		if err != nil || next == "" {
			t.Fatalf("filter=%+v page 1: next %q err %v, want a cursor", filter, next, err)
		}
		second, _, err := cache.AllPools(ctx, filter, next, 100, order)
		if err != nil {
			t.Fatalf("filter=%+v page 2: %v", filter, err)
		}
		if got := append(first, second...); !reflect.DeepEqual(got, all) {
			t.Errorf("filter=%+v page 1 + page 2 =\n %+v\nwant the one-page listing\n %+v", filter, got, all)
		}
	}

	// 1,800 more pools, every 10 tied on volume, so pages are cut at the route's default and maximum limits inside a tie.
	if _, err := db.ExecContext(ctx, `
		INSERT INTO trades (source, ledger, tx_hash, op_index, ts, base_asset, quote_asset, base_amount, quote_amount, usd_volume)
		SELECT 'sdex', 71000000 + i, lpad(to_hex(900000 + i), 64, '0'), 0, $1,
		       CASE WHEN i % 2 = 0 THEN tok ELSE hub END, CASE WHEN i % 2 = 0 THEN hub ELSE tok END, 100, 7, (i / 10) * 3
		FROM (SELECT i, 'T' || lpad(i::text, 4, '0') || '-' || $2 AS tok,
		             CASE i % 3 WHEN 0 THEN 'native' WHEN 1 THEN $3 ELSE $4 END AS hub
		      FROM generate_series(1, 1800) i) t`,
		now.Add(-12*time.Minute), "GA5ZSEJYB37JRC5AVCIA5MOP4RHTM335X2KGX3IHOJAPP5RE34K4KZVN", xlmSAC, usdc); err != nil {
		t.Fatalf("seed bulk pools: %v", err)
	}
	if _, err := db.ExecContext(ctx, `CALL refresh_continuous_aggregate('pools_per_source_1h', NULL, NULL)`); err != nil {
		t.Fatalf("refresh pools_per_source_1h: %v", err)
	}
	cache = v1.NewCachedMarketsReader(direct, time.Minute)
	full := 0
	for _, a := range []string{"native", usdc} {
		for _, filter := range []timescale.PoolsFilter{{Sources: sources, Asset: a}, {Sources: sources, Base: a}, {Sources: sources, Quote: a}} {
			for _, limit := range []int{100, 500} {
				want, wantNext, err := direct.AllPools(ctx, filter, "", limit, order)
				if err != nil {
					t.Fatal(err)
				}
				got, gotNext, err := cache.AllPools(ctx, filter, "", limit, order)
				if err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(got, want) || gotNext != wantNext {
					t.Errorf("bulk filter=%+v limit=%d: %d rows next %q, want %d rows next %q", filter, limit, len(got), gotNext, len(want), wantNext)
				}
				if len(got) == limit && gotNext != "" {
					full++
				}
			}
		}
	}
	if full < 8 {
		t.Errorf("%d bulk pages were cut at their limit, want at least 8 (fixture)", full)
	}
}
