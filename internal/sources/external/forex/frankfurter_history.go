package forex

import (
	"fmt"
	"math/big"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/sources/external/frankfurter"
)

// HistoricalSource labels an fx_quotes row re-derived from ECB reference rates through Frankfurter.
const HistoricalSource = "frankfurter-historical"

// ECBRebaseTolerance is how far the API's USD-base ECB entries may sit from the exact EUR-base cross: the API rebases a
// provider's rates to the row's base and rounds them to about five significant digits, a relative error below 1e-4.
var ECBRebaseTolerance = big.NewRat(1, 10000)

// ECBCrossCheck compares each ECB provider entry in blend (USD base, expand=providers) with the exact cross of ecbEUR (ECB's
// own EUR base) for the same observation date. off lists the entries further apart than [ECBRebaseTolerance].
func ECBCrossCheck(blend, ecbEUR []frankfurter.Rate) (checked int, off []string) {
	exact := crossFromEUR(ecbEUR)
	for _, r := range blend {
		for _, p := range r.Providers {
			want, ok := new(big.Rat).SetString(exact[p.ObsDate][r.Quote])
			if p.Key != ecbKey || !ok || want.Sign() <= 0 {
				continue
			}
			checked++
			if dev := relDev(p.Rate, want); dev == nil || dev.Cmp(ECBRebaseTolerance) > 0 {
				off = append(off, fmt.Sprintf("%s %s: entry %s, EUR-base cross %s", p.ObsDate, r.Quote, p.Rate, RateText(want)))
			}
		}
	}
	return checked, off
}

// HistoryRow is one re-derived fx_quotes day: units of Ticker per 1 USD as exact NUMERIC text.
type HistoryRow struct {
	Date, Ticker, Rate, Source string
}

// HistoryFromECB resolves each ECB value date in recs (ECB's own EUR-base rates, so the USD cross is exact) under the policy
// in force that day: ECB-provider tickers and the pegs anchored on USD or on one of them. Tickers whose policy needs another
// series (the blend, a home bank) get no history row.
func HistoryFromECB(recs []frankfurter.Rate, policies []SourcePolicy) []HistoryRow {
	cells := crossFromEUR(recs)
	var out []HistoryRow
	for _, d := range sortedKeys(cells) {
		day, err := time.Parse(time.DateOnly, d)
		if err != nil {
			continue
		}
		pol := PolicyAt(policies, day)
		resolved := map[string]Resolved{}
		var get func(string) (Resolved, error)
		get = func(t string) (Resolved, error) {
			if r, ok := resolved[t]; ok {
				return r, nil
			}
			p, ok := pol[t]
			var r Resolved
			var err error
			switch {
			case ok && p.Kind == PolicyProvider && p.ProviderKey == ecbKey:
				r, err = Resolve(p, Cells{Provider: map[string]map[string]string{ecbKey: cells[d]}}, get)
				r.Source = HistoricalSource
			case ok && p.Kind == PolicyPeg:
				r, err = Resolve(p, Cells{}, get)
			default:
				err = errWithheld
			}
			if err != nil {
				return Resolved{}, err
			}
			resolved[t] = r
			return r, nil
		}
		for _, t := range sortedKeys(pol) {
			if r, err := get(t); err == nil {
				out = append(out, HistoryRow{Date: d, Ticker: t, Rate: r.RateString(), Source: r.Source})
			}
		}
	}
	return out
}
