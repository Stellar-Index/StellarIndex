package clickhouse

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
)

// stalledConn models a wedged ClickHouse: every batch prepare blocks until
// its ctx ends. Methods the LiveSink never reaches stay nil and would panic.
type stalledConn struct{ driver.Conn }

func (stalledConn) PrepareBatch(ctx context.Context, _ string, _ ...driver.PrepareBatchOption) (driver.Batch, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func (stalledConn) Close() error { return nil }

// Once a CH outage backs the buffer past flushEvery, every Add flushes
// inline; when CH recovers, that inline flush writes the whole backlog. It
// must credit `written`, or buffered − written reads as a permanent backlog.
func TestLiveSink_WrittenCreditedOnInlineAddFlush(t *testing.T) {
	conn := &fakeOrderConn{failTable: "ledgers"}
	l := newLiveSink(&Sink{conn: conn, flushEvery: 3, maxBufferLedgers: 10},
		slog.New(slog.DiscardHandler), LiveSinkOptions{
			BufferSize:    8,
			FlushInterval: time.Hour,
			WriteTimeout:  time.Second,
		})

	// Ledgers 3, 4 and 5 each take Add's inline flush, which fails.
	for seq := uint32(1); seq <= 5; seq++ {
		l.add(LedgerExtract{Ledger: LedgerRow{LedgerSeq: seq}})
	}
	if got := l.WrittenCount(); got != 0 {
		t.Fatalf("WrittenCount during outage = %d, want 0", got)
	}

	conn.failTable = "" // ClickHouse recovers.
	l.add(LedgerExtract{Ledger: LedgerRow{LedgerSeq: 6}})
	l.doFlush()

	if got := l.sink.BufferedLedgers(); got != 0 {
		t.Fatalf("BufferedLedgers after recovery = %d, want 0", got)
	}
	if got := l.WrittenCount(); got != 6 {
		t.Errorf("WrittenCount = %d, want 6: the inline flush made all six ledgers durable", got)
	}
	if got := l.BufferedCount(); got != 6 {
		t.Errorf("BufferedCount = %d, want 6: an extract whose inline flush failed is still buffered", got)
	}
	if got := l.ErroredCount(); got != 3 {
		t.Errorf("ErroredCount = %d, want 3 failed inline flushes", got)
	}
}

// A producer still pushing after Stop must be counted as a drop, not left
// in a channel the exited worker never reads.
func TestLiveSink_PushAfterStopCountsDrop(t *testing.T) {
	l := newLiveSink(&Sink{conn: stalledConn{}, flushEvery: 1000},
		slog.New(slog.DiscardHandler), LiveSinkOptions{
			BufferSize:    8,
			FlushInterval: time.Hour,
			WriteTimeout:  time.Second,
		})
	l.Start()
	l.Stop()

	l.PushLedger(LedgerExtract{Ledger: LedgerRow{LedgerSeq: 9}})

	if got := l.DroppedCount(); got != 1 {
		t.Fatalf("DroppedCount after a post-Stop push = %d, want 1", got)
	}
	if got := len(l.ch); got != 0 {
		t.Errorf("post-Stop push left %d extract(s) in the unread channel", got)
	}
}

// A buffer-full drop leaves a lake hole the watermark stalls on; the WARN
// must name the dropped ledger, or nothing says which ledger to re-derive.
func TestLiveSink_PushLedgerDropLogsLedger(t *testing.T) {
	var buf bytes.Buffer
	l := newLiveSink(&Sink{conn: stalledConn{}, flushEvery: 1000},
		slog.New(slog.NewTextHandler(&buf, nil)), LiveSinkOptions{
			BufferSize:    1,
			FlushInterval: time.Hour,
			WriteTimeout:  time.Second,
		})
	// Not started: the one-slot buffer holds ledger 7 and ledger 8 drops.
	l.PushLedger(LedgerExtract{Ledger: LedgerRow{LedgerSeq: 7}})
	l.PushLedger(LedgerExtract{Ledger: LedgerRow{LedgerSeq: 8}})

	if got := l.DroppedCount(); got != 1 {
		t.Fatalf("DroppedCount = %d, want 1", got)
	}
	if out := buf.String(); !strings.Contains(out, "ledger=8") || !strings.Contains(out, "DROPPED") {
		t.Errorf("drop log = %q, want a WARN naming ledger=8", out)
	}
}

// TestLiveSink_StopBoundedByStopTimeout pins that Stop is bounded. Unbounded, the final flush, Close and any
// in-flight flush could take up to 3 x WriteTimeout (90s) on a wedged ClickHouse, past systemd's stop
// timeout.
func TestLiveSink_StopBoundedByStopTimeout(t *testing.T) {
	l := newLiveSink(&Sink{conn: stalledConn{}, flushEvery: 1000},
		slog.New(slog.DiscardHandler), LiveSinkOptions{
			BufferSize:    8,
			FlushInterval: time.Hour,
			WriteTimeout:  2 * time.Second,
			StopTimeout:   200 * time.Millisecond,
		})
	l.Start()
	l.PushLedger(LedgerExtract{Ledger: LedgerRow{LedgerSeq: 7}})

	start := time.Now()
	l.Stop()
	elapsed := time.Since(start)

	// Unbounded, the final flush plus Close's flush take 2 × WriteTimeout = 4s.
	if elapsed > time.Second {
		t.Fatalf("Stop took %v; want it bounded by StopTimeout (200ms), not a WriteTimeout per phase", elapsed)
	}
	if got := l.ErroredCount(); got == 0 {
		t.Errorf("ErroredCount = 0; the unflushed shutdown ledger must be counted, not discarded silently")
	}
}

// A failing flush must start the idle gap too: otherwise every live ledger arriving during a ClickHouse blip adds a
// retry on top of the ticker's and spends the consecutive-failure budget early.
func TestLiveSink_FailedFlushStartsIdleGap(t *testing.T) {
	l := newLiveSink(&Sink{conn: &fakeOrderConn{failTable: "ledgers"}, flushEvery: 1000, maxBufferLedgers: 10},
		slog.New(slog.DiscardHandler), LiveSinkOptions{BufferSize: 8, FlushInterval: 2 * time.Second, WriteTimeout: time.Second})
	l.add(LedgerExtract{Ledger: LedgerRow{LedgerSeq: 1}})
	l.doFlush()
	if got := l.ErroredCount(); got != 1 {
		t.Fatalf("ErroredCount = %d, want the injected flush failure", got)
	}
	if l.lastFlush.IsZero() {
		t.Fatal("a failed flush did not start the gap")
	}
	if l.idleFlushDue(l.lastFlush.Add(idleFlushMinGap - time.Millisecond)) {
		t.Fatal("a ledger arriving right after a failed flush retried it ahead of the gap")
	}
}

// Only an idle flush stands in for a tick. A tick-driven flush must not suppress the next tick, or a replay would
// flush every second interval.
func TestLiveSink_TickSkippedOnlyAfterIdleFlush(t *testing.T) {
	l := newLiveSink(&Sink{conn: &fakeOrderConn{}, flushEvery: 1000, maxBufferLedgers: 10},
		slog.New(slog.DiscardHandler), LiveSinkOptions{BufferSize: 8, FlushInterval: 2 * time.Second, WriteTimeout: time.Second})
	l.add(LedgerExtract{Ledger: LedgerRow{LedgerSeq: 1}})
	l.doFlush()
	if !l.tickFlushDue(l.lastFlush.Add(time.Millisecond)) {
		t.Fatal("a tick-driven flush suppressed the next tick")
	}
	l.lastIdle = l.lastFlush
	if l.tickFlushDue(l.lastIdle.Add(2*time.Second - time.Millisecond)) {
		t.Fatal("a tick inside the interval after an idle flush must be skipped")
	}
	if !l.tickFlushDue(l.lastIdle.Add(2 * time.Second)) {
		t.Fatal("a tick one interval after an idle flush must run")
	}
}

// closingOrderConn is fakeOrderConn with the Close that LiveSink.Stop calls.
type closingOrderConn struct{ *fakeOrderConn }

func (closingOrderConn) Close() error { return nil }

// At the live tip one ledger arrives with an empty inbox: it must reach ClickHouse at once, not on the flush timer,
// and the flush must be reported so the projector can be woken.
func TestLiveSink_FlushesWhenInboxIsEmpty(t *testing.T) {
	flushed := make(chan uint32, 4)
	l := newLiveSink(&Sink{conn: closingOrderConn{&fakeOrderConn{}}, flushEvery: 1000, maxBufferLedgers: 10},
		slog.New(slog.DiscardHandler), LiveSinkOptions{
			BufferSize:    8,
			FlushInterval: time.Hour,
			WriteTimeout:  time.Second,
			OnFlushed:     func(highest uint32) { flushed <- highest },
		})
	l.Start()
	defer l.Stop()

	l.PushLedger(LedgerExtract{Ledger: LedgerRow{LedgerSeq: 7}})
	select {
	case highest := <-flushed:
		if highest != 7 {
			t.Fatalf("flush reported ledger %d, want 7", highest)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a ledger pushed to an idle sink was not flushed before the timer")
	}
	if got := l.WrittenCount(); got != 1 {
		t.Fatalf("WrittenCount = %d, want 1", got)
	}
}

// A replay feeds ledgers faster than one a second with an empty inbox each time: those must batch, not flush one
// part per ledger. A queued ledger also defers the flush.
func TestLiveSink_IdleFlushIsRateLimited(t *testing.T) {
	l := newLiveSink(&Sink{conn: &fakeOrderConn{}, flushEvery: 1000, maxBufferLedgers: 10},
		slog.New(slog.DiscardHandler), LiveSinkOptions{BufferSize: 8, FlushInterval: time.Hour, WriteTimeout: time.Second})
	if !l.idleFlushDue(time.Now()) {
		t.Fatal("first ledger on an idle sink must flush at once")
	}
	// An empty ticker flush writes nothing and must not start the gap.
	l.doFlush()
	if !l.idleFlushDue(time.Now()) {
		t.Fatal("an empty flush delayed the next live ledger")
	}
	l.add(LedgerExtract{Ledger: LedgerRow{LedgerSeq: 1}})
	l.doFlush()
	if l.lastFlush.IsZero() {
		t.Fatal("a flush that wrote a ledger did not start the gap")
	}
	if l.idleFlushDue(l.lastFlush.Add(idleFlushMinGap - time.Millisecond)) {
		t.Fatal("a ledger inside the minimum gap must wait for the ticker or the next ledger")
	}
	if !l.idleFlushDue(l.lastFlush.Add(idleFlushMinGap)) {
		t.Fatal("a ledger at the minimum gap must flush at once")
	}
	l.ch <- LedgerExtract{}
	if l.idleFlushDue(l.lastFlush.Add(time.Minute)) {
		t.Fatal("a queued ledger means a backlog: keep batching")
	}
}
