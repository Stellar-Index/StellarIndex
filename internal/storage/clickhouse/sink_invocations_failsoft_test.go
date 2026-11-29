package clickhouse

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/Stellar-Index/StellarIndex/internal/obs"
)

// ledgerArgsConn records the args of every stellar.ledgers Append on top of fakeOrderConn.
type ledgerArgsConn struct {
	*fakeOrderConn
	ledgerArgs [][]any
}

type recordBatch struct {
	fakeBatch
	into *[][]any
}

func (b recordBatch) Append(args ...any) error { *b.into = append(*b.into, args); return nil }

func (c *ledgerArgsConn) PrepareBatch(ctx context.Context, q string, opts ...driver.PrepareBatchOption) (driver.Batch, error) {
	batch, err := c.fakeOrderConn.PrepareBatch(ctx, q, opts...)
	if err != nil || tableFromInsert(q) != "ledgers" {
		return batch, err
	}
	return recordBatch{into: &c.ledgerArgs}, nil
}

const censusCols = 4

func invocationFailedMetric() float64 {
	return testutil.ToFloat64(obs.ChLiveSinkReadUndercountTotal.WithLabelValues(InvocationInsertFailedKind))
}

// A transient contract_invocations failure is retried like any other table's: nothing is dropped and the census lands.
func TestSinkFlush_InvocationsTransientFailureRetries(t *testing.T) {
	conn := &ledgerArgsConn{fakeOrderConn: &fakeOrderConn{failTable: "contract_invocations"}}
	s := fullSink(t, conn)
	s.ledgers[0].InvocationCount = 3
	s.SetInvocationsFailSoft(true)
	before := invocationFailedMetric()

	if err := s.Flush(context.Background()); !errors.Is(err, errInjected) {
		t.Fatalf("first Flush = %v, want the injected error (kept for retry)", err)
	}
	if s.BufferedLedgers() != 1 || len(s.invocations) == 0 || len(conn.ledgerArgs) != 0 {
		t.Fatal("a first failure must keep the buffer and hold the commit marker")
	}
	conn.failTable = ""
	if err := s.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(conn.tables, "contract_invocations") || len(conn.ledgerArgs) != 1 {
		t.Fatalf("tables %v ledgers rows %d", conn.tables, len(conn.ledgerArgs))
	}
	if p, ok := conn.ledgerArgs[0][len(conn.ledgerArgs[0])-censusCols].(*uint32); !ok || p == nil || *p != 3 {
		t.Fatalf("census after retry = %#v, want 3", conn.ledgerArgs[0][len(conn.ledgerArgs[0])-censusCols])
	}
	if got := invocationFailedMetric() - before; got != 0 {
		t.Fatalf("metric delta = %v, want 0", got)
	}
}

// A persistent failure drops the calls on the invocationsDropAfter-th consecutive flush: every other table and the
// commit marker land, the census is NULL (ch-backfill repairs it) and the drop is metered.
func TestSinkFlush_InvocationsPersistentFailureDropsAfterN(t *testing.T) {
	conn := &ledgerArgsConn{fakeOrderConn: &fakeOrderConn{failTable: "contract_invocations"}}
	s := fullSink(t, conn)
	s.ledgers[0].InvocationCount = 3
	s.SetInvocationsFailSoft(true)
	before := invocationFailedMetric()

	for i := 1; i < invocationsDropAfter; i++ {
		if err := s.Flush(context.Background()); err == nil {
			t.Fatalf("flush %d succeeded before the drop threshold", i)
		}
	}
	if err := s.Flush(context.Background()); err != nil {
		t.Fatalf("flush %d = %v, want the invocations failure isolated", invocationsDropAfter, err)
	}
	if !slices.Contains(conn.tables, "ledgers") || s.BufferedLedgers() != 0 || len(conn.ledgerArgs) != 1 {
		t.Fatalf("tables %v buffered %d ledgers rows %d", conn.tables, s.BufferedLedgers(), len(conn.ledgerArgs))
	}
	args := conn.ledgerArgs[0]
	for _, v := range args[len(args)-censusCols:] {
		if p, ok := v.(*uint32); !ok || p != nil {
			t.Fatalf("census arg = %#v, want a nil *uint32 (NULL)", v)
		}
	}
	if got := invocationFailedMetric() - before; got != 1 {
		t.Fatalf("metric delta = %v, want 1 ledger", got)
	}

	// The next healthy batch writes its census again.
	conn2 := &ledgerArgsConn{fakeOrderConn: &fakeOrderConn{}}
	s.conn = conn2
	s.ledgers = []LedgerRow{{LedgerSeq: 2, InvocationCount: 4}}
	if err := s.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	if p, ok := conn2.ledgerArgs[0][len(conn2.ledgerArgs[0])-censusCols].(*uint32); !ok || p == nil || *p != 4 {
		t.Fatalf("census after recovery = %#v, want 4", conn2.ledgerArgs[0][len(conn2.ledgerArgs[0])-censusCols])
	}
}

// Shutdown's cancelled ctx never drops: the error returns and the buffer is kept.
func TestSinkFlush_InvocationsCancelledCtxNeverDrops(t *testing.T) {
	conn := &ledgerArgsConn{fakeOrderConn: &fakeOrderConn{failTable: "contract_invocations"}}
	s := fullSink(t, conn)
	s.SetInvocationsFailSoft(true)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for i := 0; i < invocationsDropAfter+1; i++ {
		if err := s.Flush(ctx); err == nil {
			t.Fatal("Flush on a cancelled ctx succeeded")
		}
	}
	if s.BufferedLedgers() != 1 || len(conn.ledgerArgs) != 0 {
		t.Fatal("a cancelled flush must keep the buffer")
	}
}
