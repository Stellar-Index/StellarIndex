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

// FXFixingsLateInsertsTotal counts fx_fixings rows inserted with a binds_at already more than the fixing lag in the past.
var FXFixingsLateInsertsTotal = prometheus.NewCounter(prometheus.CounterOpts{
	Name: "stellarindex_fx_fixings_late_inserts_total",
	Help: "fx_fixings rows inserted with a binds_at more than the 3 h fixing lag before the commit: a bucket some region may already have served without the row now binds it.",
})

// ExternalFXStandbyActive is 1 while the forex worker's served snapshot came from a standby rather than its primary.
var ExternalFXStandbyActive = prometheus.NewGauge(prometheus.GaugeOpts{
	Name: "stellarindex_external_fx_standby_active",
	Help: "1 when the forex worker's last refresh served rates from a standby feed (the primary failed or was a session stale), 0 when the primary served them.",
})

// ExternalFXDailyPrimary is 1 while the forex worker's primary is the daily reference-rate feed, 0 under the hourly vendor.
var ExternalFXDailyPrimary = prometheus.NewGauge(prometheus.GaugeOpts{
	Name: "stellarindex_external_fx_daily_primary",
	Help: "1 while the forex worker's primary in force is the daily reference-rate feed (from forex.switch_at), 0 under the hourly vendor.",
})

// FXFixingsNewestBindsAtUnix is the newest binds_at among the daily primary's committed fx_fixings rows, USD pegs excluded.
var FXFixingsNewestBindsAtUnix = prometheus.NewGaugeVec(prometheus.GaugeOpts{
	Name: "stellarindex_fx_fixings_newest_binds_at_unix",
	Help: "Newest binds_at among the daily FX primary's committed fx_fixings rows, USD pegs excluded (they are written a day ahead), per forex primary. Absent under the hourly vendor.",
}, []string{"source"})

func init() {
	Registry.MustRegister(FXObservationFetchesTotal, FXObservationCellsChangedTotal, FXPegWitnessDeparted, FXPolicyUnresolved,
		FXFixingsLateInsertsTotal, ExternalFXStandbyActive, ExternalFXDailyPrimary, FXFixingsNewestBindsAtUnix)
}
