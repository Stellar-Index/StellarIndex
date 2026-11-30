package pricingguard

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/Stellar-Index/StellarIndex/internal/canonical"
	"github.com/Stellar-Index/StellarIndex/internal/obs"
	"github.com/Stellar-Index/StellarIndex/internal/storage/timescale"
)

// flakyTrailing fails the first len(fails) reads with those errors in order, then returns rows.
type flakyTrailing struct {
	fails []error
	rows  []timescale.Vwap1mRow
	calls int
}

func (f *flakyTrailing) read() ([]timescale.Vwap1mRow, error) {
	f.calls++
	if f.calls <= len(f.fails) {
		return nil, f.fails[f.calls-1]
	}
	return f.rows, nil
}

func (f *flakyTrailing) RecentClosedVWAP1mCombined(context.Context, canonical.Pair, int) ([]timescale.Vwap1mRow, error) {
	return f.read()
}

func (f *flakyTrailing) ClosedVWAP1mCombinedBefore(context.Context, canonical.Pair, time.Time, int) ([]timescale.Vwap1mRow, error) {
	return f.read()
}

// The trailing read on a dead pooled connection is retried once within the request's own context, so one stale
// connection no longer fails the guard open; a query error, a second failure or a done context fail exactly as before.
func TestGuardServedVWAP1m_TrailingReadRetriesOnceOnDeadConnection(t *testing.T) {
	badConn := fmt.Errorf("timescale: RecentClosedVWAP1mCombined: %w", driver.ErrBadConn)
	reset := errors.New("timescale: RecentClosedVWAP1mCombined: read tcp 10.0.0.1:5432: connection reset by peer")
	eof := fmt.Errorf("timescale: RecentClosedVWAP1mCombined: %w", io.ErrUnexpectedEOF)
	pgErr := func(code string) error {
		return fmt.Errorf("timescale: RecentClosedVWAP1mCombined: %w", &pgconn.PgError{Code: code})
	}
	queryErr := pgErr("42P01")
	pipe := fmt.Errorf("timescale: RecentClosedVWAP1mCombined: write tcp: %w", syscall.EPIPE)
	dnsErr := fmt.Errorf("timescale: RecentClosedVWAP1mCombined: %w", &net.DNSError{Err: "no such host", Name: "db", IsNotFound: true})
	ioTimeout := fmt.Errorf("timescale: RecentClosedVWAP1mCombined: %w",
		&net.OpError{Op: "read", Net: "tcp", Err: os.ErrDeadlineExceeded})

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	expired, cancelExpired := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancelExpired()

	candidate := mkRow(0, "100.0") // 100x the steady baseline: guarded it serves 1.0, unguarded 100.0
	cases := []struct {
		name          string
		ctx           context.Context
		fails         []error
		wantCalls     int
		wantGuarded   bool
		wantFailOpen  float64
		wantRecovered float64
	}{
		{"bad connection once, then ok", context.Background(), []error{badConn}, 2, true, 0, 1},
		{"connection reset once, then ok", context.Background(), []error{reset}, 2, true, 0, 1},
		{"unexpected EOF once, then ok", context.Background(), []error{eof}, 2, true, 0, 1},
		{"broken pipe once, then ok", context.Background(), []error{pipe}, 2, true, 0, 1},
		{"bad connection twice", context.Background(), []error{badConn, badConn}, 2, false, 1, 0},
		{"too many connections is not retried", context.Background(), []error{pgErr("53300")}, 1, false, 1, 0},
		{"server starting up is not retried", context.Background(), []error{pgErr("57P03")}, 1, false, 1, 0},
		{"DNS failure is not retried", context.Background(), []error{dnsErr}, 1, false, 1, 0},
		{"i/o timeout is not retried", context.Background(), []error{ioTimeout}, 1, false, 1, 0},
		{"query error is not retried", context.Background(), []error{queryErr}, 1, false, 1, 0},
		{"deadline is not retried", context.Background(), []error{context.DeadlineExceeded}, 1, false, 1, 0},
		{"expired context is not retried", expired, []error{badConn}, 1, false, 1, 0},
		{"cancelled context is not retried", cancelled, []error{badConn}, 1, false, 0, 0},
	}
	paths := []struct {
		path string
		run  func(ctx context.Context, store *flakyTrailing) (vwap string, served bool)
	}{
		{"latest", func(ctx context.Context, store *flakyTrailing) (string, bool) {
			got, _, _ := GuardServedVWAP1mConfidence(ctx, store, nil, testPair(t), candidate)
			return got.VWAP, true
		}},
		{"at", func(ctx context.Context, store *flakyTrailing) (string, bool) {
			got, ok := GuardServedVWAP1mAt(ctx, store, nil, testPair(t), candidate, baseTS, time.Hour)
			return got.VWAP, ok
		}},
	}
	for _, p := range paths {
		for _, tc := range cases {
			t.Run(p.path+"/"+tc.name, func(t *testing.T) {
				failOpen := obs.PricingGuardTrailingFetchFailedTotal.WithLabelValues(p.path)
				recovered := obs.PricingGuardTrailingFetchRecoveredTotal.WithLabelValues(p.path)
				beforeFailOpen, beforeRecovered := testutil.ToFloat64(failOpen), testutil.ToFloat64(recovered)

				store := &flakyTrailing{fails: tc.fails, rows: steadyRows(12)}
				vwap, served := p.run(tc.ctx, store)

				if store.calls != tc.wantCalls {
					t.Fatalf("trailing reads = %d, want %d", store.calls, tc.wantCalls)
				}
				if got := testutil.ToFloat64(failOpen) - beforeFailOpen; got != tc.wantFailOpen {
					t.Fatalf("fail-open counter delta = %v, want %v", got, tc.wantFailOpen)
				}
				if got := testutil.ToFloat64(recovered) - beforeRecovered; got != tc.wantRecovered {
					t.Fatalf("recovered counter delta = %v, want %v", got, tc.wantRecovered)
				}
				if tc.wantGuarded && (!served || vwap != "1.0") {
					t.Fatalf("recovered read must apply the guard (serve last-known-good 1.0); got vwap=%s served=%v", vwap, served)
				}
				if !tc.wantGuarded && served && vwap != candidate.VWAP {
					t.Fatalf("unrecovered read must serve the candidate as before; got vwap=%s", vwap)
				}
			})
		}
	}
}
