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

// ApplyForexPrimary installs the configured primary's read policy on store and, for the daily primary, schedules the worker's
// feed to switch: both take effect at forex.switch_at, so before it every answer is the massive primary's. The massive primary
// leaves both exactly as constructed.
func ApplyForexPrimary(ctx context.Context, cfg config.ForexConfig, store *timescale.Store, w *forex.Worker, logger *slog.Logger) (*forex.Worker, error) {
	switchAt, err := cfg.SwitchTime()
	if err != nil {
		return nil, err
	}
	store.UseForexPrimary(cfg.Primary, switchAt)
	if cfg.Primary != config.ForexPrimaryFrankfurter {
		return w, nil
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
	return w.SwitchPrimaryAt(p, switchAt), nil
}
