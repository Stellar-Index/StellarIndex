package client

// PriceFXBasis labels a closed-surface fiat cross converted at a daily reference rate; every field is omitted under an hourly
// fixing and on a price that needed no conversion.
type PriceFXBasis struct {
	// FXValueDate is the day (YYYY-MM-DD) the rate is for; on a fiat/fiat cross the older leg's.
	FXValueDate string `json:"fx_value_date,omitempty"`
	// FXRateKind is "reference", "peg" or "official_dual_rate" (an official rate where more than one exists).
	FXRateKind string `json:"fx_rate_kind,omitempty"`
	// FXConfidence is "normal" or "disputed" (the published reference rates for the currency disagree).
	FXConfidence string `json:"fx_confidence,omitempty"`
}
