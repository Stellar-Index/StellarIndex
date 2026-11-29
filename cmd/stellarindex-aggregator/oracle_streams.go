package main

import (
	"context"
	"errors"
	"log/slog"
	"sync"

	"github.com/Stellar-Index/StellarIndex/internal/aggregate/oraclestreams"
	"github.com/Stellar-Index/StellarIndex/internal/storage/timescale"
	"github.com/Stellar-Index/StellarIndex/internal/worker"
)

// startOracleStreamRegistry runs the oracle_stream_registry writer. Always on: a new oracle stream must be reported whatever
// else this host has enabled.
func startOracleStreamRegistry(ctx context.Context, store *timescale.Store, logger *slog.Logger, wg *sync.WaitGroup) {
	log := logger.With("component", "oracle-stream-registry")
	w := oraclestreams.New(store, oraclestreams.Options{Logger: log})
	wg.Add(1)
	go func() {
		defer worker.Recover(logger, "oracle-stream-registry")
		defer wg.Done()
		if err := w.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
			log.Error("oracle stream registry exited with error", "err", err)
		}
	}()
	log.Info("oracle stream registry: wired", "interval", oraclestreams.DefaultInterval)
}
