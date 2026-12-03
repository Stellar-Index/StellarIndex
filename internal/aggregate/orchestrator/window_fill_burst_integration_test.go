//go:build integration

package orchestrator

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"math/big"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/golang-migrate/migrate/v4"
	_ "github.com/golang-migrate/migrate/v4/database/postgres"
	_ "github.com/golang-migrate/migrate/v4/source/file"
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/Stellar-Index/StellarIndex/internal/aggregate"
	"github.com/Stellar-Index/StellarIndex/internal/cachekeys"
	"github.com/Stellar-Index/StellarIndex/internal/canonical"
	"github.com/Stellar-Index/StellarIndex/internal/obs"
	"github.com/Stellar-Index/StellarIndex/internal/storage/timescale"
	"github.com/Stellar-Index/StellarIndex/test/harness"
)

// countingStore counts the wide-minute re-reads the fill makes against the real store.
type countingStore struct {
	*timescale.Store
	reads      int
	firstPages map[time.Time]int // per minute, the un-cursored reads that listed it
}

func (c *countingStore) TradesInMinutes(
	ctx context.Context, p canonical.Pair, minutes []time.Time, before timescale.TradeKey, limit int,
) ([]canonical.Trade, error) {
	c.reads++
	if before.Ts.IsZero() {
		for _, m := range minutes {
			c.firstPages[m.UTC()]++
		}
	}
	return c.Store.TradesInMinutes(ctx, p, minutes, before, limit)
}

// burstFixture builds stored-direction trades on one leg and remembers which are planted off-price prints.
type burstFixture struct {
	leg     canonical.Pair
	rows    []canonical.Trade
	planted map[string]bool
	next    *int
}

// add stores one print of `base` units at price*(10000+bps)/10000, every other row in the flipped direction.
func (f *burstFixture) add(source string, ts time.Time, base, price, bps int64) string {
	*f.next++
	n := *f.next
	quote := new(big.Int).Mul(big.NewInt(base), big.NewInt(price*(10000+bps)))
	quote.Quo(quote, big.NewInt(10000))
	tr := canonical.Trade{
		Source: source, Ledger: uint32(n), TxHash: fmt.Sprintf("%064x", n), Timestamp: ts.UTC(), Pair: f.leg,
		BaseAmount: canonical.NewAmount(big.NewInt(base)), QuoteAmount: canonical.NewAmount(quote),
	}
	if n%2 == 0 {
		tr.Pair = f.leg.Flip()
		tr.BaseAmount, tr.QuoteAmount = tr.QuoteAmount, tr.BaseAmount
	}
	f.rows = append(f.rows, tr)
	return tr.ID()
}

// background adds four tight binance prints a minute over [from, to), minute m priced price*(1 + drift(m)).
func (f *burstFixture) background(from, to time.Time, price int64) {
	for ts, m := from, 0; ts.Before(to); ts, m = ts.Add(time.Minute), m+1 {
		drift := int64(m%240) - 120 // ±1.2% over four hours
		for i := 0; i < 4; i++ {
			f.add("binance", ts.Add(time.Duration(7+13*i)*time.Second+time.Duration(m%1000)*time.Microsecond), 1_000_000+int64(i*3_331), price, drift+int64(i%2))
		}
	}
}

// burstMinute adds n binance prints spread over minute ts, priced in a ±1.5% ramp (wider than the outlier band, so the minute is
// re-read raw), each on its own microsecond.
func (f *burstFixture) burstMinute(ts time.Time, n int, price int64) {
	step := 60 * time.Second / time.Duration(n+1)
	for i := 0; i < n; i++ {
		bps := int64(-150 + 300*i/n)
		f.add("binance", ts.Add(time.Duration(i+1)*step).Truncate(time.Microsecond), 200_000+int64(i%977)*1_000, price, bps)
	}
}

func insertTrades(t *testing.T, ctx context.Context, db *sql.DB, rows []canonical.Trade) {
	t.Helper()
	for lo := 0; lo < len(rows); lo += 20_000 {
		batch := rows[lo:min(lo+20_000, len(rows))]
		cols := make([][]string, 7)
		ledgers := make([]int64, len(batch))
		ts := make([]time.Time, len(batch))
		for i, r := range batch {
			ledgers[i], ts[i] = int64(r.Ledger), r.Timestamp
			for j, v := range []string{r.Source, r.TxHash, "0", r.Pair.Base.String(), r.Pair.Quote.String(), r.BaseAmount.String(), r.QuoteAmount.String()} {
				cols[j] = append(cols[j], v)
			}
		}
		if _, err := db.ExecContext(ctx, `
			INSERT INTO trades (source, ledger, tx_hash, op_index, ts, base_asset, quote_asset, base_amount, quote_amount)
			SELECT * FROM unnest($1::text[], $2::int[], $3::text[], $4::int[], $5::timestamptz[], $6::text[], $7::text[], $8::numeric[], $9::numeric[])`,
			cols[0], ledgers, cols[1], cols[2], ts, cols[3], cols[4], cols[5], cols[6]); err != nil {
			t.Fatalf("insert trades: %v", err)
		}
	}
}

func openBurstStore(t *testing.T, ctx context.Context) (*timescale.Store, *sql.DB) {
	t.Helper()
	dsn := harness.StartTimescale(t, ctx)
	_, thisFile, _, _ := runtime.Caller(0)
	m, err := migrate.New("file://"+filepath.Join(filepath.Dir(thisFile), "..", "..", "..", "migrations"), dsn)
	if err != nil {
		t.Fatalf("migrate.New: %v", err)
	}
	if err := m.Up(); err != nil {
		t.Fatalf("migrate up: %v", err)
	}
	_, _ = m.Close()
	store, err := timescale.Open(ctx, dsn)
	if err != nil {
		t.Fatalf("store open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	// Views are refreshed by hand below; a policy job racing that refresh fails it with 55P03.
	if _, err := store.DB().ExecContext(ctx, `SELECT alter_job(job_id, scheduled => false) FROM timescaledb_information.jobs
		 WHERE proc_name = 'policy_refresh_continuous_aggregate'`); err != nil {
		t.Fatalf("quiesce CAGG policies: %v", err)
	}
	return store, store.DB()
}

// filteredVWAP is decideBucket's chain from the fetched rows to the VWAP: excluded sources, class, unpriceable, local outliers.
func filteredVWAP(t *testing.T, o *Orchestrator, target canonical.Pair, trades []canonical.Trade, weights map[string]int64) ([]canonical.Trade, *big.Rat) {
	t.Helper()
	trades = dropExcludedSources(target, trades, o.cfg.ExcludedSources)
	if !o.cfg.DisableClassFilter {
		trades = filterForVWAP(trades)
	}
	trades = dropUnpriceable(target, trades)
	trades = aggregate.FilterOutliersLocal(trades, o.outlierOptions(weights))
	v, err := o.computeNormalizedVWAP(trades, target)
	if err != nil {
		t.Fatalf("vwap: %v", err)
	}
	return trades, v
}

// uncapped is every stored row of target's legs in [from, to), as fetchForTarget would return them with no row cap: non-VWAP
// sources out, oriented to the leg, rewritten onto the target, each leg ascending.
func uncapped(t *testing.T, target canonical.Pair, rows []canonical.Trade, from, to time.Time) []canonical.Trade {
	t.Helper()
	legs, err := aggregate.ExpandTargetPairWithClassicPegs(target, nil)
	if err != nil {
		t.Fatal(err)
	}
	var out []canonical.Trade
	for _, leg := range legs {
		var l []canonical.Trade
		for _, r := range oriented(rows, leg) {
			if r.Pair.Equal(leg) && !r.Timestamp.Before(from) && r.Timestamp.Before(to) && r.Source != "upshift" {
				r.Pair = target
				l = append(l, r)
			}
		}
		sort.SliceStable(l, func(i, j int) bool { return l[i].Timestamp.Before(l[j].Timestamp) })
		out = append(out, l...)
	}
	return out
}

// fillsOf maps served rows to the raw fills they stand for: a raw row is itself, a minute row every fill of its (leg, source, minute).
func fillsOf(t *testing.T, served []canonical.Trade, weights map[string]int64, raw []canonical.Trade, target canonical.Pair) map[string]bool {
	t.Helper()
	legs, _ := aggregate.ExpandTargetPairWithClassicPegs(target, nil)
	byMinute := map[string][]string{}
	for _, leg := range legs {
		for _, r := range oriented(raw, leg) {
			if r.Pair.Equal(leg) && r.BaseAmount.Sign() > 0 && r.QuoteAmount.Sign() > 0 {
				k := minuteSumTxPrefix + leg.String() + "|" + r.Source + "|" + r.Timestamp.Truncate(time.Minute).String()
				byMinute[k] = append(byMinute[k], r.ID())
			}
		}
	}
	out := map[string]bool{}
	for i := range served {
		w, isSum := weights[served[i].ID()]
		if !isSum {
			out[served[i].ID()] = true
			continue
		}
		ids := byMinute[served[i].TxHash+"|"+served[i].Source+"|"+served[i].Timestamp.Truncate(time.Minute).String()]
		if int64(len(ids)) != w {
			t.Fatalf("minute row %s weighs %d, the minute holds %d fills", served[i].ID(), w, len(ids))
		}
		for _, id := range ids {
			out[id] = true
		}
	}
	return out
}

func idSet(trades []canonical.Trade) map[string]bool {
	out := make(map[string]bool, len(trades))
	for i := range trades {
		out[trades[i].ID()] = true
	}
	return out
}

func sameSet(a, b map[string]bool) bool {
	if len(a) != len(b) {
		return false
	}
	for k := range a {
		if !b[k] {
			return false
		}
	}
	return true
}

func burstOrch(store Store, logger *slog.Logger) *Orchestrator {
	return New(store, nil, Config{
		MaxTradesPerWindow: DefaultMaxTradesPerWindow, OutlierSigmaThreshold: 4, EnableStablecoinFiatProxy: true,
		Windows: []time.Duration{5 * time.Minute, time.Hour, 24 * time.Hour}, Logger: logger,
	})
}

// A CEX burst on the production path against real Timescale: a stablecoin-proxied target (crypto:BTC/fiat:USD, leg
// crypto:BTC/crypto:USDT) whose 10,000-row capped read ends inside a minute of 12,000 rows spread wider than the outlier band, with
// planted off-price prints, older minutes materialised in trade_sums_1m and the burst's not. Every window's served VWAP and surviving
// fills equal an uncapped read's after the same filters, exactly; a second market whose wide minutes hold more rows than the per-tick
// row budget is served truncated from the minute the budget ran out in; and within one pair's refresh each wide minute is read once.
func TestWindowFill_BurstMatchesUncappedRead(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	store, db := openBurstStore(t, ctx)

	btcUSD, ethUSD := mkPair(t, "crypto", "BTC", "fiat", "USD"), mkPair(t, "crypto", "ETH", "fiat", "USD")
	btcUSDT, btcUSDC := mkPair(t, "crypto", "BTC", "crypto", "USDT"), mkPair(t, "crypto", "BTC", "crypto", "USDC")
	ethUSDT := mkPair(t, "crypto", "ETH", "crypto", "USDT")
	to := time.Date(2026, 6, 10, 12, 0, 0, 0, time.UTC)
	seam := to.Add(-5 * time.Minute)
	n := 0

	btc := &burstFixture{leg: btcUSDT, planted: map[string]bool{}, next: &n}
	btc.background(to.Add(-25*time.Hour), to, 97_000)
	for m := 10; m >= 3; m-- {
		at := to.Add(-time.Duration(m) * time.Minute)
		if at.Equal(seam) {
			btc.burstMinute(at, 12_000, 97_000)
			continue
		}
		btc.burstMinute(at, 3_000, 97_000)
	}
	for i, at := range []time.Duration{-20 * time.Hour, -9 * time.Hour, -3 * time.Hour, -40 * time.Minute, -7*time.Minute - 500*time.Millisecond} {
		btc.planted[btc.add("binance", to.Add(at+31*time.Second+time.Duration(i)*time.Microsecond), 3_000_000, 97_000*3, 0)] = true
	}
	btc.planted[btc.add("binance", seam.Add(30*time.Second+3*time.Microsecond), 2_000_000, 97_000*13/10, 0)] = true
	btc.add("upshift", seam.Add(10*time.Second+7*time.Microsecond), 9_000_000, 50_000, 0) // a non-VWAP source: never a fill
	btc.add("binance", to.Add(-2*time.Hour+11*time.Microsecond), 1_000_000, 0, 0)         // unpriceable: a zero quote leg
	usdc := &burstFixture{leg: btcUSDC, planted: map[string]bool{}, next: &n}
	for ts := to.Add(-25 * time.Hour); ts.Before(to); ts = ts.Add(5 * time.Minute) {
		usdc.add("binance", ts.Add(17*time.Second), 1_500_000, 97_010, 0)
	}

	to2 := to.AddDate(0, 0, -3)
	eth := &burstFixture{leg: ethUSDT, planted: map[string]bool{}, next: &n}
	eth.background(to2.Add(-25*time.Hour), to2, 3_600)
	for m := 30; m >= 15; m-- {
		eth.burstMinute(to2.Add(-time.Duration(m)*time.Minute), 10_000, 3_600)
	}
	for m := 14; m >= 1; m-- {
		at := to2.Add(-time.Duration(m) * time.Minute)
		for i := 0; i < 800; i++ {
			eth.add("binance", at.Add(time.Duration(i+1)*70*time.Millisecond+time.Duration(m)*time.Microsecond), 100_000+int64(i), 3_600, int64(i%3))
		}
	}

	all := append(append(append([]canonical.Trade{}, btc.rows...), usdc.rows...), eth.rows...)
	insertTrades(t, ctx, db, all)
	for _, r := range [][2]time.Time{{to2.Add(-26 * time.Hour), to2}, {to.Add(-26 * time.Hour), to.Add(-12 * time.Minute)}} {
		if _, err := db.ExecContext(ctx, `CALL refresh_continuous_aggregate('trade_sums_1m', $1::timestamptz, $2::timestamptz)`, r[0], r[1]); err != nil {
			t.Fatalf("refresh trade_sums_1m: %v", err)
		}
	}
	if _, err := db.ExecContext(ctx, `ANALYZE trades`); err != nil {
		t.Fatal(err)
	}

	// The fixture is the worst case: the capped read ends inside the seam minute, which alone holds more than one capped read.
	capped, err := store.TradesInRange(ctx, btcUSDT, to.Add(-24*time.Hour), to, DefaultMaxTradesPerWindow)
	if err != nil || len(capped) != DefaultMaxTradesPerWindow {
		t.Fatalf("fixture: capped read %d rows (%v); want 10,000", len(capped), err)
	}
	if !capped[0].Timestamp.Truncate(time.Minute).Equal(seam) {
		t.Fatalf("fixture: capped read ends at %v; want inside %v", capped[0].Timestamp, seam)
	}
	if _, wm, err := store.TradeSums1mInRange(ctx, btcUSDT, to.Add(-time.Hour), seam); err != nil || !wm.Equal(to.Add(-12*time.Minute)) {
		t.Fatalf("fixture: watermark %v (%v); want %v, so the burst minutes are computed live", wm, err, to.Add(-12*time.Minute))
	}

	t.Run("burst windows equal the uncapped read", func(t *testing.T) {
		o := burstOrch(store, nil)
		o.wideCache = newWideMinuteCache()
		var elapsed time.Duration
		for _, w := range o.cfg.Windows {
			from := to.Add(-w)
			start := time.Now()
			got, _, _, weights, coverage, err := o.fetchForTarget(ctx, btcUSD, w, from, to)
			if err != nil {
				t.Fatal(err)
			}
			gotKept, gotVWAP := filteredVWAP(t, o, btcUSD, got, weights)
			elapsed += time.Since(start)
			if coverage.Truncated {
				t.Fatalf("%v: served truncated from %v; want the whole window", w, coverage.CoveredFrom)
			}
			if w > 5*time.Minute && len(weights) == 0 {
				t.Errorf("%v: no minute rows; the fill did not run", w)
			}
			want := uncapped(t, btcUSD, all, from, to)
			wantKept, wantVWAP := filteredVWAP(t, o, btcUSD, want, nil)
			if gotVWAP.Cmp(wantVWAP) != 0 {
				t.Errorf("%v: VWAP %s, uncapped read gives %s", w, gotVWAP.FloatString(24), wantVWAP.FloatString(24))
			}
			if g, wk := fillsOf(t, gotKept, weights, all, btcUSD), idSet(wantKept); !sameSet(g, wk) {
				t.Errorf("%v: surviving fills differ: served stands for %d, uncapped keeps %d", w, len(g), len(wk))
			}
			for id := range btc.planted {
				if idSet(wantKept)[id] {
					t.Errorf("%v: planted off-price print %s survived the uncapped filter; the fixture does not exercise it", w, id)
				}
			}
		}
		t.Logf("5m+1h+24h fetch, filter and VWAP for the burst pair: %v", elapsed)
		if elapsed > DefaultTickTimeoutIntervals*DefaultInterval { // generous: the measurement is logged, the bound is the wedge guard
			t.Errorf("one pair's three windows took %v, past the tick timeout", elapsed)
		}
	})

	t.Run("row budget exhausted serves truncated with covered_from", func(t *testing.T) {
		var logs bytes.Buffer
		cs := &countingStore{Store: store, firstPages: map[time.Time]int{}}
		o := burstOrch(cs, slog.New(slog.NewTextHandler(&logs, nil)))
		o.wideCache = newWideMinuteCache()
		var ms runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&ms)
		alloc0, heap0 := ms.TotalAlloc, ms.HeapAlloc
		var elapsed time.Duration
		want := to2.Add(-28 * time.Minute) // 16 burst minutes of 10,004 rows: 14 fit the budget, the 15th runs it out
		for _, w := range []time.Duration{time.Hour, 24 * time.Hour} {
			ctr := obs.AggregatorWindowWideMinutesUnresolvedTotal.WithLabelValues(ethUSD.String(), windowLabel(w), wideCauseReadBudget)
			before := testutil.ToFloat64(ctr)
			from := to2.Add(-w)
			start := time.Now()
			got, _, _, weights, coverage, err := o.fetchForTarget(ctx, ethUSD, w, from, to2)
			if err != nil {
				t.Fatal(err)
			}
			fetched := time.Since(start)
			runtime.GC() // the fetched rows and the pair's memo are still referenced: HeapAlloc is what the fill holds
			runtime.ReadMemStats(&ms)
			t.Logf("%v: fetch %v, %d rows, live heap %.0f MB, %.0f MB allocated so far", w, fetched, len(got),
				(float64(ms.HeapAlloc)-float64(heap0))/(1<<20), float64(ms.TotalAlloc-alloc0)/(1<<20))
			_, _ = filteredVWAP(t, o, ethUSD, got, weights)
			elapsed += time.Since(start)
			if !coverage.Truncated || !coverage.CoveredFrom.Equal(want) {
				t.Fatalf("%v: coverage %+v; want truncated from %v", w, coverage, want)
			}
			if d := testutil.ToFloat64(ctr) - before; d != 1 {
				t.Errorf("%v: wide-minutes-unresolved{cause=row_budget} +%v, want +1", w, d)
			}
			rawFrom := uncapped(t, ethUSD, all, want, to2)
			if a, b := tradeCount(dropUnpriceable(ethUSD, got), weights), len(dropUnpriceable(ethUSD, rawFrom)); a != b {
				t.Errorf("%v: served rows stand for %d fills, raw [%v, to) holds %d", w, a, want, b)
			}
			hv, err := o.computeNormalizedVWAP(dropUnpriceable(ethUSD, got), ethUSD)
			if err != nil {
				t.Fatal(err)
			}
			wv, err := o.computeNormalizedVWAP(dropUnpriceable(ethUSD, rawFrom), ethUSD)
			if err != nil {
				t.Fatal(err)
			}
			if hv.Cmp(wv) != 0 {
				t.Errorf("%v: VWAP over the covered part %s, raw gives %s", w, hv.FloatString(24), wv.FloatString(24))
			}
		}
		runtime.ReadMemStats(&ms)
		t.Logf("budget-exhausted 1h+24h: %v, %.0f MB allocated", elapsed, float64(ms.TotalAlloc-alloc0)/(1<<20))
		if !strings.Contains(logs.String(), "read budget of 150000 rows a tick exhausted") {
			t.Errorf("truncation log lacks the budget reason:\n%.2000s", logs.String())
		}
		// The cost bound is in queries, not wall time: a full page per wideReadBudget/page, plus one short page per minute that
		// overflowed a page (each burst minute here), and the 24h window reads only the minute the budget stopped in.
		t.Logf("re-reads for 1h+24h: %d TradesInMinutes queries", cs.reads)
		if maxReads := 2*wideReadBudget/DefaultMaxTradesPerWindow + 2; cs.reads > maxReads {
			t.Errorf("%d re-read queries for 1h+24h; want at most %d", cs.reads, maxReads)
		}
		if elapsed > DefaultTickTimeoutIntervals*DefaultInterval {
			t.Errorf("the budget-exhausted windows took %v, past the tick timeout", elapsed)
		}
	})

	t.Run("each wide minute is read once per pair refresh", func(t *testing.T) {
		serve := func(memo bool) (*countingStore, []string) {
			cs := &countingStore{Store: store, firstPages: map[time.Time]int{}}
			o := burstOrch(cs, nil)
			if memo {
				o.wideCache = newWideMinuteCache()
			}
			var out []string
			for _, w := range o.cfg.Windows {
				got, _, _, weights, _, err := o.fetchForTarget(ctx, btcUSD, w, to.Add(-w), to)
				if err != nil {
					t.Fatal(err)
				}
				_, v := filteredVWAP(t, o, btcUSD, got, weights)
				out = append(out, v.RatString())
			}
			return cs, out
		}
		plain, plainVWAPs := serve(false)
		memo, memoVWAPs := serve(true)
		if strings.Join(plainVWAPs, ";") != strings.Join(memoVWAPs, ";") {
			t.Fatalf("memoised VWAPs %v differ from unmemoised %v", memoVWAPs, plainVWAPs)
		}
		if plain.firstPages[seam] != 3 {
			t.Fatalf("fixture: unmemoised, the seam minute was read by %d windows; want 3", plain.firstPages[seam])
		}
		for m, k := range memo.firstPages {
			if k != 1 {
				t.Errorf("memoised: minute %v read by %d windows; want 1", m, k)
			}
		}
		t.Logf("TradesInMinutes reads for 5m+1h+24h: %d memoised, %d without", memo.reads, plain.reads)
	})

	// Through Tick: the served VWAP of each window is the uncapped read's after the production filter chain, and a resolved minute
	// is kept across pairs and ticks: two targets reading the same leg read the seam once, and later ticks, replaying or deciding the next bucket, read nothing.
	t.Run("Tick serves the uncapped VWAP and keeps resolved minutes", func(t *testing.T) {
		cs := &countingStore{Store: store, firstPages: map[time.Time]int{}}
		rdb, mr := newTestRedis(t)
		o := New(cs, rdb, Config{
			Pairs: []canonical.Pair{btcUSD, btcUSDT}, MaxTradesPerWindow: DefaultMaxTradesPerWindow, OutlierSigmaThreshold: 4,
			EnableStablecoinFiatProxy: true, Windows: []time.Duration{5 * time.Minute, time.Hour, 24 * time.Hour}, Interval: time.Hour,
		})
		now := to.Add(5 * time.Second)
		o.clock = func() time.Time { return now }
		if err := o.Tick(ctx); err != nil {
			t.Fatalf("tick: %v", err)
		}
		if k := cs.firstPages[seam]; k != 1 {
			t.Errorf("the seam minute was read %d times across the two targets; want 1", k)
		}
		if o.wideCache != nil {
			t.Error("the wide-minute cache stayed switched on after the refresh")
		}
		for _, w := range o.cfg.Windows {
			_, want := filteredVWAP(t, o, btcUSD, uncapped(t, btcUSD, all, to.Add(-w), to), nil)
			got, err := mr.Get(cachekeys.VWAP(btcUSD.Base, btcUSD.Quote, w).String())
			if err != nil {
				t.Fatalf("%v: VWAP not published: %v", w, err)
			}
			if got != formatRatFixed(want, 12) {
				t.Errorf("%v: Tick served %s, the uncapped read gives %s", w, got, formatRatFixed(want, 12))
			}
		}
		// A replay tick in the same bucket, then the tick deciding the next one: neither reads a wide minute again.
		for _, d := range []time.Duration{35 * time.Second, 65 * time.Second} {
			reads := cs.reads
			now = to.Add(d)
			if err := o.Tick(ctx); err != nil {
				t.Fatalf("tick at +%v: %v", d, err)
			}
			if cs.reads != reads {
				t.Errorf("the tick at +%v made %d wide-minute reads; want none", d, cs.reads-reads)
			}
		}
	})
}
