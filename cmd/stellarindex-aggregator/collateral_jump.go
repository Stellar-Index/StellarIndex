package main

import (
	"context"
	"errors"
	"log/slog"
	"sync"

	"github.com/Stellar-Index/StellarIndex/internal/aggregate/collateraljump"
	"github.com/Stellar-Index/StellarIndex/internal/storage/clickhouse"
	"github.com/Stellar-Index/StellarIndex/internal/storage/timescale"
	"github.com/Stellar-Index/StellarIndex/internal/worker"
)

// startCollateralJump runs the shadow collateral price-jump detector: it reads served prices and lending configs and only sets
// a gauge. The lake's SAC lookup arms in the background, as the priceless-coverage tripwire's does.
func startCollateralJump(ctx context.Context, store *timescale.Store, lakeAddr string, logger *slog.Logger, wg *sync.WaitGroup) {
	log := logger.With("component", "collateral-jump")
	d := collateraljump.New(store, store, collateraljump.Options{Logger: log})
	if lakeAddr != "" {
		wg.Add(1)
		go func() {
			defer worker.Recover(logger, "collateral-jump-sac-dial")
			defer wg.Done()
			sacReader, ok := dialLakeReaderWithRetry(ctx, log, lakeAddr, clickhouse.NewExplorerReader,
				"collateral-jump: ClickHouse SAC resolver unavailable — classic SAC reserves read through the alias registry only, retrying",
				"collateral-jump: ClickHouse SAC resolver reached — SAC reserves resolve to their classic asset")
			if !ok {
				return
			}
			defer func() { _ = sacReader.Close() }()
			d.SetResolveSAC(func(ctx context.Context, contractID string) (string, bool) {
				name, ok, err := sacReader.SACClassicAssetName(ctx, contractID)
				if err != nil || !ok {
					return "", false
				}
				return canonicalSACName(name)
			})
			<-ctx.Done()
		}()
	}
	wg.Add(1)
	go func() {
		defer worker.Recover(logger, "collateral-jump")
		defer wg.Done()
		if err := d.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
			log.Error("collateral jump detector exited with error", "err", err)
		}
	}()
	log.Info("collateral price-jump detector: wired (shadow: metric only)")
}
