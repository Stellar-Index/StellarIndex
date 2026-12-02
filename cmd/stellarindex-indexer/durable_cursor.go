package main

import (
	"context"
	"log/slog"
	"math"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/obs"
	"github.com/Stellar-Index/StellarIndex/internal/pipeline"
)

// cursorWriter is what [durableCursor] needs from [timescale.Store]; narrow so the checkpoint rules run without a database.
type cursorWriter interface {
	UpsertCursor(ctx context.Context, source, sub string, lastLedger uint32) error
	UpsertAccountObserverWatermark(ctx context.Context, processedLedger uint32) error
	UpsertClassicObserverWatermark(ctx context.Context, processedLedger uint32) error
}

// durableMarks is the part of [pipeline.LedgerMarks] a checkpoint reads.
type durableMarks interface {
	Processed() uint32
	DurableThrough() uint32
	AllLanded()
}

// durableCursor commits the ledgerstream cursor and the observer watermarks at the marks' durable ledger, never at the
// processed one: a crash or forced exit then resumes below every row the sink had not landed, and replay is idempotent
// (served-tier writes are ON CONFLICT). checkpoint is serialised: the producer calls it per ledger and [durableCursor.follow]
// calls it when a ledger's rows land.
type durableCursor struct {
	mu sync.Mutex
	// onAdvance, when set, is told the ledger the cursor row moved to (outside the lock).
	onAdvance                                    func(through uint32)
	store                                        cursorWriter
	marks                                        durableMarks
	logger                                       *slog.Logger
	accountObserverActive, classicObserverActive bool
	written                                      uint32 // last ledger committed by this process, or the resume cursor
	// censused is the last ledger whose ledger_ingest_log write the producer attempted. The follower never commits
	// past it: a crash between a cursor at N and N's census row would leave a census gap no restart refills.
	censused atomic.Uint32
	// rawBarrier, when set, blocks until every raw event row pushed before the call has settled. The follower
	// waits on it: that sink is not tracked by the marks, and a cursor saved ahead of it loses the ledger's raw
	// rows to a hard kill.
	rawBarrier func(ctx context.Context) error
}

// followBarrierTimeout bounds one wait on the raw event sink. Past it the follower gives the ledger up to the
// producer's next checkpoint, one close interval later.
const followBarrierTimeout = 5 * time.Second

// finalCommit runs after the sink lane returned. Workers stop acking at cancel, so the durable mark sits below the
// drained tail; only a closed channel (safeToClose) drained with nothing abandoned proves every processed ledger landed.
func (c *durableCursor) finalCommit(ctx context.Context, loss pipeline.ShutdownLoss, safeToClose bool) {
	if safeToClose && loss.Rows == 0 {
		c.marks.AllLanded()
		c.checkpoint(ctx)
	}
}

// follow commits the cursor each time the marks report a newly durable ledger, until ctx ends. Without it the cursor
// for ledger N is written only when ledger N+1 arrives, one close interval late.
func (c *durableCursor) follow(ctx context.Context, advanced <-chan struct{}) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-advanced:
			c.followOnce(ctx)
		}
	}
}

// followOnce commits up to the ledger censused before the raw event barrier was taken, so every ledger it commits
// had its raw rows pushed before the wait began.
func (c *durableCursor) followOnce(ctx context.Context) {
	limit := c.censused.Load()
	if c.rawBarrier != nil {
		bctx, cancel := context.WithTimeout(ctx, followBarrierTimeout)
		err := c.rawBarrier(bctx)
		cancel()
		if err != nil {
			return
		}
	}
	c.checkpointUpTo(ctx, limit)
}

// checkpoint commits the durable ledger if it moved. Best-effort: a failed write lags the cursor, which the next ledger
// catches up, and the forward-only upserts make a repeat a no-op.
func (c *durableCursor) checkpoint(ctx context.Context) { c.checkpointUpTo(ctx, math.MaxUint32) }

// checkpointUpTo is checkpoint held at or below limit.
func (c *durableCursor) checkpointUpTo(ctx context.Context, limit uint32) {
	if through, moved := c.commit(ctx, limit); moved && c.onAdvance != nil {
		c.onAdvance(through)
	}
}

// commit returns the ledger it committed at, the durable ledger capped at limit, and whether the cursor row moved.
func (c *durableCursor) commit(ctx context.Context, limit uint32) (through uint32, moved bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	through = c.marks.DurableThrough()
	obs.CursorDurableLagLedgers.Set(float64(c.marks.Processed() - through))
	through = min(through, limit)
	if through <= c.written {
		return through, false
	}
	if err := c.store.UpsertCursor(ctx, cursorSource, "", through); err != nil {
		// The gauge tracks the durable resume position, so it must not advance past a failed upsert.
		c.logger.Warn("cursor upsert", "ledger", through, "err", err)
	} else {
		c.written = through
		recordCursorMetric(through)
		moved = true
	}
	// The observer watermarks are the supply freshness anchors; they advance per ledger whether or not a watched
	// balance changed, but only for a live observer and only as far as its rows have landed.
	if c.accountObserverActive {
		if err := c.store.UpsertAccountObserverWatermark(ctx, through); err != nil {
			c.logger.Warn("account observer watermark upsert", "ledger", through, "err", err)
		}
	}
	if c.classicObserverActive {
		if err := c.store.UpsertClassicObserverWatermark(ctx, through); err != nil {
			c.logger.Warn("classic observer watermark upsert", "ledger", through, "err", err)
		}
	}
	return through, moved
}
