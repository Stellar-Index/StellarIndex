package obs

import "github.com/prometheus/client_golang/prometheus"

// OracleStreamFirstSeenTotal counts oracle streams the registry job saw for the first time, never the first-run seed.
var OracleStreamFirstSeenTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "stellarindex_oracle_stream_first_seen_total",
	Help: "Oracle price streams (source, contract, asset, quote) seen for the first time by the aggregator's registry job; mapped=false when the asset or quote is a raw: id. The first-run seed is not counted.",
}, []string{"source", "mapped"})

// OracleUnmappedStreams is the registry's unacknowledged unmapped rows per source; it drops when an operator acknowledges them.
var OracleUnmappedStreams = prometheus.NewGaugeVec(prometheus.GaugeOpts{
	Name: "stellarindex_oracle_unmapped_streams",
	Help: "Unmapped oracle streams (asset or quote is a raw: id) in oracle_stream_registry that no operator has acknowledged, per source, as of the registry job's last run.",
}, []string{"source"})

// OracleStreamRegistryRunsTotal counts registry job runs by outcome (ok, error).
var OracleStreamRegistryRunsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "stellarindex_oracle_stream_registry_runs_total",
	Help: "Aggregator oracle stream registry job runs by outcome (ok|error).",
}, []string{"outcome"})

// OracleStreamRegistryLastSuccessUnix stamps the registry job's last successful run; `time() - this` drives the stale alert.
var OracleStreamRegistryLastSuccessUnix = prometheus.NewGauge(prometheus.GaugeOpts{
	Name: "stellarindex_oracle_stream_registry_last_success_unix",
	Help: "Unix seconds of the aggregator oracle stream registry job's last successful run; 0 until the first.",
})

func init() {
	Registry.MustRegister(OracleStreamFirstSeenTotal, OracleUnmappedStreams, OracleStreamRegistryRunsTotal,
		OracleStreamRegistryLastSuccessUnix)
	for _, o := range []string{"ok", "error"} {
		OracleStreamRegistryRunsTotal.WithLabelValues(o)
	}
}
