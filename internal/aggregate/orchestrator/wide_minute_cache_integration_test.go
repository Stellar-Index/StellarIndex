//go:build integration

package orchestrator

import (
	"context"
	"runtime"
	"testing"
	"time"
)

// A sell-off the size production saw, against real Timescale: one leg whose wide minutes hold 640,000 raw rows, more than four
// times the per-tick read budget. Each tick reads at most the budget and serves exactly the raw rows from its covered_from; once
// later ticks have read the rest the windows are whole, equal the uncapped read, and a further tick reads no wide minute at all.
func TestWideMinuteCache_SellOffFillsThenReadsNothing(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	defer cancel()
	store, db := openBurstStore(t, ctx)

	solUSD, solUSDT := mkPair(t, "crypto", "SOL", "fiat", "USD"), mkPair(t, "crypto", "SOL", "crypto", "USDT")
	to := time.Date(2026, 6, 10, 12, 0, 0, 0, time.UTC)
	n := 0
	sol := &burstFixture{leg: solUSDT, planted: map[string]bool{}, next: &n}
	sol.background(to.Add(-25*time.Hour), to, 150)
	const burstMinutes, perMinute = 64, 10_000
	for m := 14 + burstMinutes; m >= 15; m-- {
		sol.burstMinute(to.Add(-time.Duration(m)*time.Minute), perMinute, 150)
	}
	for m := 14; m >= 1; m-- {
		at := to.Add(-time.Duration(m) * time.Minute)
		for i := 0; i < 800; i++ {
			sol.add("binance", at.Add(time.Duration(i+1)*70*time.Millisecond+time.Duration(m)*time.Microsecond), 100_000+int64(i), 150, int64(i%3))
		}
	}
	insertTrades(t, ctx, db, sol.rows)
	if _, err := db.ExecContext(ctx, `CALL refresh_continuous_aggregate('trade_sums_1m', $1::timestamptz, $2::timestamptz)`, to.Add(-26*time.Hour), to); err != nil {
		t.Fatalf("refresh trade_sums_1m: %v", err)
	}
	if _, err := db.ExecContext(ctx, `ANALYZE trades`); err != nil {
		t.Fatal(err)
	}

	cs := &countingStore{Store: store, firstPages: map[time.Time]int{}}
	o := burstOrch(cs, nil)
	windows := []time.Duration{5 * time.Minute, time.Hour, 24 * time.Hour}

	// tick refreshes the pair's windows as one pair's refresh does and returns the 24h coverage start (zero when whole). elapsed
	// is the fetch plus the production filter chain and VWAP, without this test's comparison against the uncapped read.
	tick := func() (cf time.Time, reads int, elapsed time.Duration) {
		before := cs.reads
		cacheTick(o, func() {
			for _, w := range windows {
				from := to.Add(-w)
				start := time.Now()
				got, _, _, weights, coverage, err := o.fetchForTarget(ctx, solUSD, w, from, to)
				if err != nil {
					t.Fatal(err)
				}
				_, hv := filteredVWAP(t, o, solUSD, got, weights)
				elapsed += time.Since(start)
				rawFrom := from
				if coverage.Truncated {
					rawFrom = coverage.CoveredFrom
				}
				raw := uncapped(t, solUSD, sol.rows, rawFrom, to)
				if a, b := tradeCount(dropUnpriceable(solUSD, got), weights), len(dropUnpriceable(solUSD, raw)); a != b {
					t.Fatalf("%v: served rows stand for %d fills, raw [%v, to) holds %d", w, a, rawFrom, b)
				}
				_, wv := filteredVWAP(t, o, solUSD, raw, nil)
				if hv.Cmp(wv) != 0 {
					t.Fatalf("%v: served VWAP %s, uncapped read from %v gives %s", w, hv.FloatString(24), rawFrom, wv.FloatString(24))
				}
				if w == 24*time.Hour && coverage.Truncated {
					cf = coverage.CoveredFrom
				}
			}
		})
		return cf, cs.reads - before, elapsed
	}

	maxReads := wideReadBudget/DefaultMaxTradesPerWindow + burstMinutes + 2
	var prev time.Time
	whole := 0
	for i := 1; i <= 6 && whole == 0; i++ {
		cf, reads, elapsed := tick()
		t.Logf("tick %d: %d wide reads, %v, covered from %v, %d rows kept", i, reads, elapsed, cf, o.wideStore.rows)
		if reads > maxReads {
			t.Fatalf("tick %d made %d wide reads; the read budget allows %d", i, reads, maxReads)
		}
		switch {
		case cf.IsZero():
			whole = i
		case i > 1 && !cf.Before(prev):
			t.Fatalf("tick %d covered from %v, no earlier than the tick before (%v)", i, cf, prev)
		}
		prev = cf
	}
	if whole < 4 {
		t.Fatalf("whole at tick %d; 640,000 rows cannot be read in fewer than 5 ticks of %d", whole, wideReadBudget)
	}
	if o.wideStore.rows < burstMinutes*perMinute {
		t.Fatalf("%d rows kept; want the %d burst rows", o.wideStore.rows, burstMinutes*perMinute)
	}

	cf, reads, elapsed := tick()
	kept := o.wideStore.rows
	var with, without runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&with)
	o.wideStore = nil
	runtime.GC()
	runtime.ReadMemStats(&without)
	t.Logf("warm tick: %d wide reads, %v; the %d kept rows hold %.0f MB", reads, elapsed, kept,
		(float64(with.HeapAlloc)-float64(without.HeapAlloc))/(1<<20))
	if !cf.IsZero() || reads != 0 {
		t.Fatalf("warm tick: covered from %v with %d wide reads; want whole and none", cf, reads)
	}
	if elapsed > DefaultInterval {
		t.Fatalf("warm tick took %v, past the %v tick interval", elapsed, DefaultInterval)
	}
}
