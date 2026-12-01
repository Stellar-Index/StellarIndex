// Copyright (c) 2026 Stellar Index contributors.
// SPDX-License-Identifier: Apache-2.0

package v1

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/obs"
)

func TestLogReadFailure_warnsOnlyForServerSideFailures(t *testing.T) {
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	expired, cancelExpired := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancelExpired()
	wrapped := fmt.Errorf("directory: batch lookup: %w", context.Canceled)

	cases := []struct {
		name     string
		ctx      context.Context
		err      error
		wantWarn bool
	}{
		{"client cancelled the request", cancelled, wrapped, false},
		{"cancel while the request is live (detached fill)", context.Background(), wrapped, true},
		{"server deadline", expired, context.DeadlineExceeded, true},
		{"ordinary failure on a cancelled request", cancelled, fmt.Errorf("conn refused"), true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			s := &Server{logger: slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))}
			s.logReadFailure(tc.ctx, tc.err, "read failed", "n", 1)
			if got := bytes.Contains(buf.Bytes(), []byte("level=WARN")); got != tc.wantWarn {
				t.Errorf("warn logged = %v, want %v; log: %s", got, tc.wantWarn, buf.String())
			}
		})
	}
}

// A read that hangs until the client gives up arrives as a cancel; past cancelWarnAfter it must still warn, with the elapsed time.
func TestLogReadFailure_slowRequestCancelStillWarns(t *testing.T) {
	old := cancelWarnAfter
	cancelWarnAfter = 10 * time.Millisecond
	defer func() { cancelWarnAfter = old }()

	for _, tc := range []struct {
		name     string
		sleep    time.Duration
		wantWarn bool
	}{
		{"quick cancel", 0, false},
		{"hang then cancel", 30 * time.Millisecond, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			s := &Server{logger: slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))}
			mux := http.NewServeMux()
			mux.HandleFunc("GET /t/hang", func(_ http.ResponseWriter, r *http.Request) {
				time.Sleep(tc.sleep)
				s.logReadFailure(r.Context(), context.Canceled, "read failed")
			})
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			req := httptest.NewRequest(http.MethodGet, "/t/hang", nil).WithContext(ctx)
			obs.HTTPMetrics(obs.CaptureRoute(mux)).ServeHTTP(httptest.NewRecorder(), req)
			out := buf.String()
			if got := strings.Contains(out, "level=WARN"); got != tc.wantWarn {
				t.Errorf("warn logged = %v, want %v; log: %s", got, tc.wantWarn, out)
			}
			if tc.wantWarn && !strings.Contains(out, "elapsed=") {
				t.Errorf("warn must carry the elapsed time; log: %s", out)
			}
		})
	}
}

func TestReadListingScales_clientCancelDoesNotWarn(t *testing.T) {
	id := syntheticContractID(t, 1)
	rows := []AssetDetail{{AssetID: id, Type: "soroban"}}
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()

	for _, tc := range []struct {
		name     string
		ctx      context.Context
		wantWarn bool
	}{
		{"client gone", cancelled, false},
		{"live request", context.Background(), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			s := &Server{
				Options: Options{TokenDecimals: &countingScaleReader{batchErr: context.Canceled}},
				logger:  slog.New(slog.NewTextHandler(&buf, nil)),
			}
			ls := s.readListingScales(tc.ctx, rows)
			if ls.err == nil {
				t.Fatal("the batch failure must still be recorded on the page's scales")
			}
			if got := bytes.Contains(buf.Bytes(), []byte("level=WARN")); got != tc.wantWarn {
				t.Errorf("warn logged = %v, want %v; log: %s", got, tc.wantWarn, buf.String())
			}
		})
	}
}
