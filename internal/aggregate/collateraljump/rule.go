package collateraljump

import (
	"math/big"

	"github.com/Stellar-Index/StellarIndex/internal/storage/timescale"
)

// Rule labels on stellarindex_lending_collateral_price_jump.
const (
	// RuleVWAP is the closed 5-minute on-chain VWAP against the trailing 24h VWAP.
	RuleVWAP = "vwap_5m_vs_24h"
	// RuleOracle is the latest Reflector DEX round against the trailing 24h VWAP.
	RuleOracle = "oracle_round_vs_24h"
)

var (
	// jumpThreshold: on a two-week USTRY baseline 0 of 1,201 windows passed 10% (max 5.09%); the oracle-moving print read +9,987%.
	jumpThreshold = big.NewRat(1, 10)
	// minWindowUSD: that baseline's largest move was a $0.00 dust trade, while the oracle-moving print (0.0501 USTRY, $5.35) clears $1.
	minWindowUSD = big.NewRat(1, 1)
	one          = big.NewRat(1, 1)
)

// quoteDecimals is the decimals of every route's quote leg: USDC and XLM are both 7-decimal tokens.
const quoteDecimals = 7

// vwap is a window's raw VWAP; ok=false when the window holds no priced trade, which is no observation, never 0.
func vwap(s timescale.PairWindowSums) (*big.Rat, bool) {
	if s.BaseLeg == nil || s.QuoteLeg == nil || s.BaseLeg.Sign() <= 0 || s.QuoteLeg.Sign() <= 0 {
		return nil, false
	}
	return new(big.Rat).Quo(s.QuoteLeg, s.BaseLeg), true
}

// Move is price / reference - 1: +0.10 is 10% above the reference.
func Move(price, reference *big.Rat) *big.Rat {
	m := new(big.Rat).Quo(price, reference)
	return m.Sub(m, one)
}

// Fires reports |move| > 10%; strict, so a move of exactly 10% does not fire.
func Fires(move *big.Rat) bool {
	return new(big.Rat).Abs(move).Cmp(jumpThreshold) > 0
}

// legSums is one route leg's window and baseline sums.
type legSums struct{ window, baseline timescale.PairWindowSums }

// routePrices multiplies the legs' VWAPs into the route's USDC price at raw scale; nil means no observation. The first leg is the
// collateral asset's own book, and its window must carry at least minWindowUSD.
func routePrices(legs []legSums) (window, baseline *big.Rat) {
	window, baseline = new(big.Rat).Set(one), new(big.Rat).Set(one)
	for i, l := range legs {
		if baseline != nil {
			if v, ok := vwap(l.baseline); ok {
				baseline.Mul(baseline, v)
			} else {
				baseline = nil
			}
		}
		if window != nil {
			v, ok := vwap(l.window)
			if !ok || (i == 0 && (l.window.USDVolume == nil || l.window.USDVolume.Cmp(minWindowUSD) < 0)) {
				window = nil
			} else {
				window.Mul(window, v)
			}
		}
	}
	return window, baseline
}

// vwapMove is Rule 1 over every route with both a window and a baseline; the largest absolute move wins.
func vwapMove(routes [][]legSums) (*big.Rat, bool) {
	var best *big.Rat
	for _, r := range routes {
		w, b := routePrices(r)
		if w == nil || b == nil {
			continue
		}
		m := Move(w, b)
		if best == nil || new(big.Rat).Abs(m).Cmp(new(big.Rat).Abs(best)) > 0 {
			best = m
		}
	}
	return best, best != nil
}

// baselineUSD is the first route's (stablecoin-quoted first) baseline price in USDC per whole token.
func baselineUSD(routes [][]legSums, decimals uint32) (*big.Rat, bool) {
	for _, r := range routes {
		if _, b := routePrices(r); b != nil {
			return wholeTokenPrice(b, decimals), true
		}
	}
	return nil, false
}

// wholeTokenPrice turns a raw-unit price (quote base units per asset base unit) into quote per whole token: raw * 10^(decimals-7).
func wholeTokenPrice(raw *big.Rat, decimals uint32) *big.Rat {
	exp := int64(decimals) - quoteDecimals
	scale := new(big.Int).Exp(big.NewInt(10), big.NewInt(abs(exp)), nil)
	out := new(big.Rat).Set(raw)
	if exp >= 0 {
		return out.Mul(out, new(big.Rat).SetInt(scale))
	}
	return out.Quo(out, new(big.Rat).SetInt(scale))
}

func abs(n int64) int64 {
	if n < 0 {
		return -n
	}
	return n
}
