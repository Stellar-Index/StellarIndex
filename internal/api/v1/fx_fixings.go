package v1

import (
	"context"
	"errors"
	"log/slog"
	"math/big"
	"sync"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/domain"
	"github.com/Stellar-Index/StellarIndex/internal/obs"
	"github.com/Stellar-Index/StellarIndex/internal/storage/timescale"
)

// FXFixingReader binds a closed bucket's FX leg to the vendor's fx_fixings series (ADR-0018); *timescale.Store satisfies it.
type FXFixingReader interface {
	FXFixingAtOrBefore(ctx context.Context, tickers []string, e time.Time, maxAge time.Duration) (map[string]timescale.FXFixingBinding, error)
	LoadFXFixingWindow(ctx context.Context, horizon time.Duration, ingestedAfter time.Time) ([]timescale.FXFixing, time.Time, error)
}

// errFXLegMissing is a lookback miss: no fixing binds the ticker at E.
var errFXLegMissing = errors.New("fx fixing: no rate binds at the bucket end")

// fxFixingStaleAfter is how far a bound hourly bar may trail E − lag before
// the derived price reports stale outside the weekend market close.
const fxFixingStaleAfter = 4 * time.Hour

// fxFixingCache holds the recent fixings window in memory so a closed cross costs no round trip. It answers E only when the
// answer equals the store's at the last load L; anything else reads the store.
type fxFixingCache struct {
	reader FXFixingReader
	logger *slog.Logger
	maxAge time.Duration
	// policy is the reader's policy the held rows were loaded under; excluded rows never reach the cache because the window
	// load filters them. policyOf reads the reader's current one: when it changes (forex.switch_at) the held rows are dropped.
	policy   timescale.FXReadPolicy
	policyOf func() timescale.FXReadPolicy
	// sourcePolicies labels the daily primary's legs ([fxFixingCache.legPolicies]).
	sourcePolicies       []domain.FXSourcePolicy
	sourcePoliciesLoaded bool

	mu       sync.Mutex
	rows     map[string][]timescale.FXFixing
	loadedAt time.Time // L: the last load's statement_timestamp
	floor    time.Time // every row with bar_end ≥ floor is held
	flight   chan struct{}
}

func newFXFixingCache(reader FXFixingReader, logger *slog.Logger, maxAge time.Duration) *fxFixingCache {
	if reader == nil {
		return nil
	}
	c := &fxFixingCache{reader: reader, logger: logger, maxAge: maxAge}
	if p, ok := reader.(interface{ FXReadPolicy() timescale.FXReadPolicy }); ok {
		c.policyOf = p.FXReadPolicy
		c.policy = p.FXReadPolicy()
	}
	return c
}

// currentPolicy is the reader's policy now; a request reads it once and binds and labels every leg under it.
func (c *fxFixingCache) currentPolicy() timescale.FXReadPolicy {
	if c.policyOf == nil {
		return timescale.FXReadPolicy{}
	}
	return c.policyOf()
}

// followPolicyLocked drops every held row when p differs from the policy they were loaded under, so no row the new policy
// excludes is answered from memory. A request still holding the policy from before a switch reads the store instead.
func (c *fxFixingCache) followPolicyLocked(p timescale.FXReadPolicy) bool {
	if c.policyOf != nil {
		if cur := c.policyOf(); !cur.Equal(c.policy) {
			c.policy, c.rows, c.loadedAt, c.floor = cur, nil, time.Time{}, time.Time{}
		}
	}
	return p.Equal(c.policy)
}

// policyBinder is the store's binding under a caller's policy; *timescale.Store satisfies it.
type policyBinder interface {
	FXFixingAtOrBeforeUnder(ctx context.Context, p timescale.FXReadPolicy, tickers []string, e time.Time, maxAge time.Duration) (map[string]timescale.FXFixingBinding, error)
}

// lookback is the oldest effective time any binding may have: the longer of the two grain limits.
func (c *fxFixingCache) lookback() time.Duration {
	return max(c.maxAge, c.policy.MaxAgeFor(timescale.FXGrainDay, c.maxAge))
}

func (c *fxFixingCache) horizon() time.Duration {
	return c.lookback() + timescale.FXFixingLag + 24*time.Hour
}

// bind returns every ticker's binding at bucket end e, or errFXLegMissing
// when any one has none.
func (c *fxFixingCache) bind(ctx context.Context, p timescale.FXReadPolicy, tickers []string, e time.Time) (map[string]timescale.FXFixingBinding, error) {
	if out, ok := c.fromMemory(p, tickers, e); ok { //nolint:contextcheck // the refresh it may start must outlive this request
		return out, nil
	}
	var out map[string]timescale.FXFixingBinding
	var err error
	if pb, ok := c.reader.(policyBinder); ok {
		out, err = pb.FXFixingAtOrBeforeUnder(ctx, p, tickers, e, c.maxAge)
	} else {
		out, err = c.reader.FXFixingAtOrBefore(ctx, tickers, e, c.maxAge)
	}
	if err != nil {
		return nil, err
	}
	for _, t := range tickers {
		if _, ok := out[t]; !ok {
			return nil, errFXLegMissing
		}
	}
	return out, nil
}

// fromMemory answers only when E <= L and E's whole lookback lies above the held floor; a ticker with no held row reads the
// store (it owns the daily arm and the era-gap decision).
func (c *fxFixingCache) fromMemory(p timescale.FXReadPolicy, tickers []string, e time.Time) (map[string]timescale.FXFixingBinding, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.followPolicyLocked(p) {
		return nil, false
	}
	if c.loadedAt.IsZero() || e.After(c.loadedAt) {
		c.refreshLocked()
		return nil, false
	}
	cutoff := e.Add(-timescale.FXFixingLag)
	if cutoff.Add(-c.lookback()).Before(c.floor) {
		return nil, false
	}
	out := make(map[string]timescale.FXFixingBinding, len(tickers))
	for _, t := range tickers {
		f, ok := c.policy.SelectFXFixing(c.rows[t], cutoff, c.maxAge)
		if !ok {
			return nil, false
		}
		out[t] = timescale.FXFixingBinding{FXFixing: f, Resolution: fxResolutionOf(f.Grain)}
	}
	return out, true
}

// fxTipRefreshEvery is how old the last load may be before a tip read starts a delta load: the tip's daily leg trails a row
// committed since by at most this plus the load.
const fxTipRefreshEvery = 30 * time.Second

// fxTipMemoryMaxAge bounds how old a load the tip answers from; past it (loads failing) the tip reads the store.
const fxTipMemoryMaxAge = 5 * time.Minute

// tipBind binds the tip's legs from memory: each ticker's newest row in force at min(now, L − FXFixingIngestSlack), the last
// instant every row the load at L could be missing (committed after L, stamped at most the slack earlier) is excluded from;
// the next load brings those in. With the whole lookback held, a ticker with no row has none in the store either, so it is
// errFXLegMissing. The store is read only before the first load, when the policy moved since it, or when the last load is
// older than [fxTipMemoryMaxAge].
func (c *fxFixingCache) tipBind(ctx context.Context, p timescale.FXReadPolicy, tickers []string, now time.Time) (map[string]timescale.FXFixingBinding, error) {
	c.mu.Lock()
	if c.followPolicyLocked(p) && !c.loadedAt.IsZero() {
		if now.Sub(c.loadedAt) > fxTipRefreshEvery {
			c.refreshLocked() //nolint:contextcheck // the refresh must outlive this request
		}
		cutoff := now
		if seen := c.loadedAt.Add(-timescale.FXFixingIngestSlack); seen.Before(cutoff) {
			cutoff = seen
		}
		if now.Sub(c.loadedAt) <= fxTipMemoryMaxAge && !cutoff.Add(-c.lookback()).Before(c.floor) {
			out := make(map[string]timescale.FXFixingBinding, len(tickers))
			for _, t := range tickers {
				f, ok := c.policy.SelectFXFixing(c.rows[t], cutoff, c.maxAge)
				if !ok {
					c.mu.Unlock()
					return nil, errFXLegMissing
				}
				out[t] = timescale.FXFixingBinding{FXFixing: f, Resolution: fxResolutionOf(f.Grain)}
			}
			c.mu.Unlock()
			return out, nil
		}
	}
	c.mu.Unlock()
	return c.bind(ctx, p, tickers, now.Add(timescale.FXFixingLag))
}

// refreshLocked starts one detached delta load unless one is in flight.
func (c *fxFixingCache) refreshLocked() {
	if c.flight != nil {
		return
	}
	done := make(chan struct{})
	c.flight = done
	var after time.Time
	if !c.loadedAt.IsZero() {
		after = c.loadedAt.Add(-timescale.FXFixingIngestSlack)
	}
	type load struct {
		rows []timescale.FXFixing
		at   time.Time
	}
	policy, horizon := c.policy, c.horizon()
	upstream := func(ctx context.Context) (load, error) {
		rows, at, err := c.reader.LoadFXFixingWindow(ctx, horizon, after)
		return load{rows: rows, at: at}, err
	}
	settle := func(l load, err error) {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.flight = nil
		if !policy.Equal(c.policy) {
			return // loaded under the policy before a switch
		}
		if err != nil {
			if !c.loadedAt.IsZero() {
				obs.APICacheOpsTotal.WithLabelValues("fx_fixings", "load", "refresh_error").Inc()
			}
			c.logger.Warn("fx fixings cache load failed", "err", err)
			return
		}
		c.mergeLocked(l.rows, l.at)
	}
	go runDetachedFill(c.logger, "api-fx-fixings-refresh", cacheFillBudget, done, upstream, settle)
}

func (c *fxFixingCache) mergeLocked(rows []timescale.FXFixing, at time.Time) {
	if c.rows == nil {
		c.rows = make(map[string][]timescale.FXFixing)
	}
	floor := at.Add(-c.horizon())
	for _, f := range rows {
		held := c.rows[f.Ticker]
		dup := false
		for _, h := range held {
			if h.Grain == f.Grain && h.BarStart.Equal(f.BarStart) && h.Generation == f.Generation {
				dup = true
				break
			}
		}
		if !dup {
			c.rows[f.Ticker] = append(held, f)
		}
	}
	for t, held := range c.rows {
		kept := held[:0]
		for _, h := range held {
			if !h.Effective().Before(floor) {
				kept = append(kept, h)
			}
		}
		c.rows[t] = kept
	}
	c.loadedAt, c.floor = at, floor
}

func fxResolutionOf(grain string) string {
	if grain == timescale.FXGrainDay {
		return timescale.FXResolutionDaily
	}
	return timescale.FXResolutionHourly
}

// bindFXFixings binds tickers at closed bucket end e. Absent a reader the
// closed surfaces have no FX leg: they never fall back to the live snapshot. A fixing an exclusion covers fails the bind
// with its withheld error. Under the daily primary every leg carries its policy basis, and a leg no policy row labels is a miss.
func (s *Server) bindFXFixings(ctx context.Context, tickers []string, e time.Time) (map[string]fxLeg, error) {
	if s.fxFixings == nil {
		return nil, errFXLegMissing
	}
	return s.bindFXFixingsUnder(ctx, s.fxFixings.currentPolicy(), tickers, e)
}

// bindFXFixingsUnder is [Server.bindFXFixings] under p, the policy the request read once.
func (s *Server) bindFXFixingsUnder(ctx context.Context, p timescale.FXReadPolicy, tickers []string, e time.Time) (map[string]fxLeg, error) {
	bound, err := s.fxFixings.bind(ctx, p, tickers, e)
	if err != nil {
		return nil, err
	}
	return s.labelFXLegs(ctx, p, tickers, bound)
}

// labelFXLegs checks each bound row against the source exclusions and, under the daily primary, labels it with its basis.
func (s *Server) labelFXLegs(ctx context.Context, p timescale.FXReadPolicy, tickers []string, bound map[string]timescale.FXFixingBinding) (map[string]fxLeg, error) {
	daily, policies, err := s.fxFixings.legPolicies(ctx, p)
	if err != nil {
		return nil, err
	}
	out := make(map[string]fxLeg, len(bound))
	for _, t := range tickers {
		b, ok := bound[t]
		if !ok {
			continue
		}
		if err := s.fixingWithheld(ctx, t, b); err != nil {
			return nil, err
		}
		leg := fxLeg{FXFixingBinding: b}
		if daily {
			basis, ok := policyBasis(policies, t, b)
			if !ok {
				return nil, errFXLegMissing
			}
			leg.basis = &basis
		}
		out[t] = leg
	}
	return out, nil
}

// fixingRate parses a bound fixing's NUMERIC text exactly.
func fixingRate(b timescale.FXFixingBinding) (*big.Rat, bool) {
	r, ok := new(big.Rat).SetString(b.RateUSD)
	if !ok || r.Sign() <= 0 {
		return nil, false
	}
	return r, true
}

// fxFixingStale reports whether an hourly fixing bound at e trails e - lag by more than fxFixingStaleAfter outside the weekend
// close [Fri 22:00Z, Mon 02:00Z); a pure function of e, so every region agrees. A daily fixing is judged by [fxDailyStale].
func fxFixingStale(e time.Time, b timescale.FXFixingBinding) bool {
	if b.Resolution != timescale.FXResolutionHourly {
		return false
	}
	cutoff := e.Add(-timescale.FXFixingLag).UTC()
	if cutoff.Sub(b.BarEnd) <= fxFixingStaleAfter {
		return false
	}
	return !fxWeekendClose(cutoff)
}

func fxWeekendClose(t time.Time) bool {
	switch t.Weekday() {
	case time.Saturday, time.Sunday:
		return true
	case time.Friday:
		return t.Hour() >= 22
	case time.Monday:
		return t.Hour() < 2
	case time.Tuesday, time.Wednesday, time.Thursday:
		return false
	}
	return false
}
