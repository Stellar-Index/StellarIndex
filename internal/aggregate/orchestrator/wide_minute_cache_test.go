package orchestrator

import (
	"testing"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/canonical"
)

// cacheTick brackets fn as refreshAllPairs brackets one pair's refresh in a completed tick.
func cacheTick(o *Orchestrator, fn func()) {
	if o.wideStore == nil {
		o.wideStore = newWideMinuteCache()
	}
	o.wideCache = o.wideStore
	o.wideCache.tick++
	o.wideCache.readLeft = wideReadBudget
	fn()
	o.wideCache.sweep()
	o.wideCache = nil
}

func setWideBudgets(t *testing.T, read, held, cacheMax int) {
	t.Helper()
	r, h, c := wideReadBudget, wideRowBudget, wideCacheMaxRows
	wideReadBudget, wideRowBudget, wideCacheMaxRows = read, held, cacheMax
	t.Cleanup(func() { wideReadBudget, wideRowBudget, wideCacheMaxRows = r, h, c })
}

func cacheBurst(t *testing.T, burst int) (canonical.Pair, time.Time, time.Time, *sumsStore, *Orchestrator) {
	t.Helper()
	pair := mkPair(t, "crypto", "XLM", "fiat", "USD")
	from := time.Date(2026, 10, 17, 12, 0, 0, 0, time.UTC)
	to := from.Add(time.Hour)
	s := &sumsStore{raw: burstWindowOf(t, pair, from, burst), watermark: to}
	return pair, from, to, s, coverageOrch(t, s, 10_000, 4)
}

// A tick after the one that resolved a burst reads none of its minutes again and serves the same rows.
func TestWideMinuteCache_LaterTickReadsNothing(t *testing.T) {
	pair, from, to, s, o := cacheBurst(t, 12) // 96,228 wide rows
	cacheTick(o, func() {
		if cf := assertServedIsRaw(t, o, s, pair, from, to); !cf.IsZero() {
			t.Fatalf("first tick truncated at %v", cf)
		}
	})
	if s.minuteReads == 0 || o.wideStore.rows != 12*8019 {
		t.Fatalf("first tick: %d wide reads, %d rows kept; want reads and 96,228 rows", s.minuteReads, o.wideStore.rows)
	}
	reads := s.minuteReads
	for tick := 2; tick <= 3; tick++ {
		cacheTick(o, func() {
			if cf := assertServedIsRaw(t, o, s, pair, from, to); !cf.IsZero() {
				t.Fatalf("tick %d truncated at %v", tick, cf)
			}
		})
		if s.minuteReads != reads {
			t.Fatalf("tick %d made %d wide reads; want none", tick, s.minuteReads-reads)
		}
	}
}

// A trade landing in a kept minute changes its print: that minute alone is read again and the served rows include the trade.
func TestWideMinuteCache_ChangedMinuteIsReadAgain(t *testing.T) {
	pair, from, to, s, o := cacheBurst(t, 12)
	cacheTick(o, func() { assertServedIsRaw(t, o, s, pair, from, to) })
	reads := s.minuteReads

	late := makeTradeOn(t, pair, "binance", 1_0000000, 1_000_000, from.Add(3*time.Minute+10*time.Second))
	late.OpIndex = 9_000_000
	s.raw = append(s.raw, late)
	cacheTick(o, func() {
		if cf := assertServedIsRaw(t, o, s, pair, from, to); !cf.IsZero() {
			t.Fatalf("truncated at %v after a late trade", cf)
		}
	})
	if d := s.minuteReads - reads; d != 1 {
		t.Fatalf("%d wide reads after one minute changed; want 1 (8,020 rows fit one page)", d)
	}
	if got := o.wideStore.rows; got != 12*8019+1 {
		t.Fatalf("%d rows kept; want the late trade added once", got)
	}
}

// A burst larger than the per-tick read budget is truncated, newest first, until later ticks have read the rest; every tick reads
// at most the budget and serves exactly the raw rows from its covered_from.
func TestWideMinuteCache_ColdStartFillsOverTicks(t *testing.T) {
	pair, from, to, s, o := cacheBurst(t, 20) // 160,380 wide rows
	setWideBudgets(t, 60_000, wideRowBudget, wideCacheMaxRows)
	var last time.Time
	for tick := 1; tick <= 3; tick++ {
		before := s.minuteReads
		var cf time.Time
		cacheTick(o, func() { cf = assertServedIsRaw(t, o, s, pair, from, to) })
		if pages := s.minuteReads - before; pages > 60_000/10_000+8 {
			t.Fatalf("tick %d made %d wide reads; the read budget allows 6 full pages plus one short page per minute", tick, pages)
		}
		switch {
		case tick < 3 && cf.IsZero():
			t.Fatalf("tick %d whole; 160,380 rows cannot be read in %d ticks of 60,000", tick, tick)
		case tick == 3 && !cf.IsZero():
			t.Fatalf("tick 3 still truncated at %v", cf)
		case tick == 2 && !cf.Before(last):
			t.Fatalf("tick 2 covered from %v, no earlier than tick 1's %v", cf, last)
		}
		last = cf
	}
}

// The rows a window stands on stay within the held budget however warm the cache is.
func TestWideMinuteCache_HeldBudgetStillCuts(t *testing.T) {
	pair, from, to, s, o := cacheBurst(t, 20)
	setWideBudgets(t, wideReadBudget, 100_000, wideCacheMaxRows)
	var first time.Time
	for tick := 1; tick <= 3; tick++ {
		var cf time.Time
		cacheTick(o, func() { cf = assertServedIsRaw(t, o, s, pair, from, to) })
		if cf.IsZero() {
			t.Fatalf("tick %d whole; 160,380 wide rows exceed the 100,000 held", tick)
		}
		if tick == 1 {
			first = cf
		} else if !cf.Equal(first) {
			t.Fatalf("tick %d covered from %v, tick 1 from %v", tick, cf, first)
		}
	}
	if o.wideStore.rows > 100_000 {
		t.Fatalf("%d rows kept past the cut", o.wideStore.rows)
	}
}

// Past the cache's row cap a minute is served but not kept, and a minute no refresh used is dropped at the end of the tick.
func TestWideMinuteCache_CapAndSweep(t *testing.T) {
	pair, from, to, s, o := cacheBurst(t, 12)
	setWideBudgets(t, wideReadBudget, wideRowBudget, 30_000)
	cacheTick(o, func() {
		if cf := assertServedIsRaw(t, o, s, pair, from, to); !cf.IsZero() {
			t.Fatalf("truncated at %v; the cache cap must not cut coverage", cf)
		}
	})
	if got := o.wideStore.rows; got != 3*8019 {
		t.Fatalf("%d rows kept under a 30,000 cap; want three minutes", got)
	}
	cacheTick(o, func() {})
	if o.wideStore.rows != 0 || len(o.wideStore.minutes) != 0 {
		t.Fatalf("%d rows in %d pairs survive a tick that used none", o.wideStore.rows, len(o.wideStore.minutes))
	}
}
