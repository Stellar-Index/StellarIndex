package chops

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/config"
	"github.com/Stellar-Index/StellarIndex/internal/ops/opsutil"
	"github.com/Stellar-Index/StellarIndex/internal/storage/timescale"
)

// tradePairDaysBuild fills trade_pair_days for trades stored before its trigger existed, then writes the built marker. It
// reads trades one chunk at a time and writes only trade_pair_days; a re-run records nothing already covered, so an
// interrupted run is simply run again. Fail-closed via opsutil.WriteGate.
func tradePairDaysBuild(args []string) error {
	fs, gate := opsutil.NewMutatingFlagSet("trade-pair-days-build")
	cfgPath := fs.String("config", "", "Path to TOML config file (required)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *cfgPath == "" {
		return errors.New("-config is required")
	}
	write := gate.Banner()
	cfg, err := config.LoadWithEnv(*cfgPath)
	if err != nil {
		return err
	}
	ctx, cancel := opsutil.SignalContext()
	defer cancel()
	store, err := timescale.Open(ctx, cfg.Storage.PostgresDSN)
	if err != nil {
		return fmt.Errorf("storage open: %w", err)
	}
	defer func() { _ = store.Close() }()

	hb := opsutil.NewJobHeartbeat("trade-pair-days-build", "", nil)
	hb.Start()
	err = runTradePairDaysBuild(ctx, store, write, time.Now().UTC(), os.Stderr, hb.Progress)
	hb.Stop(err == nil)
	return err
}

type tradePairDaysStore interface {
	TradePairDaysTriggerInstalled(ctx context.Context) (bool, error)
	TradesChunksInRange(ctx context.Context, from, to time.Time) ([]timescale.TradeChunk, error)
	BuildTradePairDays(ctx context.Context, from, to time.Time, write bool) (int64, error)
	MarkTradePairDaysBuilt(ctx context.Context) error
}

var errTradePairDaysNoTrigger = errors.New(
	"trade-pair-days-build: the trade_pair_days_track trigger does not fire for ordinary writes to trades; a build without it would miss trades written during the walk")

func requireTradePairDaysTrigger(ctx context.Context, store tradePairDaysStore) error {
	installed, err := store.TradePairDaysTriggerInstalled(ctx)
	if err != nil {
		return err
	}
	if !installed {
		return errTradePairDaysNoTrigger
	}
	return nil
}

// runTradePairDaysBuild walks every trades chunk up to now, newest first so an older chunk adds nothing for a market a
// newer one already covered, and marks the table built only after a -write run covered them all.
func runTradePairDaysBuild(ctx context.Context, store tradePairDaysStore, write bool, now time.Time, out io.Writer,
	progress func(total, cursor uint64),
) error {
	if err := requireTradePairDaysTrigger(ctx, store); err != nil {
		return err
	}
	// Every chunk there is: a mis-dated trade, far past or future, is a stored trade too.
	chunks, err := store.TradesChunksInRange(ctx, time.Date(1, 1, 1, 0, 0, 0, 0, time.UTC), now.AddDate(1000, 0, 0))
	if err != nil {
		return err
	}
	var total int64
	for i := len(chunks) - 1; i >= 0; i-- {
		c := chunks[i]
		n, err := store.BuildTradePairDays(ctx, c.RangeStart, c.RangeEnd, write)
		if err != nil {
			return fmt.Errorf("trade-pair-days-build: chunk [%s, %s): %w; re-run to continue (nothing is marked built)",
				c.RangeStart.Format(time.RFC3339), c.RangeEnd.Format(time.RFC3339), err)
		}
		total += n
		done := len(chunks) - i
		progress(uint64(len(chunks)), uint64(done))
		_, _ = fmt.Fprintf(out, "trade-pair-days-build: chunk %d/%d [%s, %s): %s: %d\n", done, len(chunks),
			c.RangeStart.Format("2006-01-02"), c.RangeEnd.Format("2006-01-02"),
			opsutil.WriteModeVerb(write, "recorded", "WOULD record"), n)
	}
	if !write {
		_, _ = fmt.Fprintf(out, "trade-pair-days-build: dry run over %d chunk(s): WOULD record at most %d row(s) (a market is counted in every chunk it traded in; -write records it once); nothing marked built\n", len(chunks), total)
		return nil
	}
	// Checked again: a trigger switched off during the walk left trades untracked.
	if err := requireTradePairDaysTrigger(ctx, store); err != nil {
		return err
	}
	if err := store.MarkTradePairDaysBuilt(ctx); err != nil {
		return err
	}
	_, _ = fmt.Fprintf(out, "trade-pair-days-build: done. %d chunk(s), %d row(s) recorded; marked built\n", len(chunks), total)
	return nil
}
