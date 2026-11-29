package clickhouse

import (
	"context"
	"fmt"
	"net"
	"os"
	"testing"
)

// Only a read that outlived the client's deadline is a read timeout: a dial timeout (an unreachable lake) and the
// caller's own deadline are not, so neither is retried as halves.
func TestIsReadTimeout(t *testing.T) {
	op := func(name string) error {
		return fmt.Errorf("query processing: failed to read packet: %w", &net.OpError{Op: name, Net: "tcp", Err: os.ErrDeadlineExceeded})
	}
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"read timeout", op("read"), true},
		{"dial timeout", fmt.Errorf("clickhouse: ping write: %w", op("dial")), false},
		{"caller deadline", fmt.Errorf("window: %w", context.DeadlineExceeded), false},
		{"caller deadline over a read", fmt.Errorf("%w: %w", context.DeadlineExceeded, op("read")), false},
		{"other", fmt.Errorf("boom"), false},
	} {
		if got := IsReadTimeout(tc.err); got != tc.want {
			t.Errorf("%s: IsReadTimeout = %v, want %v", tc.name, got, tc.want)
		}
	}
}
