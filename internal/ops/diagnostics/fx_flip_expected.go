package diagnostics

import (
	"fmt"
	"math/big"
	"sort"
	"strings"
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

// fxFlipAccept parses -accept-review: a comma-separated list of [fxFlipReview] tickers.
func fxFlipAccept(list string) (map[string]bool, error) {
	out := map[string]bool{}
	for _, t := range strings.Split(list, ",") {
		if t = strings.ToUpper(strings.TrimSpace(t)); t == "" {
			continue
		}
		if _, ok := fxFlipReview[t]; !ok {
			names := make([]string, 0, len(fxFlipReview))
			for n := range fxFlipReview {
				names = append(names, n)
			}
			sort.Strings(names)
			return nil, fmt.Errorf("-accept-review %s: not a review ticker (%s)", t, strings.Join(names, ", "))
		}
		out[t] = true
	}
	return out, nil
}
