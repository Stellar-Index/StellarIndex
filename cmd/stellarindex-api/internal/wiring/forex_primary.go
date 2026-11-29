package wiring

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/Stellar-Index/StellarIndex/internal/config"
	"github.com/Stellar-Index/StellarIndex/internal/sources/external/forex"
	"github.com/Stellar-Index/StellarIndex/internal/sources/external/frankfurter"
	"github.com/Stellar-Index/StellarIndex/internal/storage/timescale"
)

// ApplyForexPrimary installs the configured primary's read policy on store and, for the daily primary, swaps the worker's
// feed; the massive primary leaves both exactly as constructed.
func ApplyForexPrimary(ctx context.Context, cfg config.ForexConfig, store *timescale.Store, w *forex.Worker, logger *slog.Logger) (*forex.Worker, error) {
	store.SetFXReadPolicy(timescale.FXReadPolicyFor(cfg.Primary))
	if cfg.Primary != config.ForexPrimaryFrankfurter {
		return w, nil
	}
	switchAt, err := cfg.SwitchTime()
	if err != nil {
		return nil, err
	}
	rows, err := store.FXSourcePolicies(ctx)
	if err != nil {
		return nil, fmt.Errorf("forex primary: %w", err)
	}
	p, err := forex.NewFrankfurterProvider(forex.FrankfurterOptions{
		V2: frankfurter.NewV2(), Policies: forex.PoliciesFromRows(rows), SwitchAt: switchAt, Writer: store, Logger: logger,
	})
	if err != nil {
		return nil, fmt.Errorf("forex primary: %w", err)
	}
	return w.WithPrimary(p), nil
}
