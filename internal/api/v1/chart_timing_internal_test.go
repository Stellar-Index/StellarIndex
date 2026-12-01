package v1

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/Stellar-Index/StellarIndex/internal/canonical"
	"github.com/Stellar-Index/StellarIndex/internal/obs"
)

// slowHourlyPrice is [hourlyUSDPrice] for every pair, each read held for delay.
type slowHourlyPrice struct {
	HistoryReader
	delay time.Duration
}

func (h slowHourlyPrice) HistoryPointsInRange(_ context.Context, _ canonical.Pair, _ string, from, to time.Time, _ int) ([]HistoryPoint, error) {
	time.Sleep(h.delay)
	var out []HistoryPoint
	for b := from.Truncate(time.Hour); b.Before(to); b = b.Add(time.Hour) {
		if !b.Before(from) {
			out = append(out, HistoryPoint{Bucket: b, VWAP: "2"})
		}
	}
	return out, nil
}

func chartTimingServer(t *testing.T, delay time.Duration) (*Server, *lockedBuffer) {
	t.Helper()
	var logs lockedBuffer
	s := New(Options{
		History: slowHourlyPrice{delay: delay},
		Logger:  slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
	})
	chartSlowLog.reset()
	t.Cleanup(chartSlowLog.reset)
	return s, &logs
}

func getChartAt(s *Server, q string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/chart?"+q, nil))
	return rec
}

// TestChartTiming_SlowReadLogsItsPhases: a chart read over the threshold logs one WARN naming the request and the time each
// phase took, so the step that held it shows in production.
func TestChartTiming_SlowReadLogsItsPhases(t *testing.T) {
	s, logs := chartTimingServer(t, chartSlowThreshold+50*time.Millisecond)
	if rec := getChartAt(s, "asset=native&quote=fiat:USD&timeframe=24h&granularity=1h"); rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	out := logs.String()
	line := ""
	for _, l := range strings.Split(out, "\n") {
		if strings.Contains(l, `msg="slow chart read"`) {
			line = l
		}
	}
	if line == "" {
		t.Fatalf("no slow chart line:\n%s", out)
	}
	for _, want := range []string{
		"level=WARN", "asset=native", "quote=fiat:USD", "timeframe=24h", "granularity=1h", "price_type=vwap", "cache=miss",
		"total_ms=", "pre_ms=", "slot_wait_ms=", "flight_wait_ms=", "series_ms=", "store_ms=", "store_reads=", "substance_ms=", "coverage_ms=",
		"write_ms=", "other_ms=",
	} {
		if !strings.Contains(line, want) {
			t.Errorf("slow chart line lacks %q: %s", want, line)
		}
	}
	if strings.Contains(line, "store_ms=0 ") {
		t.Errorf("the held store read is not in store_ms: %s", line)
	}
}

// TestChartTiming_CoalescedReadRecordsItsWait: a read that waits on another request's build of its key is "coalesced", not a
// hit, in its timing and the cache-ops counter, and the wait is its flight_wait phase.
func TestChartTiming_CoalescedReadRecordsItsWait(t *testing.T) {
	f := newChartCacheFixture(t)
	entered, release := make(chan struct{}), make(chan struct{})
	f.answer = func(w http.ResponseWriter) {
		close(entered)
		<-release
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(chartCacheTestBody))
	}
	coalesced := obs.APICacheOpsTotal.WithLabelValues("chart_response", "chart", "coalesced")
	before := testutil.ToFloat64(coalesced)
	done := make(chan struct{})
	go func() { defer close(done); f.get() }()
	<-entered
	r, timing := withChartTiming(httptest.NewRequest(http.MethodGet, "/v1/chart?asset=native&timeframe=24h&granularity=1h", nil))
	go func() { time.Sleep(30 * time.Millisecond); close(release) }()
	if rec := f.serve(r); rec.Code != http.StatusOK {
		t.Fatalf("coalesced read: %d", rec.Code)
	}
	<-done
	if timing.cache != "coalesced" || timing.d[chartPhaseFlight] < 20*time.Millisecond {
		t.Errorf("cache %q flight wait %v, want coalesced with the leader's remaining build", timing.cache, timing.d[chartPhaseFlight])
	}
	if got := testutil.ToFloat64(coalesced) - before; got != 1 {
		t.Errorf("coalesced counted %v times, want 1", got)
	}
	r, timing = withChartTiming(httptest.NewRequest(http.MethodGet, "/v1/chart?asset=native&timeframe=24h&granularity=1h", nil))
	f.serve(r)
	if timing.cache != "hit" || timing.d[chartPhaseFlight] != 0 {
		t.Errorf("a settled entry read as %q with flight wait %v, want a plain hit", timing.cache, timing.d[chartPhaseFlight])
	}
}

// TestChartTiming_FastReadLogsNothing: a read under the threshold logs no phase line.
func TestChartTiming_FastReadLogsNothing(t *testing.T) {
	s, logs := chartTimingServer(t, 0)
	getChartAt(s, "asset=native&quote=fiat:USD&timeframe=24h&granularity=1h")
	if strings.Contains(logs.String(), "slow chart read") {
		t.Errorf("a fast read logged phases:\n%s", logs.String())
	}
}

// TestChartTiming_SlowLinesRateLimited: a burst of slow reads logs at most one line per [chartSlowLogEvery].
func TestChartTiming_SlowLinesRateLimited(t *testing.T) {
	s, logs := chartTimingServer(t, chartSlowThreshold+10*time.Millisecond)
	var wg sync.WaitGroup
	for _, tf := range []string{"24h", "1w", "1mo"} {
		wg.Add(1)
		go func() { defer wg.Done(); getChartAt(s, "asset=native&quote=fiat:USD&timeframe="+tf) }()
	}
	wg.Wait()
	if n := strings.Count(logs.String(), "slow chart read"); n != 1 {
		t.Errorf("%d slow chart lines for a burst of 3, want 1", n)
	}
}
