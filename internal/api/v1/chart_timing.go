package v1

import (
	"context"
	"net/http"
	"sync"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/api/v1/middleware"
	"github.com/Stellar-Index/StellarIndex/internal/canonical"
)

// chartSlowThreshold is the latency-SLO bound: a /v1/chart read past it logs where its time went.
const chartSlowThreshold = 200 * time.Millisecond

// chartSlowLogEvery spaces those lines, at most 20 a minute.
const chartSlowLogEvery = 3 * time.Second

type chartPhase int

const (
	chartPhasePre       chartPhase = iota // parse, scam gate, rate-limit charge
	chartPhaseSlot                        // waiting for a rebuild slot
	chartPhaseFlight                      // waiting for another request's build of the same key
	chartPhaseSeries                      // the series walk, store reads included
	chartPhaseStore                       // the store reads inside it
	chartPhaseSubstance                   // the thin-market measurement
	chartPhaseCoverage                    // the coverage probes behind an empty series
	chartPhaseWrite                       // encoding and writing the body
	chartPhases
)

var chartPhaseNames = [chartPhases]string{
	"pre_ms", "slot_wait_ms", "flight_wait_ms", "series_ms", "store_ms", "substance_ms", "coverage_ms", "write_ms",
}

// chartTiming is one /v1/chart request's per-phase durations, carried in its context; nil records nothing.
type chartTiming struct {
	mu         sync.Mutex
	start      time.Time
	d          [chartPhases]time.Duration
	storeReads int
	cache      string
}

type chartTimingKey struct{}

func withChartTiming(r *http.Request) (*http.Request, *chartTiming) {
	t := &chartTiming{start: time.Now()}
	return r.WithContext(context.WithValue(r.Context(), chartTimingKey{}, t)), t
}

func chartTimingOf(ctx context.Context) *chartTiming {
	t, _ := ctx.Value(chartTimingKey{}).(*chartTiming)
	return t
}

// withoutChartTiming detaches ctx from its request's timing: a background rebuild outlives the request it would add to.
func withoutChartTiming(ctx context.Context) context.Context {
	return context.WithValue(ctx, chartTimingKey{}, (*chartTiming)(nil))
}

// since adds the time since start to phase p.
func (t *chartTiming) since(p chartPhase, start time.Time) {
	if t == nil {
		return
	}
	d := time.Since(start)
	t.mu.Lock()
	defer t.mu.Unlock()
	t.d[p] += d
	if p == chartPhaseStore {
		t.storeReads++
	}
}

func (t *chartTiming) setCache(result string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.cache = result
}

// timedRead counts read's time as store time.
func timedRead(ctx context.Context, read chartRead) chartRead {
	t := chartTimingOf(ctx)
	if t == nil {
		return read
	}
	return func(rc context.Context, p canonical.Pair, lo, hi time.Time, limit int) ([]HistoryPoint, error) {
		defer t.since(chartPhaseStore, time.Now())
		return read(rc, p, lo, hi, limit)
	}
}

type chartSlowLogLimiter struct {
	mu   sync.Mutex
	last time.Time
}

func (l *chartSlowLogLimiter) allow(now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.last.IsZero() && now.Sub(l.last) < chartSlowLogEvery {
		return false
	}
	l.last = now
	return true
}

func (l *chartSlowLogLimiter) reset() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.last = time.Time{}
}

var chartSlowLog = &chartSlowLogLimiter{}

// logSlowChart logs t's phases at WARN when the read took [chartSlowThreshold] or more; other_ms is what no phase covers.
// request_id joins it to the access-log line, whose latency adds the middleware in front of the handler.
func (s *Server) logSlowChart(r *http.Request, t *chartTiming, pair *canonical.Pair, tfRaw, gran, priceType string) {
	total := time.Since(t.start)
	if total < chartSlowThreshold || !chartSlowLog.allow(time.Now()) {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	ms := func(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }
	attrs := []any{
		"request_id", middleware.RequestIDFrom(r), "asset", pair.Base.String(), "quote", pair.Quote.String(), "timeframe", tfRaw,
		"granularity", gran, "price_type", priceType, "cache", t.cache, "total_ms", ms(total),
	}
	covered := time.Duration(0)
	for p, name := range chartPhaseNames {
		attrs = append(attrs, name, ms(t.d[p]))
		if chartPhase(p) != chartPhaseStore { // inside series
			covered += t.d[p]
		}
	}
	attrs = append(attrs, "store_reads", t.storeReads, "other_ms", ms(total-covered))
	s.logger.Warn("slow chart read", attrs...)
}
