package freeze

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/Stellar-Index/StellarIndex/internal/cachekeys"
	"github.com/Stellar-Index/StellarIndex/internal/canonical"
	"github.com/Stellar-Index/StellarIndex/internal/obs"
)

// OpenFreezeLister enumerates the (asset, quote) pairs the durable mirror records as firing (`timescale.FreezeEventSink.ListOpen`).
type OpenFreezeLister interface {
	ListOpen(ctx context.Context) ([]OpenFreezePair, error)
}

// OpenFreezePair mirrors `timescale.OpenFreeze` so freeze does not depend on the storage adapter.
type OpenFreezePair struct {
	Asset canonical.Asset
	Quote canonical.Asset
}

// Recoverer closes a firing freeze row by stamping recovered_at on the open `freeze_events` row (`timescale.FreezeEventSink.MarkRecovered`).
// With no open row it returns an error wrapping [ErrNoOpenRow].
type Recoverer interface {
	MarkRecovered(ctx context.Context, asset, quote canonical.Asset, releasedBy string) error
}

// UnheldRecoverer closes the pair's open row only when held reports false for the row's durable ladder (zero when it has
// none), with the check and the close serialised against a freeze opening or reusing the row; closed=false means held
// said true. A reusing freeze is caught by held re-reading the marker, so [Writer] must set the marker before its row writes. With no open row it returns an error wrapping [ErrNoOpenRow]. Optional: a [Recoverer] without it is closed on a
// separate ladder read.
type UnheldRecoverer interface {
	MarkRecoveredUnlessHeld(ctx context.Context, asset, quote canonical.Asset, releasedBy string,
		held func(ladder State) (bool, error)) (closed bool, err error)
}

// recoveryCloseTimeout bounds one row's check-and-close, which holds the pair's row lock the price tick also takes.
const recoveryCloseTimeout = 2 * time.Second

// ErrNoOpenRow reports a close that found the row already closed; the releasing [Writer], the sweep and
// freeze-unfreeze race to close one row, and the loser has reached the intended end state.
var ErrNoOpenRow = errors.New("freeze: no open freeze_events row")

// ReleasedBySystemRecovery is the freeze_events.released_by value stamped on auto or lapsed releases, by the recovery worker or the releasing [Writer].
const ReleasedBySystemRecovery = "system:recovery"

// Recovery closes durable `freeze_events` rows whose Redis marker has gone. It polls each minute: keyspace expiry notifications are off by default and CPU-costly.
type Recovery struct {
	cache    RedisCache
	lister   OpenFreezeLister
	closer   Recoverer
	unheld   UnheldRecoverer
	ladder   LadderStore
	grace    time.Duration
	interval time.Duration
	logger   *slog.Logger
	clock    func() time.Time
	owner    *HeldPairs
	horizon  time.Duration
	// held is the set of pair keys the previous sweep left open on the durable ladder; only a pair new to it logs at
	// INFO, since an escalated freeze on a removed window stays held until freeze-unfreeze. Touched only by [Recovery.Run].
	held map[string]bool
}

// RecoveryOptions tunes a [Recovery] worker.
type RecoveryOptions struct {
	// Interval between polls. Default 60s — matches the API
	// freshness SLO and keeps Redis-side load minimal even when
	// many pairs are firing concurrently.
	Interval time.Duration
	// Logger receives structured logs at INFO (recovery events) and
	// WARN (Redis or postgres failures). Default = slog.Default().
	Logger *slog.Logger

	// Ladder is the durable ADR-0019 ladder. A missing marker means the freeze ended OR Redis lost
	// it; closing the row in the second case deletes the rehydrate's evidence, and after a restart
	// this worker's first tick beats the orchestrator's. Nil = every marker-miss closes its row.
	Ladder LadderStore

	// LadderGrace is how far past a durable hold's expiry the ladder is
	// still treated as live. MUST match the [Writer]'s — the two are reading
	// the same fact from opposite directions. Zero → [DefaultLadderGrace].
	LadderGrace time.Duration

	// UnreleasedHorizon MUST match the [Writer]'s [WithUnreleasedHorizon]: a row the writer would still rehydrate a
	// freeze from must not be closed. Zero = a hold lapsed past the grace closes its row.
	UnreleasedHorizon time.Duration

	// Held is the lifecycle owner's in-memory frozen set. A pair in it keeps its row whatever the marker and the ladder
	// say: the owner has not released it and will write the marker again. Nil = no such check.
	Held *HeldPairs

	// Clock is the time a durable hold's liveness is judged at, so the
	// grace boundary can be pinned without the wall clock. Nil → time.Now.
	Clock func() time.Time
}

// NewRecovery constructs a recovery worker; cache, lister and closer are required and nil panics.
func NewRecovery(
	cache RedisCache,
	lister OpenFreezeLister,
	closer Recoverer,
	opts RecoveryOptions,
) *Recovery {
	if cache == nil {
		panic("freeze: NewRecovery: cache must not be nil")
	}
	if lister == nil {
		panic("freeze: NewRecovery: lister must not be nil")
	}
	if closer == nil {
		panic("freeze: NewRecovery: closer must not be nil")
	}
	if opts.Interval <= 0 {
		opts.Interval = 60 * time.Second
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	if opts.LadderGrace <= 0 {
		opts.LadderGrace = DefaultLadderGrace
	}
	if opts.Clock == nil {
		opts.Clock = time.Now
	}
	unheld, _ := closer.(UnheldRecoverer)
	return &Recovery{
		unheld:   unheld,
		cache:    cache,
		lister:   lister,
		closer:   closer,
		ladder:   opts.Ladder,
		grace:    opts.LadderGrace,
		interval: opts.Interval,
		logger:   opts.Logger.With("component", "freeze-recovery"),
		clock:    opts.Clock,
		owner:    opts.Held,
		horizon:  opts.UnreleasedHorizon,
	}
}

// Run drives the recovery loop until ctx is cancelled and returns the context error.
func (r *Recovery) Run(ctx context.Context) error {
	ticker := time.NewTicker(r.interval)
	defer ticker.Stop()
	// Run once immediately so the explorer doesn't wait one full
	// interval after aggregator restart for stale-row cleanup.
	r.tick(ctx)
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			r.tick(ctx)
		}
	}
}

// tick performs one recovery sweep: list open rows, check Redis,
// close the rows whose marker is gone. Errors are logged + counted;
// never propagated (a failed sweep is recoverable on the next tick).
func (r *Recovery) tick(ctx context.Context) {
	// Time the whole sweep, recorded against the outcome label at every exit so operators can chart per-outcome p95/p99. Latency
	// scales with open-row count (each row = one Redis GET + maybe one Postgres MarkRecovered).
	start := time.Now()

	open, err := r.lister.ListOpen(ctx)
	if err != nil {
		r.logger.Warn("list open freezes", "err", err)
		obs.AnomalyFreezeRecoverySweepsTotal.WithLabelValues("error").Inc()
		obs.AnomalyFreezeRecoverySweepDurationSeconds.WithLabelValues("error").Observe(time.Since(start).Seconds())
		return
	}
	if len(open) == 0 {
		r.held = nil
		obs.AnomalyFreezeRecoverySweepsTotal.WithLabelValues("ok").Inc()
		obs.AnomalyFreezeRecoverySweepDurationSeconds.WithLabelValues("ok").Observe(time.Since(start).Seconds())
		return
	}
	var recovered, stillFiring, heldByLadder, errs int
	held := make(map[string]bool, len(r.held))
	defer func() { r.held = held }()
	for _, p := range open {
		key := cachekeys.Freeze(p.Asset, p.Quote)
		_, err := r.cache.Get(ctx, key.String()).Bytes()
		switch {
		case errors.Is(err, redis.Nil):
			// Marker gone is AMBIGUOUS: the freeze ended (close the row) or Redis lost it (leave it, the orchestrator
			// rehydrates from this row). Ask the durable ladder before destroying the evidence.
			outcome, err := r.closeUnlessHeld(ctx, p, r.held[key.String()])
			if errors.Is(err, ErrNoOpenRow) {
				r.logger.Debug("freeze row already closed", "asset", p.Asset.String(), "quote", p.Quote.String())
				continue
			}
			if err != nil {
				r.logger.Warn("freeze row left open — its close could not be decided or did not land",
					"asset", p.Asset.String(),
					"quote", p.Quote.String(),
					"err", err)
				errs++
				continue
			}
			switch outcome {
			case rowHeldByLadder:
				held[key.String()] = true
				heldByLadder++
				continue
			case rowMarkedAgain, rowHeldByOwner:
				stillFiring++
				continue
			case rowClosed:
			}
			recovered++
			obs.AnomalyFreezeRecoveredTotal.Inc()
			r.logger.Info("freeze recovered",
				"asset", p.Asset.String(),
				"quote", p.Quote.String())
		case err != nil:
			r.logger.Warn("Redis Get failed during recovery sweep",
				"key", key,
				"err", fmt.Errorf("recovery: %w", err))
			errs++
		default:
			stillFiring++
		}
	}
	r.logger.Debug("recovery sweep complete",
		"open", len(open),
		"recovered", recovered,
		"still_firing", stillFiring,
		"held_by_ladder", heldByLadder,
		"errs", errs)
	outcome := "ok"
	if errs > 0 {
		outcome = "partial"
	}
	obs.AnomalyFreezeRecoverySweepsTotal.WithLabelValues(outcome).Inc()
	obs.AnomalyFreezeRecoverySweepDurationSeconds.WithLabelValues(outcome).Observe(time.Since(start).Seconds())
}

// closeOutcome is what [Recovery.closeUnlessHeld] did with a row whose marker was missing.
type closeOutcome int

const (
	rowClosed closeOutcome = iota
	rowHeldByLadder
	rowMarkedAgain
	rowHeldByOwner
)

// closeUnlessHeld closes p's open row unless its durable ladder still holds or a marker has appeared since the sweep
// read it. Anything unreadable leaves the row open for the next sweep: a wrong close deletes the record a restart
// rehydrates a live freeze from, a late close only shows a finished freeze as firing for one more interval.
func (r *Recovery) closeUnlessHeld(ctx context.Context, p OpenFreezePair, announced bool) (closeOutcome, error) {
	if r.owner.Holds(p.Asset, p.Quote) {
		return rowHeldByOwner, nil
	}
	if r.unheld == nil {
		if r.ladder != nil {
			st, ok, err := r.ladder.LoadLadder(ctx, p.Asset, p.Quote)
			if err != nil {
				return rowClosed, fmt.Errorf("read durable ladder: %w", err)
			}
			if ok && r.ladderHolds(ctx, p, st, announced) {
				return rowHeldByLadder, nil
			}
		}
		return rowClosed, r.closer.MarkRecovered(ctx, p.Asset, p.Quote, ReleasedBySystemRecovery)
	}
	ctx, cancel := context.WithTimeout(ctx, recoveryCloseTimeout)
	defer cancel()
	outcome := rowClosed
	_, err := r.unheld.MarkRecoveredUnlessHeld(ctx, p.Asset, p.Quote, ReleasedBySystemRecovery,
		func(st State) (bool, error) {
			if r.owner.Holds(p.Asset, p.Quote) {
				outcome = rowHeldByOwner
				return true, nil
			}
			if r.ladder != nil && r.ladderHolds(ctx, p, st, announced) {
				outcome = rowHeldByLadder
				return true, nil
			}
			// A freeze that marked after the sweep's read owns this row; one that marks after this read finds it closed
			// and opens its own.
			err := r.cache.Get(ctx, cachekeys.Freeze(p.Asset, p.Quote).String()).Err()
			if errors.Is(err, redis.Nil) {
				return false, nil
			}
			if err != nil {
				return true, fmt.Errorf("re-read marker: %w", err)
			}
			outcome = rowMarkedAgain
			return true, nil
		})
	return outcome, err
}

// ladderHolds reports whether the durable ladder st says the freeze is still running; shares [DurableLadderLive] with
// [Writer.LoadState]. announced (the previous sweep already held this pair) drops the log line from INFO to DEBUG.
func (r *Recovery) ladderHolds(ctx context.Context, p OpenFreezePair, st State, announced bool) bool {
	if !LadderUnreleased(st, r.grace, r.horizon, r.clock()) {
		return false
	}
	level := slog.LevelInfo
	if announced {
		level = slog.LevelDebug
	}
	r.logger.Log(ctx, level, "freeze marker missing but the durable hold is still live — leaving the row OPEN for the orchestrator to rehydrate",
		"asset", p.Asset.String(),
		"quote", p.Quote.String(),
		"hold_until", st.HoldUntil,
		"extensions_used", st.ExtensionsUsed,
		"escalated", st.Escalated)
	return true
}
