package obs

import (
	"context"
	"errors"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// sloLatencyThresholdSeconds is the success-bucket bound (le="0.2") the latency SLO recording rules read.
const sloLatencyThresholdSeconds = 0.2

// routeCapture carries the matched route out of the mux; see [HTTPMetrics].
type routeCapture struct{ route string }

type routeCaptureKey struct{}

// HTTPMetrics emits http_requests_total and http_request_duration_seconds by method, route pattern (never raw URL) and status; pair with [CaptureRoute].
func HTTPMetrics(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()

		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK, start: start}
		rc := &routeCapture{}
		ctx := context.WithValue(context.WithValue(r.Context(), routeCaptureKey{}, rc), recorderKey{}, rec)
		// Keep the ctx-wrapped request: its Pattern is the fallback when no CaptureRoute is wired.
		r2 := r.WithContext(ctx)
		next.ServeHTTP(rec, r2)

		route := rc.route
		if route == "" {
			route = routeFromPattern(r2.Pattern)
		}
		method := normalizeMethod(r.Method)
		elapsed := time.Since(start).Seconds()

		// A client abort before any write is 499, not the recorder's default 200.
		status := rec.status
		if err := r.Context().Err(); err != nil && !rec.wrote {
			status = 499
		}

		// Synthetic probes (smoke, SLA probe, prewarm) stay out of the SLO series: their cold hits
		// would fire latency alerts customers never see. Their failures surface via Healthchecks.
		if IsSyntheticRequest(r) {
			return
		}

		HTTPRequestsTotal.WithLabelValues(method, route, strconv.Itoa(status)).Inc()
		countFlaggedResponse(r.Context(), route, rec)

		// A stream's elapsed time is connection lifetime, which would pin p99 at +Inf; count it
		// but skip the duration.
		if isStreamingRoute(route) {
			return
		}
		// This count is the latency SLO denominator. An abort before the threshold says nothing about
		// server latency, and counting it lets any caller page by resetting connections; an abort past
		// it was kept waiting, so it stays in and scores slow.
		if status == 499 && elapsed < sloLatencyThresholdSeconds {
			return
		}
		HTTPRequestDuration.WithLabelValues(method, route).Observe(elapsed)
		// The success histogram is the latency SLO numerator, so 5xx (a fast 500 is not good)
		// and 499 (not a customer success) stay out of it.
		if status < 500 && status != 499 {
			HTTPRequestSuccessDuration.WithLabelValues(method, route).Observe(elapsed)
		}
	})
}

// isStreamingRoute matches the `/stream` suffix so a future SSE route is excluded automatically.
func isStreamingRoute(route string) bool {
	return strings.HasSuffix(route, "/stream")
}

// IsSyntheticUA is a NAME check on the client-controlled User-Agent, never a trust check; gate on [IsSyntheticRequest].
func IsSyntheticUA(ua string) bool {
	if ua == "" {
		return false
	}
	for _, prefix := range syntheticUAPrefixes {
		if strings.HasPrefix(ua, prefix) {
			return true
		}
	}
	return false
}

var syntheticUAPrefixes = []string{
	"stellarindex-smoke/",
	"stellarindex-probe/",
	"stellarindex-prewarm/",
}

// IsSyntheticRequest is the trust boundary for skipping SLO metrics and demoting logs: a spoofable UA counts only on loopback with no X-Forwarded-For.
func IsSyntheticRequest(r *http.Request) bool {
	if !IsSyntheticUA(r.UserAgent()) {
		return false
	}
	if len(r.Header.Values("X-Forwarded-For")) > 0 {
		return false
	}
	return isLoopbackRemoteAddr(r.RemoteAddr)
}

// isLoopbackRemoteAddr reports whether a request's RemoteAddr
// (host[:port] or bare host) resolves to a loopback address.
func isLoopbackRemoteAddr(remoteAddr string) bool {
	host := remoteAddr
	if h, _, err := net.SplitHostPort(remoteAddr); err == nil {
		host = h
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// CaptureRoute must be the INNERMOST middleware so r.Pattern is set; deferred so a recovered panic still labels its 500 with the route.
func CaptureRoute(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rc, ok := r.Context().Value(routeCaptureKey{}).(*routeCapture)
		if ok {
			defer func() { rc.route = routeFromPattern(r.Pattern) }()
		}
		next.ServeHTTP(w, r)
	})
}

// RouteFromContext returns the route [CaptureRoute] captured, or "".
func RouteFromContext(ctx context.Context) string {
	rc, ok := ctx.Value(routeCaptureKey{}).(*routeCapture)
	if !ok {
		return ""
	}
	return rc.route
}

// normalizeMethod maps unknown verbs to "other": net/http accepts any token as a method,
// so passing them through lets an unauthenticated client mint unbounded label children
// (cardinality DoS). Routing still sees the real r.Method.
func normalizeMethod(m string) string {
	switch strings.ToUpper(m) {
	case "GET", "POST", "PUT", "PATCH", "DELETE", "HEAD", "OPTIONS", "CONNECT", "TRACE":
		return strings.ToUpper(m)
	}
	return "other"
}

// routeFromPattern strips the method from a ServeMux pattern; "" becomes "unmatched".
func routeFromPattern(p string) string {
	if p == "" {
		return "unmatched"
	}
	if i := strings.IndexByte(p, ' '); i >= 0 {
		return p[i+1:]
	}
	return p
}

// statusRecorder duplicates middleware's recorder because middleware imports obs.
type statusRecorder struct {
	http.ResponseWriter
	start    time.Time
	status   int
	wrote    bool
	degraded bool
	stale    bool
	reason   string
	reasonMu sync.Mutex // notes can arrive from fan-out goroutines
}

// MarkResponseFlags tells [HTTPMetrics] the response carries flags.degraded or flags.stale. It walks
// Unwrap past inner middleware wrappers to the recorder; a 200 with these flags never reaches the 5xx SLO.
func MarkResponseFlags(w http.ResponseWriter, degraded, stale bool) {
	if !degraded && !stale {
		return
	}
	for w != nil {
		if rec, ok := w.(*statusRecorder); ok {
			rec.degraded = rec.degraded || degraded
			rec.stale = rec.stale || stale
			return
		}
		u, ok := w.(interface{ Unwrap() http.ResponseWriter })
		if !ok {
			return
		}
		w = u.Unwrap()
	}
}

// RequestElapsed is how long the request carried by ctx has been running, false outside [HTTPMetrics].
func RequestElapsed(ctx context.Context) (time.Duration, bool) {
	rec, ok := ctx.Value(recorderKey{}).(*statusRecorder)
	if !ok {
		return 0, false
	}
	return time.Since(rec.start), true
}

// countFlaggedResponse counts a degraded response whose client cancelled under [DegradedRequestCanceled], whatever cause the
// handler named: nobody received it, so the alerts exclude that reason, but it stays visible (a read that hangs until the client
// gives up arrives here too).
func countFlaggedResponse(ctx context.Context, route string, rec *statusRecorder) {
	if rec.degraded {
		reason := rec.reasonOrOther()
		if errors.Is(ctx.Err(), context.Canceled) {
			reason = DegradedRequestCanceled
		}
		APIFlaggedResponsesTotal.WithLabelValues(route, "degraded").Inc()
		APIDegradedResponsesTotal.WithLabelValues(route, reason).Inc()
	}
	if rec.stale {
		APIFlaggedResponsesTotal.WithLabelValues(route, "stale").Inc()
	}
}

func (r *statusRecorder) WriteHeader(code int) {
	if r.wrote {
		return
	}
	r.wrote = true
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

func (r *statusRecorder) Write(b []byte) (int, error) {
	if !r.wrote {
		r.wrote = true
	}
	return r.ResponseWriter.Write(b)
}

// Flush preserves http.Flusher for SSE endpoints.
func (r *statusRecorder) Flush() {
	if f, ok := r.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Unwrap lets http.NewResponseController clear the 30s WriteTimeout for SSE streams.
func (r *statusRecorder) Unwrap() http.ResponseWriter {
	return r.ResponseWriter
}
