package obs

import "github.com/prometheus/client_golang/prometheus"

// LendingCollateralPriceJump is a lending collateral asset's latest closed 5-minute move against its trailing 24h average, as a
// signed fraction (0.10 = +10%); the series is absent while the asset has no observation. Labelled by asset and rule only:
// assets are the collateral reserves of the tracked pools, so the set is bounded.
var LendingCollateralPriceJump = prometheus.NewGaugeVec(prometheus.GaugeOpts{
	Name: "stellarindex_lending_collateral_price_jump",
	Help: "Shadow detector: a lending collateral asset's on-chain price in the latest closed 5-minute window (rule vwap_5m_vs_24h) or the latest Reflector DEX round (rule oracle_round_vs_24h) against its trailing 24h VWAP, as a signed fraction. Absent when the asset has no observation.",
}, []string{"asset", "rule"})

// LendingCollateralPriceJumpReadErrorsTotal counts the collateral jump detector's failed reads by stage; a failed read emits no observation.
var LendingCollateralPriceJumpReadErrorsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "stellarindex_lending_collateral_price_jump_read_errors_total",
	Help: "Collateral price-jump detector reads that failed, by stage (collateral|vwap|oracle); the asset gets no observation for that window.",
}, []string{"stage"})

// Collateral jump detector read stages.
const (
	CollateralJumpStageCollateral = "collateral"
	CollateralJumpStageVWAP       = "vwap"
	CollateralJumpStageOracle     = "oracle"
)

func init() {
	Registry.MustRegister(LendingCollateralPriceJump, LendingCollateralPriceJumpReadErrorsTotal)
	for _, s := range []string{CollateralJumpStageCollateral, CollateralJumpStageVWAP, CollateralJumpStageOracle} {
		LendingCollateralPriceJumpReadErrorsTotal.WithLabelValues(s)
	}
}
