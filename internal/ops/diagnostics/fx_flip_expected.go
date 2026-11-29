package diagnostics

// fxFlipExpected is the expected deviation from the stored series of each ticker whose stored rate is known to sit away from
// the daily primary's: the largest daily gap, in percent rounded up, measured over a month of both series. Direction is +1
// when the daily rate is expected above the stored one, -1 below, 0 when the comparison recorded no consistent sign.
var fxFlipExpected = map[string]struct{ gapPct, direction int64 }{
	// confidence 'disputed'
	"CDF": {2, 0}, "DOP": {12, 0}, "DZD": {2, 0},
	// rate_kind 'official_dual_rate', not pegged
	"ARS": {1, 0}, "BOB": {4, 0}, "EGP": {2, 0}, "ETB": {4, 0}, "IQD": {3, 0}, "LBP": {2, 0}, "LYD": {1, 0}, "NGN": {3, 0}, "SDG": {8, 0},
	// normal tickers whose stored series ran more than 5% from the daily one
	"COP": {6, 0}, "GYD": {6, 0}, "MUR": {18, 0}, "PYG": {7, 0}, "SCR": {14, 0}, "SOS": {8, 0},
}
