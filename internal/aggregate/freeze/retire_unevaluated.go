package freeze

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/canonical"
)

// RetireUnevaluated retires every non-escalated window ladder on an open row whose (pair, window) the lifecycle owner
// does not evaluate. Nothing can release such a ladder, so under [WithUnreleasedHorizon] it would hold its row, and
// every sibling's release, for the whole horizon. An escalated ladder is left for the operator. Run once at startup,
// before the owner's first tick and the first [Recovery] sweep.
func RetireUnevaluated(
	ctx context.Context,
	lister OpenFreezeLister,
	store WindowLadderStore,
	evaluated func(asset, quote canonical.Asset, window time.Duration) bool,
	logger *slog.Logger,
) (int, error) {
	open, err := lister.ListOpen(ctx)
	if err != nil {
		return 0, fmt.Errorf("freeze: retire unevaluated: list open rows: %w", err)
	}
	retired := 0
	for _, p := range open {
		ladders, _, ok, err := store.LoadWindowLadders(ctx, p.Asset, p.Quote)
		if err != nil {
			return retired, fmt.Errorf("freeze: retire unevaluated: load %s/%s: %w", p.Asset.String(), p.Quote.String(), err)
		}
		if !ok {
			continue
		}
		for window, st := range ladders {
			if !st.Active() || st.Escalated || evaluated(p.Asset, p.Quote, window) {
				continue
			}
			if err := store.SaveWindowLadder(ctx, p.Asset, p.Quote, window, State{}); err != nil {
				return retired, fmt.Errorf("freeze: retire unevaluated: retire %s/%s %s: %w",
					p.Asset.String(), p.Quote.String(), window, err)
			}
			retired++
			logger.Info("freeze ladder retired — its window is no longer evaluated",
				"asset", p.Asset.String(), "quote", p.Quote.String(), "window", window.String(),
				"fired_at", st.FiredAt, "hold_until", st.HoldUntil)
		}
	}
	return retired, nil
}
