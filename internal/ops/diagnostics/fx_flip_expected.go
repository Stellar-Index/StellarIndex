package diagnostics

import (
	"fmt"
	"maps"
	"math/big"
	"slices"
	"strings"

	"github.com/Stellar-Index/StellarIndex/internal/sources/external/forex"
)

// fxFlipExpectedCap bounds an expected entry's tolerance: its gap plus fxFlipExpectedMargin.
var fxFlipExpectedCap = big.NewRat(10, 100)

// fxFlipExpected is the expected deviation from the stored series of each ticker whose stored rate is known to sit away from
// the daily primary's: the largest daily gap, in percent rounded up, measured over a month of both series.
var fxFlipExpected = map[string]int64{
	// confidence 'disputed'
	"CDF": 2, "DZD": 2,
	// rate_kind 'official_dual_rate', not pegged
	"ARS": 1, "BOB": 4, "EGP": 2, "ETB": 4, "IQD": 3, "LBP": 2, "LYD": 1, "NGN": 3, "SDG": 8,
	// normal tickers whose stored series ran more than 5% from the daily one
	"COP": 6, "GYD": 6, "PYG": 7, "SOS": 8,
}

// fxFlipReview holds the tickers whose expected gap is too wide for [fxFlipExpected], in percent rounded up. Each fails the
// check until named in -accept-review after a look at its printed rates.
var fxFlipReview = map[string]int64{
	"DOP": 12, // disputed
	"MUR": 18,
	// Resolves through CBSSC; the 14% was measured on the blend, which its policy note puts about 1.6% from CBSSC.
	"SCR": 15,
}

// fxFlipAccept parses -accept-review: a comma-separated list of tickers, checked by [fxFlipAcceptable] once policies are read.
func fxFlipAccept(list string) map[string]bool {
	out := map[string]bool{}
	for _, t := range strings.Split(list, ",") {
		if t = strings.ToUpper(strings.TrimSpace(t)); t != "" {
			out[t] = true
		}
	}
	return out
}

// fxFlipAcceptable refuses an accepted ticker that is neither an [fxFlipReview] ticker nor a peg under current.
func fxFlipAcceptable(accept map[string]bool, current map[string]forex.SourcePolicy) error {
	for _, t := range slices.Sorted(maps.Keys(accept)) {
		if _, review := fxFlipReview[t]; review || current[t].Kind == forex.PolicyPeg {
			continue
		}
		names := slices.Sorted(maps.Keys(fxFlipReview))
		return fmt.Errorf("-accept-review %s: neither a review ticker (%s) nor a peg", t, strings.Join(names, ", "))
	}
	return nil
}
