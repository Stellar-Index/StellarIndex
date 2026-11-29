package obs

import "github.com/prometheus/client_golang/prometheus"

// FXObservationFetchesTotal counts the daily FX primary's upstream requests by HTTP status (0 = transport error).
var FXObservationFetchesTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "stellarindex_fx_observation_fetches_total",
	Help: "Requests the daily FX primary made to its reference-rate provider, by HTTP status (0 = transport error).",
}, []string{"status"})

// FXObservationCellsChangedTotal counts fx_observations rows inserted because a cell's value changed.
var FXObservationCellsChangedTotal = prometheus.NewCounter(prometheus.CounterOpts{
	Name: "stellarindex_fx_observation_cells_changed_total",
	Help: "fx_observations rows inserted: reported cells whose value differed from the newest stored one.",
})

// FXPegWitnessDeparted is 1 for a pegged ticker whose witnesses refuted the peg on the newest value date, so no peg row was written.
var FXPegWitnessDeparted = prometheus.NewGaugeVec(prometheus.GaugeOpts{
	Name: "stellarindex_fx_peg_witness_departed",
	Help: "1 when a pegged currency's witnesses departed from the peg (home central bank over 1% on two value dates, or a 3+ witness median over 2%) and its peg row was not written; 0.5 when a witness is past 0.5%; -1 when too few witnesses reported to refute the peg; else 0.",
}, []string{"ticker"})

// FXPolicyUnresolved is the number of policy tickers the daily primary could not resolve on its newest value date.
var FXPolicyUnresolved = prometheus.NewGauge(prometheus.GaugeOpts{
	Name: "stellarindex_fx_policy_unresolved",
	Help: "Tickers with a non-withhold fx_source_policy row that the daily FX primary could not resolve at its newest value date.",
})

func init() {
	Registry.MustRegister(FXObservationFetchesTotal, FXObservationCellsChangedTotal, FXPegWitnessDeparted, FXPolicyUnresolved)
}
