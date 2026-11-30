package v1

import (
	"cmp"
	"context"
	"errors"
	"math/big"
	"strconv"
	"sync"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/cometlp"
	"github.com/Stellar-Index/StellarIndex/internal/obs"
	"github.com/Stellar-Index/StellarIndex/internal/storage/clickhouse"
)

// cometPoolStateReader is the lake read of a curated Comet pool's state at an hour's close.
type cometPoolStateReader interface {
	CometPoolStateAt(ctx context.Context, pool string, hour time.Time) (clickhouse.CometPoolHour, error)
}

var _ cometPoolStateReader = (*clickhouse.ExplorerReader)(nil)

// Reasons an LP value is null, beside cometlp's and the quote price's.
const (
	lpReasonNoReader   = "lp_history_reader_unavailable"
	lpReasonNotDerived = "lp_history_not_derived" // lending_state_hourly has no watermark yet
	lpReasonNotWalked  = "lp_history_not_walked"  // the pool's keys were never walked on this host
	lpReasonNotCovered = "lp_history_not_covered" // the hour is past the lending state watermark
	lpReasonNoState    = "lp_state_unavailable"   // no state at the hour: an entry was not recorded or was removed
	lpReasonReadFailed = "lp_history_read_failed"
	lpReasonTimedOut   = "lp_history_timed_out"
	// lpReasonFloorAtMarket: the floor's quote price is a market price (XLM), so the floor is one at that price.
	lpReasonFloorAtMarket = "floor_at_quote_market_price"
	// lpReasonQuoteLegOnly names what a total that sums an LP floor leaves out: the pool's other leg.
	lpReasonQuoteLegOnly = "floor_counts_quote_leg_only"
)

const (
	// lendingLPStateTTL: a closed hour's state does not change, and the key names the hour.
	lendingLPStateTTL        = 10 * time.Minute
	lendingLPStateMaxEntries = 32
	lpDisplayDecimals        = 7
)

// lendingLPReadBudget bounds how long a request waits for one pool's state; past it only the LP value degrades.
var lendingLPReadBudget = 3 * time.Second

// oneWholeToken is 10^7 base units of a 7-decimal token.
var oneWholeToken = big.NewInt(10_000_000)

// LendingBackstopLPValue values Comet LP shares from the pool's own stored balances and supply at one hour's close
// (docs/protocols/blend.md "Backstop LP value"). USD amounts and quote amounts are 7-dp decimal strings, rounded down.
type LendingBackstopLPValue struct {
	Pool        string    `json:"pool"`
	Hour        *WireTime `json:"hour"`
	StateLedger *uint32   `json:"state_ledger"`
	QuoteToken  string    `json:"quote_token"`
	// FloorQuote and ImpliedQuote are in the quote token, free of any price.
	FloorQuote   *string `json:"floor_quote"`
	ImpliedQuote *string `json:"implied_quote"`
	Floor        *string `json:"floor"`
	Implied      *string `json:"implied"`
	Marked       *string `json:"marked"`
	// Method, LowerBound and Reason describe the headline, the floor, which is the tier's tokens_usd truncated to cents.
	Method        *string `json:"method"`
	LowerBound    bool    `json:"lower_bound"`
	Reason        *string `json:"reason"`
	FloorReason   *string `json:"floor_reason"`
	ImpliedReason *string `json:"implied_reason"`
	MarkedReason  *string `json:"marked_reason"`
	// QuotePriceUSD prices the floor and implied values; a lower bound of the market price for a dollar stablecoin.
	QuotePriceUSD        *string `json:"quote_price_usd"`
	QuotePriceLowerBound bool    `json:"quote_price_lower_bound"`
	PoolQuoteBalance     *string `json:"pool_quote_balance"`
	PoolTotalShares      *string `json:"pool_total_shares"`
	PoolDepleted         bool    `json:"pool_depleted"`
}

// lpStateRead is one pool's state at an hour's close, or why there is none.
type lpStateRead struct {
	hour     time.Time
	state    *cometlp.PoolState
	ledger   uint32
	reason   string
	degraded bool   // the read failed
	lastGood string // why the state is a last-good copy ([lastGoodCause]), "" when it is not
}

// lpQuotePrice is the quote token's market price, or why there is none.
type lpQuotePrice struct {
	price    *big.Rat
	display  string // the price as served
	stale    bool
	reason   string
	degraded bool
}

var lendingLPStateCaches sync.Map

func (s *Server) lpStateCache() *swrCache[lpStateRead] {
	return perServer(&lendingLPStateCaches, s, func() *swrCache[lpStateRead] {
		return newSWRCache[lpStateRead](s.logger, "lending_backstop_lp_state", "api-lending-backstop-lp-state-fill", lendingLPStateTTL, lendingLPStateMaxEntries).
			withTTLOf(func(r lpStateRead) time.Duration {
				if r.degraded {
					return lendingYieldRetryTTL
				}
				return lendingLPStateTTL
			})
	})
}

// lpStateDegraded carries a degraded refresh out of the fill as an error, so the cache keeps the last good state over it.
type lpStateDegraded struct{ rd lpStateRead }

func (e lpStateDegraded) Error() string {
	return "lending backstop: comet pool state read " + e.rd.reason
}

// lpValuer values LP shares for one request: one coverage read, and one state and quote price read per pool.
type lpValuer struct {
	s      *Server
	ctx    context.Context
	read   bool
	hour   time.Time
	behind bool   // the history ends more than lendingYieldHistoryLag before now
	reason string // every value's reason when the evaluation hour is unknown
	states map[string]lpStateRead
	quotes map[string]lpQuotePrice
	// flags.Degraded is a failed read; lastGood the highest cause of a state served as a last-good copy.
	flags    Flags
	lastGood string
}

// degraded reports whether the values read degrade the response: a failed read or a last-good state.
func (v *lpValuer) degraded() bool { return v.flags.Degraded || v.lastGood != "" }

func (s *Server) newLPValuer(ctx context.Context) *lpValuer {
	return &lpValuer{s: s, ctx: ctx, states: map[string]lpStateRead{}, quotes: map[string]lpQuotePrice{}}
}

// value values shares of the LP token lp at the newest hour the lending state history has closed; ok is false when lp is
// not a curated Comet pool. usd is the headline, nil when it cannot be valued.
func (v *lpValuer) value(lp string, shares *big.Int) (lpv *LendingBackstopLPValue, usd *big.Rat, ok bool) {
	quote, stable, ok := cometlp.QuoteToken(lp)
	if !ok {
		return nil, nil, false
	}
	rd := v.state(lp)
	qp, seen := v.quotes[quote]
	if !seen && rd.state != nil {
		qp = v.s.lpQuotePrice(v.ctx, quote)
		v.quotes[quote] = qp
		v.flags.Degraded = v.flags.Degraded || qp.degraded
	}
	view, headline := lpValueView(lp, rd, shares, qp, lpPrices(qp, stable))
	// The tier's tokens are current while the pool state is the history's newest closed hour.
	v.flags.Stale = v.flags.Stale || (headline != nil && (qp.stale || v.behind))
	return &view, headline, true
}

func (v *lpValuer) state(lp string) lpStateRead {
	if !v.read {
		v.read = true
		cov, base := v.s.yieldCoverage(v.ctx, &v.flags)
		v.reason = map[string]string{
			"": "", yieldReasonNoReader: lpReasonNoReader, yieldReasonNotDerived: lpReasonNotDerived,
			yieldReasonTimedOut: lpReasonTimedOut, yieldReasonReadFailed: lpReasonReadFailed,
		}[base.statesReason]
		v.hour = cov.ThroughTime.UTC().Truncate(time.Hour).Add(-time.Hour)
		v.behind = cov.ThroughTime.Before(time.Now().Add(-lendingYieldHistoryLag))
	}
	if v.reason != "" {
		return lpStateRead{reason: v.reason}
	}
	if rd, ok := v.states[lp]; ok {
		return rd
	}
	rd := v.s.readLPState(v.ctx, lp, v.hour)
	v.states[lp] = rd
	v.flags.Degraded = v.flags.Degraded || rd.degraded
	v.lastGood = obs.HighestDegradedReason(v.lastGood, rd.lastGood)
	return rd
}

// lpPrices are the prices Valuate takes. Other stays nil: the BLND and BLNT VWAPs include the comet source's trades of these
// very pools (internal/sources/external/registry.go "comet", IncludeInVWAP), so a divergence check against them would pass by
// construction, and no price excluding them exists.
func lpPrices(qp lpQuotePrice, dollarStable bool) cometlp.Prices {
	pr := cometlp.Prices{Quote: qp.price}
	if dollarStable && qp.price != nil {
		pr.QuoteLowerBound = cometlp.StableLowerBound(qp.price)
	}
	return pr
}

// readLPState reads pool's state at hour's close through the per-(pool, hour) cache, waiting at most lendingLPReadBudget; the
// fill runs detached to the cache's fill budget, so the next request reads what a slow lake returned.
func (s *Server) readLPState(ctx context.Context, pool string, hour time.Time) lpStateRead {
	rd, ok := s.Explorer.(cometPoolStateReader)
	if !ok {
		return lpStateRead{reason: lpReasonNoReader}
	}
	bctx, cancel := context.WithTimeout(ctx, lendingLPReadBudget)
	defer cancel()
	key := pool + "|" + strconv.FormatInt(hour.Unix(), 10)
	cache := s.lpStateCache()
	r, _, stale, err := cache.get(bctx, "backstop_lp_state", key, func(fctx context.Context) (lpStateRead, error) {
		h, err := rd.CometPoolStateAt(fctx, pool, hour)
		out := s.lpStateFromRead(fctx, pool, hour, h, err)
		// A failed refresh keeps the last good state; a failed cold read is cached for the short retry TTL, so a failing
		// lake is not re-read by every request.
		if out.degraded && cache.filled(key) {
			return out, lpStateDegraded{out}
		}
		return out, nil
	})
	var failed lpStateDegraded
	switch {
	case errors.As(err, &failed):
		return failed.rd
	case err != nil:
		return lpStateRead{hour: hour, reason: lpReasonTimedOut, degraded: true}
	}
	// A last-good state after a failed refresh is still the closed hour's state; the response says its refresh failed.
	if stale {
		r.lastGood = cmp.Or(cache.lastGood(key, cacheFillBudget), obs.DegradedOther)
	}
	return r
}

// lpStateFromRead maps the reader's answer: a refusal is a named reason, never a zero state.
func (s *Server) lpStateFromRead(ctx context.Context, pool string, hour time.Time, h clickhouse.CometPoolHour, err error) lpStateRead {
	out := lpStateRead{hour: hour}
	switch {
	case errors.Is(err, clickhouse.ErrCometPoolNotWalked):
		out.reason = lpReasonNotWalked
	case errors.Is(err, clickhouse.ErrCometHoursNotCovered):
		out.reason = lpReasonNotCovered
	case errors.Is(err, clickhouse.ErrLendingHistoryNotReady):
		out.reason = lpReasonNotDerived
	case errors.Is(err, cometlp.ErrLPStateInvalid), errors.Is(err, cometlp.ErrMalformedStorage),
		errors.Is(err, cometlp.ErrUnauditedWASM), errors.Is(err, cometlp.ErrNotGatedPool):
		s.logger.Error("lending backstop: comet pool state refused", "pool", pool, "hour", hour, "err", err)
		out.reason = cometlp.ReasonLPStateInvalid
	case ctx.Err() != nil:
		out.reason, out.degraded = lpReasonTimedOut, true
	case err != nil:
		s.logger.Warn("lending backstop: comet pool state read failed", "pool", pool, "err", err)
		out.reason, out.degraded = lpReasonReadFailed, true
	case h.State == nil:
		out.reason = lpReasonNoState
	default:
		out.state, out.ledger = h.State, h.Ledger
	}
	return out
}

// lpQuotePrice prices a quote token as a reserve is priced; the cometlp formulas take 7-decimal amounts only.
func (s *Server) lpQuotePrice(ctx context.Context, token string) lpQuotePrice {
	rp := s.reservePriceUSD(ctx, token)
	switch {
	case rp.unread:
		return lpQuotePrice{reason: backstopUSDPriceReadFailed, degraded: true}
	case rp.withheld:
		return lpQuotePrice{reason: backstopUSDWithheld}
	case rp.price == "":
		return lpQuotePrice{reason: backstopUSDUnpriced}
	case rp.scale != defaultTokenDecimals:
		obs.NonstandardDecimalsLockstepMismatchTotal.WithLabelValues("lending_backstop", "").Inc()
		return lpQuotePrice{reason: backstopUSDScaleMismatch}
	}
	p, ok := new(big.Rat).SetString(rp.price)
	if !ok || p.Sign() <= 0 {
		return lpQuotePrice{reason: backstopUSDUnpriced}
	}
	return lpQuotePrice{price: p, display: rp.price, stale: rp.stale}
}

// lpValueView values shares of pool at rd's state. The quote amounts are served whenever the state is valid; the USD values
// need the quote price. headline is nil when the view's headline has no amount.
func lpValueView(pool string, rd lpStateRead, shares *big.Int, qp lpQuotePrice, pr cometlp.Prices) (LendingBackstopLPValue, *big.Rat) {
	quote, _, _ := cometlp.QuoteToken(pool)
	v := LendingBackstopLPValue{Pool: pool, QuoteToken: quote}
	if !rd.hour.IsZero() {
		h := WireTime(rd.hour)
		v.Hour = &h
	}
	if rd.state == nil {
		v.Reason = strRef(rd.reason)
		return v, nil
	}
	st := *rd.state
	v.StateLedger = &rd.ledger
	fq, ferr := cometlp.Floor(st, quote, shares)
	iq, ierr := cometlp.Implied(st, quote, shares)
	if ferr != nil || ierr != nil {
		v.Reason = strRef(cometlp.ReasonLPStateInvalid)
		return v, nil
	}
	lpPoolFacts(&v, st, quote) // only of a state the formulas accept: two 7-decimal legs, weights summing to 1e7
	v.FloorQuote = lpAmount(fq.Amount)
	if !st.Instance.Freeze {
		v.ImpliedQuote = lpAmount(iq.Amount)
	}
	if qp.price == nil {
		v.Reason = strRef(qp.reason)
		return v, nil
	}
	val, err := cometlp.Valuate(st, quote, shares, pr)
	if err != nil {
		v.Reason = strRef(cometlp.ReasonLPStateInvalid)
		return v, nil
	}
	v.QuotePriceUSD, v.QuotePriceLowerBound = strRef(qp.display), pr.QuoteLowerBound != nil
	if p := pr.QuoteLowerBound; p != nil && p.Cmp(pr.Quote) != 0 {
		v.QuotePriceUSD = strRef(p.RatString())
	}
	v.Floor, v.FloorReason = lpAmount(val.Floor.Amount), nonEmptyPtr(val.Floor.Reason)
	v.Implied, v.ImpliedReason = lpAmount(val.Implied.Amount), nonEmptyPtr(val.Implied.Reason)
	v.Marked, v.MarkedReason = lpAmount(val.Marked.Amount), nonEmptyPtr(val.Marked.Reason)
	if v.ImpliedReason == nil && v.Implied != nil {
		v.ImpliedReason = nonEmptyPtr(val.Marked.Reason) // implied is never checked against an independent price
	}
	// The headline is the floor, never implied: one hour-close sample is movable by a swap and implied scales that by 1/w_q.
	// It is a lower bound only when its quote price is.
	v.Method, v.LowerBound, v.Reason = strRef(string(cometlp.MethodFloor)), v.QuotePriceLowerBound, v.FloorReason
	if v.Reason == nil && !v.LowerBound {
		v.Reason = strRef(lpReasonFloorAtMarket)
	}
	return v, lpTruncCents(val.Floor.Amount)
}

// lpTruncCents is a 1e-7 amount as a Rat truncated toward zero to 2 dp, as tokens_usd serves it.
func lpTruncCents(a *big.Int) *big.Rat {
	cents := new(big.Int).Quo(a, big.NewInt(100_000))
	return new(big.Rat).SetFrac(cents, big.NewInt(100))
}

// lpPoolFacts sets the pool's quote balance and LP supply, and pool_depleted: a positive LP supply against less than one whole
// quote token. It states the pool's balances, not why they are so.
func lpPoolFacts(v *LendingBackstopLPValue, st cometlp.PoolState, quote string) {
	for _, r := range st.Records {
		if r.Token == quote && r.Balance != nil {
			v.PoolQuoteBalance = lpAmount(r.Balance)
			v.PoolDepleted = st.TotalShares != nil && st.TotalShares.Sign() > 0 && r.Balance.Cmp(oneWholeToken) < 0
		}
	}
	if st.TotalShares != nil {
		v.PoolTotalShares = lpAmount(st.TotalShares)
	}
}

// lpAmount renders base units of a 7-decimal amount exactly; nil stays nil.
func lpAmount(a *big.Int) *string {
	switch {
	case a == nil:
		return nil
	case a.Sign() == 0:
		return strRef("0")
	}
	return strRef(new(big.Rat).SetFrac(a, oneWholeToken).FloatString(lpDisplayDecimals))
}
