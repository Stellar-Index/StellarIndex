package domain

import "time"

// fx_observations.series values (migration 0244).
const (
	FXSeriesBlend    = "blend"
	FXSeriesProvider = "provider"
)

// FXObservationFetch is one fx_observation_fetches row: an upstream request's log.
type FXObservationFetch struct {
	FetchedAt  time.Time
	Endpoint   string
	HTTPStatus int
	Latency    time.Duration
	Error      string
}

// FXObservation is one reported cell: units of Ticker per 1 USD on ValueDate, as upstream decimal text. ObsDate and Excluded are a
// provider entry's own observation date and blend exclusion.
type FXObservation struct {
	Series, Provider, Ticker string
	Base                     string // "" reads as USD
	ValueDate                time.Time
	Rate, ObsDate            string
	Excluded                 bool
}

// FXSourcePolicy is one fx_source_policy row (migration 0245).
type FXSourcePolicy struct {
	Ticker         string
	EffectiveFrom  time.Time
	Kind           string
	PegAnchor      string
	PegTickerUnits string // peg: PegTickerUnits of Ticker = PegAnchorUnits of PegAnchor
	PegAnchorUnits string
	ProviderKey    string
	Witnesses      []string
	RateKind       string
	Confidence     string
	SettleHours    int
	Citation       string
}
