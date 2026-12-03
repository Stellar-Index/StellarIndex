package orchestrator

import (
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/canonical"
)

// wideReadBudget caps the raw rows one pair's refresh reads from the store per tick for its wide minutes, all windows and legs
// together, so a burst costs a tick at most wideReadBudget/page queries however many rows its windows stand on. A var so tests can
// exhaust it with a small fixture.
var wideReadBudget = 150_000

// wideCacheMaxRows caps the rows [wideMinuteCache] keeps across ticks, all pairs together, which also bounds the kept rows every
// pair's windows can stand on in one tick. Past it a minute is kept for the rest of its pair's refresh only.
var wideCacheMaxRows = 1_500_000

// wideCacheIdle is how long a kept minute outlives its last use. Only a tick that decides a new closed bucket reads trades, so a
// minute goes unused through every replay tick in between; this also carries it over a refresh that failed.
const wideCacheIdle = 5 * time.Minute

// wideMinute is one wide minute's raw rows as read whole, with the minute-sum print they were read at.
type wideMinute struct {
	rows  []canonical.Trade
	print string
	used  time.Time
	// passing marks a minute held past [wideCacheMaxRows]: not counted, and dropped when its pair's refresh ends.
	passing bool
}

// wideMinuteCache keeps the raw rows of resolved wide minutes across ticks, per fetch pair and minute, so a tick reads only the
// minutes that are new or whose minute sums changed. Same lock-free invariant as prevVWAPs: the tick goroutine alone touches it.
type wideMinuteCache struct {
	minutes  map[string]map[time.Time]*wideMinute
	rows     int
	now      time.Time
	readLeft int
	poolLeft int
	passing  []wideMinuteKey
}

type wideMinuteKey struct {
	fetch  string
	bucket time.Time
}

func newWideMinuteCache() *wideMinuteCache {
	return &wideMinuteCache{minutes: map[string]map[time.Time]*wideMinute{}, readLeft: wideReadBudget, poolLeft: wideTickPool}
}

// sync drops fetch's minutes among buckets whose stored print differs from prints, so what remains is current.
func (c *wideMinuteCache) sync(fetch string, buckets []time.Time, prints map[time.Time]string) {
	if c == nil {
		return
	}
	m := c.minutes[fetch]
	for _, b := range buckets {
		if e, ok := m[b]; ok && e.print != prints[b] {
			c.drop(fetch, b)
		}
	}
}

// drop removes fetch's minute b, if kept.
func (c *wideMinuteCache) drop(fetch string, b time.Time) {
	m := c.minutes[fetch]
	e := m[b]
	if e == nil {
		return
	}
	if !e.passing {
		c.rows -= len(e.rows)
	}
	delete(m, b)
	if len(m) == 0 {
		delete(c.minutes, fetch)
	}
}

// get returns fetch's kept minute and marks it used now; nil when absent.
func (c *wideMinuteCache) get(fetch string, b time.Time) *wideMinute {
	if c == nil {
		return nil
	}
	e := c.minutes[fetch][b]
	if e != nil {
		e.used = c.now
	}
	return e
}

func (c *wideMinuteCache) has(fetch string, b time.Time) bool {
	return c != nil && c.minutes[fetch][b] != nil
}

// put files the ascending rows of the whole minutes by minute, an empty minute included, as capacity-capped sub-slices of rows
// rather than copies. A minute that would pass [wideCacheMaxRows] is kept as passing.
func (c *wideMinuteCache) put(fetch string, whole []time.Time, rows []canonical.Trade, prints map[time.Time]string) {
	if c == nil {
		return
	}
	byMinute := make(map[time.Time][]canonical.Trade, len(whole))
	for i := 0; i < len(rows); {
		b := rows[i].Timestamp.Truncate(time.Minute)
		j := i + 1
		for j < len(rows) && rows[j].Timestamp.Truncate(time.Minute).Equal(b) {
			j++
		}
		byMinute[b.UTC()] = rows[i:j:j]
		i = j
	}
	for _, b := range whole {
		r := byMinute[b]
		c.drop(fetch, b)
		m := c.minutes[fetch]
		if m == nil {
			m = map[time.Time]*wideMinute{}
			c.minutes[fetch] = m
		}
		e := &wideMinute{rows: r, print: prints[b], used: c.now}
		if c.rows+len(r) > wideCacheMaxRows {
			e.passing = true
			c.passing = append(c.passing, wideMinuteKey{fetch, b})
		} else {
			c.rows += len(r)
		}
		m[b] = e
	}
}

// endPair drops the minutes kept as passing, so past the cap a pair's windows still share one read of a minute, as before.
func (c *wideMinuteCache) endPair() {
	for _, k := range c.passing {
		if e := c.minutes[k.fetch][k.bucket]; e != nil && e.passing {
			c.drop(k.fetch, k.bucket)
		}
	}
	c.passing = c.passing[:0]
}

// sweep drops every minute unused for [wideCacheIdle]: it left its windows, stopped being wide, or lies past a budget cut.
func (c *wideMinuteCache) sweep() {
	for fetch, m := range c.minutes {
		for b, e := range m {
			if c.now.Sub(e.used) > wideCacheIdle {
				c.drop(fetch, b)
			}
		}
	}
}

// minutePrints is each bucket's print: every source row of the minute, so any trade landing in or leaving it changes the print.
func minutePrints(rows []*minuteRow, wide map[time.Time]bool) map[time.Time]string {
	parts := make(map[time.Time][]string, len(wide))
	for _, r := range rows {
		if wide[r.bucket] {
			parts[r.bucket] = append(parts[r.bucket], strings.Join([]string{
				r.source, r.base.String(), r.quote.String(), r.lo.RatString(), r.hi.RatString(), strconv.FormatInt(r.count, 10),
			}, "|"))
		}
	}
	out := make(map[time.Time]string, len(parts))
	for b, p := range parts {
		sort.Strings(p)
		out[b] = strings.Join(p, ";")
	}
	return out
}
