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

	"github.com/Stellar-Index/StellarIndex/internal/canonical"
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
		"total_ms=", "pre_ms=", "slot_wait_ms=", "series_ms=", "store_ms=", "store_reads=", "substance_ms=", "coverage_ms=",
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
