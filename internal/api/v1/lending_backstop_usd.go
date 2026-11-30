package v1

import (
	"context"
	"math/big"

	"github.com/Stellar-Index/StellarIndex/internal/cometlp"
	"github.com/Stellar-Index/StellarIndex/internal/obs"
	"github.com/Stellar-Index/StellarIndex/internal/sources/blnt"
	"github.com/Stellar-Index/StellarIndex/internal/storage/clickhouse"
)

// Reasons a backstop amount carries no USD value.
const (
	backstopUSDLPShare        = "lp_share_unvalued"
	backstopUSDUnpriced       = "unpriced"
	backstopUSDDecimals       = "decimals_unknown"
	backstopUSDScaleMismatch  = "price_scale_mismatch"
	backstopUSDNoBalance      = "balance_unavailable"
	backstopUSDTokenUnknown   = "token_unknown"
	backstopUSDNegativeAmount = "negative_amount"
	// backstopUSDPriceReadFailed degrades the response: the token may well have a price.
	backstopUSDPriceReadFailed = exclusionPriceReadFailed
	// backstopUSDWithheld: a gate refused the token's price, so it is not unpriced.
	backstopUSDWithheld = exclusionPriceWithheld
)

// tokenUSD values amount base units of token at its current price exactly as buildReserveView values a reserve: the reserve
// decimals and price path, refusing a price normalised on a different scale. reason is set when usd is nil.
func (s *Server) tokenUSD(ctx context.Context, token string, amount *big.Int) (usd *big.Rat, price string, stale bool, reason string) {
	sc := s.reserveDecimals(ctx, clickhouse.BlendReserveState{Asset: token})
	switch {
	case sc.unread:
		return nil, "", false, backstopUSDPriceReadFailed
	case !sc.known:
		return nil, "", false, backstopUSDDecimals
	}
	dec := sc.dec
	rp := s.reservePriceUSD(ctx, token)
	if rp.price == "" {
		switch {
		case rp.unread:
			return nil, "", false, backstopUSDPriceReadFailed
		case rp.withheld:
			return nil, "", false, backstopUSDWithheld
		}
		return nil, "", false, backstopUSDUnpriced
	}
	price, stale = rp.price, rp.stale
	if rp.scale != dec {
		obs.NonstandardDecimalsLockstepMismatchTotal.WithLabelValues("lending_backstop", "").Inc()
		return nil, "", false, backstopUSDScaleMismatch
	}
	v, err := usdValueRat(amount, price, dec)
	if err != nil {
		return nil, "", false, backstopUSDUnpriced
	}
	if v.Sign() < 0 {
		return nil, "", false, backstopUSDNegativeAmount
	}
	return v, price, stale, ""
}

// backstopUnitUSD values a backstop amount in unit token. Only a BLNT tier of a plain token is valued: a Blend backstop and a BLNT
// BlntUsdc/BlntXlm tier hold Comet LP shares, and an asset kind not listed here is withheld, never assumed to be a token.
func (s *Server) backstopUnitUSD(ctx context.Context, protocol, asset, token string, amount *big.Int) (*big.Rat, string, bool, string) {
	if protocol != blnt.SourceName {
		return nil, "", false, backstopUSDLPShare
	}
	switch asset {
	case "Usdc", "Xlm":
		return s.tokenUSD(ctx, token, amount)
	case "BlntUsdc", "BlntXlm":
		return nil, "", false, backstopUSDLPShare
	default:
		return nil, "", false, backstopUSDTokenUnknown
	}
}

// valueBackstopView sets each tier's tokens_usd and the view's total_usd; the total is a lower bound when a tier is unvalued.
// flags.Degraded reports a tier left unvalued by a failed read; lastGood names why an LP state is a last-good copy.
func (s *Server) valueBackstopView(ctx context.Context, view *LendingBackstopView, st clickhouse.LendingBackstopState) (flags Flags, lastGood string) {
	protocol := ""
	if view.Protocol != nil {
		protocol = *view.Protocol
	}
	lp := s.newLPValuer(ctx)
	var vals []*big.Rat
	for i, t := range st.Tiers {
		token := t.Token
		if token == "" {
			token = st.Token
		}
		usd, stale, failed := s.valueBackstopTier(ctx, lp, protocol, t, token, &view.Tiers[i])
		vals = append(vals, usd)
		flags.Stale, flags.Degraded = flags.Stale || stale, flags.Degraded || failed
	}
	sum, _ := reservesUSDSum(vals)
	view.Excluded = backstopExcluded(view.Tiers)
	view.LowerBound = sum != nil && len(view.Excluded) > 0
	if sum != nil {
		view.TotalUSD = strRef(usdCents(sum, view.LowerBound))
	}
	flags.Stale, flags.Degraded = flags.Stale || lp.flags.Stale, flags.Degraded || lp.flags.Degraded
	return flags, lp.lastGood
}

// backstopExcluded names what a sum of the tiers' tokens_usd leaves out: each unvalued tier, and the other leg of each LP
// tier valued at its floor (at the quote price the floor names).
func backstopExcluded(tiers []LendingBackstopTierView) []LendingBackstopExcluded {
	out := []LendingBackstopExcluded{}
	for _, tv := range tiers {
		switch {
		case tv.TokensUSD == nil:
			reason := backstopUSDNoBalance
			if tv.USDReason != nil {
				reason = *tv.USDReason
			}
			out = append(out, LendingBackstopExcluded{Tier: tv.Tier, Part: "tier", Reason: reason})
		case tv.LPValue != nil:
			out = append(out, LendingBackstopExcluded{Tier: tv.Tier, Part: "lp_non_quote_leg", Reason: lpReasonQuoteLegOnly})
		}
	}
	return out
}

// valueBackstopTier sets one tier's tokens_usd, or its usd_reason: a plain token at its price, a Comet LP share by its LP value.
// degraded reports a failed price read.
func (s *Server) valueBackstopTier(ctx context.Context, lp *lpValuer, protocol string, t clickhouse.BackstopTierState, token string, tv *LendingBackstopTierView) (usd *big.Rat, stale, degraded bool) {
	if t.Balance == nil || token == "" {
		tv.USDReason = strRef(backstopUSDNoBalance)
		if t.Balance != nil {
			tv.USDReason = strRef(backstopUSDTokenUnknown)
		}
		return nil, false, false
	}
	usd, price, stale, reason := s.backstopUnitUSD(ctx, protocol, t.Asset, token, t.Balance.Tokens)
	if reason == backstopUSDLPShare {
		if lv, u, ok := lp.value(token, t.Balance.Tokens); ok {
			usd, price, stale, reason = u, "", false, lpHeadlineReason(lv, u)
			tv.LPValue = lv
		}
	}
	tv.USDReason = nonEmptyPtr(reason)
	if usd == nil {
		return nil, false, reason == backstopUSDPriceReadFailed
	}
	tv.TokensUSD, tv.PriceUSD, tv.PriceStale = strRef(usd.FloatString(2)), nonEmptyPtr(price), stale
	return usd, stale, false
}

// lpHeadlineReason is a Comet LP tier's usd_reason: the LP value's reason when it has no headline, and a headline that
// rounds down to zero says so.
func lpHeadlineReason(lv *LendingBackstopLPValue, usd *big.Rat) string {
	switch {
	case usd == nil && lv.Reason != nil:
		return *lv.Reason
	case usd == nil:
		return backstopUSDLPShare
	case lv.Reason != nil && *lv.Reason == cometlp.ReasonBelowPrecision:
		return cometlp.ReasonBelowPrecision
	}
	return ""
}

// valueProtocolBackstop sets tokens_usd on each per-token backstop sum and the protocol's backstop_total_usd; the total is a lower
// bound when a token is unvalued, stale-priced (kept on its entry, named price_stale) or a pool's backstop was left out. degraded
// reports a token left unvalued by a failed price read.
func (s *Server) valueProtocolBackstop(ctx context.Context, st *LendingProtocolStats, prices *priceTally) (degraded bool) {
	var vals []*big.Rat
	for i := range st.Backstop {
		b := &st.Backstop[i]
		amt, ok := new(big.Int).SetString(b.Tokens, 10)
		if !ok {
			b.USDReason = strRef(backstopUSDNoBalance)
			vals = append(vals, nil)
			continue
		}
		usd, _, stale, reason := s.backstopUnitUSD(ctx, st.Protocol, b.asset, b.BackstopToken, amt)
		vals = append(vals, usd)
		if usd == nil {
			b.USDReason = strRef(reason)
			degraded = degraded || reason == backstopUSDPriceReadFailed
			continue
		}
		b.TokensUSD, b.PriceStale = strRef(usd.FloatString(2)), stale
		prices.add(stale)
		if stale {
			vals[len(vals)-1] = nil
			st.Excluded = append(st.Excluded, LendingStatsExclusion{Kind: "backstop", Asset: strRef(b.BackstopToken), Reason: exclusionPriceStale})
		}
	}
	sum, lower := reservesUSDSum(vals)
	st.BackstopUSDLowerBound = sum != nil && (lower || st.BackstopLowerBound)
	if sum != nil {
		st.BackstopTotalUSD = strRef(usdCents(sum, st.BackstopUSDLowerBound))
	}
	return degraded
}
