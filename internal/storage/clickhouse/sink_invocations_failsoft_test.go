package clickhouse

import (
	"context"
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

// The live sink isolates a failed contract_invocations insert: every other table and the commit marker still land, the
// batch's census is written NULL (not derived, so ch-backfill repairs it), and the failure is metered.
func TestSinkFlush_InvocationsFailSoftIsolatesTheInsert(t *testing.T) {
	conn := &ledgerArgsConn{fakeOrderConn: &fakeOrderConn{failTable: "contract_invocations"}}
	s := fullSink(t, conn)
	s.ledgers[0].InvocationCount = 3
	s.SetInvocationsFailSoft(true)
	before := testutil.ToFloat64(obs.ChLiveSinkReadUndercountTotal.WithLabelValues(InvocationInsertFailedKind))

	if err := s.Flush(context.Background()); err != nil {
		t.Fatalf("Flush = %v, want the invocations failure isolated", err)
	}
	if !slices.Contains(conn.tables, "ledgers") || s.BufferedLedgers() != 0 {
		t.Fatalf("tables %v buffered %d: the commit marker must land and buffers clear", conn.tables, s.BufferedLedgers())
	}
	if len(conn.ledgerArgs) != 1 {
		t.Fatalf("ledgers rows = %d", len(conn.ledgerArgs))
	}
	args := conn.ledgerArgs[0]
	for _, v := range args[len(args)-3:] {
		if p, ok := v.(*uint32); !ok || p != nil {
			t.Fatalf("census arg = %#v, want a nil *uint32 (NULL)", v)
		}
	}
	if got := testutil.ToFloat64(obs.ChLiveSinkReadUndercountTotal.WithLabelValues(InvocationInsertFailedKind)) - before; got != 1 {
		t.Fatalf("metric delta = %v, want 1 ledger", got)
	}

	// The next healthy batch writes its census again.
	conn2 := &ledgerArgsConn{fakeOrderConn: &fakeOrderConn{}}
	s.conn = conn2
	s.ledgers = []LedgerRow{{LedgerSeq: 2, InvocationCount: 4}}
	if err := s.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	if p, ok := conn2.ledgerArgs[0][len(conn2.ledgerArgs[0])-3].(*uint32); !ok || p == nil || *p != 4 {
		t.Fatalf("census after recovery = %#v, want 4", conn2.ledgerArgs[0][len(conn2.ledgerArgs[0])-3])
	}
}
