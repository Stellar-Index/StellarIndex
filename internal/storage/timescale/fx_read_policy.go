package timescale

import (
	"maps"
	"slices"
	"strings"
	"time"
)

// FXReadPolicy is how every fiat read path (fixing binding, the daily arm, fx_quotes snaps, history) treats FX rows. The zero
// value is the hourly-vendor rule, unchanged: no source is filtered and a daily binding ages out with the caller's maxAge.
type FXReadPolicy struct {
	// Excluded sources are never bound or served; an fx_quotes row with no source counts as [fxQuotesSourceLabel].
	Excluded []string
	// DailyMaxAge bounds a grain-'1d' binding's age; 0 = the caller's maxAge. Daily reference rates skip TARGET holidays, so
	// Easter and Christmas leave gaps longer than the hourly weekend carry.
	DailyMaxAge time.Duration
}

// FXDailyMaxAge is the daily-row limit under the daily primary: Easter's Thursday fix to Tuesday's, plus the fixing lag.
const FXDailyMaxAge = 124 * time.Hour

// FXMaxSettle is the longest a daily row's binds_at may trail its bar_end (fx_source_policy.settle_hours ≤ 72); the bar_start
// bounds widen by it so a settled row is still in range. Rows without binds_at sit well inside the wider bound, so the hourly
// vendor's bindings are unchanged.
const FXMaxSettle = 72 * time.Hour

// FXReadPolicyFor is the read rule a forex primary implies: the hourly vendor ("massive" or unset) keeps the zero policy; any
// other primary excludes the hourly vendor's rows and gives daily bindings [FXDailyMaxAge].
func FXReadPolicyFor(primary string) FXReadPolicy {
	if primary == "" || primary == fxQuotesSourceLabel {
		return FXReadPolicy{}
	}
	return FXReadPolicy{Excluded: []string{fxQuotesSourceLabel}, DailyMaxAge: FXDailyMaxAge}
}

// UseForexPrimary installs the FX read policy of the configured forex.primary from switchAt on (at once when zero); before it
// every fiat read keeps the hourly-vendor rule, so every host flips at the same instant whenever it restarted. Every process
// that prices fiat calls it at startup.
func (s *Store) UseForexPrimary(primary string, switchAt time.Time) {
	s.fxRead, s.fxSwitchAt = FXReadPolicyFor(primary), switchAt.UTC()
}

// SetFXReadPolicy installs p for every fiat read from now on; call once at startup.
func (s *Store) SetFXReadPolicy(p FXReadPolicy) { s.fxRead, s.fxSwitchAt = p, time.Time{} }

// SetFXClock pins the clock [Store.FXReadPolicy] compares with the switch instant; nil is time.Now.
func (s *Store) SetFXClock(now func() time.Time) { s.fxClock = now }

// FXReadPolicy returns the policy in force now.
func (s *Store) FXReadPolicy() FXReadPolicy {
	now := time.Now()
	if s.fxClock != nil {
		now = s.fxClock()
	}
	return fxReadPolicyAt(s.fxRead, s.fxSwitchAt, now)
}

// fxReadPolicyAt is p from switchAt on and the hourly-vendor rule before it.
func fxReadPolicyAt(p FXReadPolicy, switchAt, now time.Time) FXReadPolicy {
	if now.Before(switchAt) {
		return FXReadPolicy{}
	}
	return p
}

// Equal reports whether p and q read every FX row alike.
func (p FXReadPolicy) Equal(q FXReadPolicy) bool {
	return p.DailyMaxAge == q.DailyMaxAge && slices.Equal(p.Excluded, q.Excluded)
}

// Active reports whether p departs from the hourly-vendor rule at all.
func (p FXReadPolicy) Active() bool { return len(p.Excluded) > 0 || p.DailyMaxAge > 0 }

// MaxAgeFor is the age limit of a binding of grain under p, given the caller's maxAge.
func (p FXReadPolicy) MaxAgeFor(grain string, maxAge time.Duration) time.Duration {
	if grain == FXGrainDay && p.DailyMaxAge > 0 {
		return p.DailyMaxAge
	}
	return maxAge
}

// dailyAge is the '1d' limit bound into SQL.
func (p FXReadPolicy) dailyAge(maxAge time.Duration) time.Duration {
	return p.MaxAgeFor(FXGrainDay, maxAge)
}

// excluded is the SQL array of excluded sources; never nil, so `<> ALL` reads an empty array as "none excluded".
func (p FXReadPolicy) excluded() []string {
	if p.Excluded == nil {
		return []string{}
	}
	return p.Excluded
}

// dailyPartsExcluded is the SQL array fx_fixings reads match "+"-split labels against (string_to_array(source, '+') <@ it):
// under the hourly rule the daily primary's parts, so every [FXDailySource] row is excluded; empty under the daily rule. Rows
// staged before forex.switch_at, or left behind by a rollback, never bind under the hourly rule; before the switch no such row
// could bind anyway, so its answers are unchanged. The SQL skips an empty source, which splits to '{}' and would match any
// array, so it binds under both rules as it does in [FXReadPolicy.fixingExcluded].
func (p FXReadPolicy) dailyPartsExcluded() []string {
	if p.Active() {
		return []string{}
	}
	return slices.Sorted(maps.Keys(fxDailySources))
}

// fixingExcluded reports whether an fx_fixings row from source never binds under p.
func (p FXReadPolicy) fixingExcluded(source string) bool {
	return slices.Contains(p.excluded(), source) || (!p.Active() && FXDailySource(source))
}

// quotesExcluded is [FXReadPolicy.excluded] for fx_quotes, matched against the source with NULL read as the empty string: an
// unattributed row is excluded with the label it reads as.
func (p FXReadPolicy) quotesExcluded() []string {
	out := p.excluded()
	if p.IsExcluded("") {
		out = append(append([]string{}, out...), "")
	}
	return out
}

// IsExcluded reports whether source is excluded, reading an empty source as [fxQuotesSourceLabel].
func (p FXReadPolicy) IsExcluded(source string) bool {
	if source == "" {
		source = fxQuotesSourceLabel
	}
	for _, b := range p.Excluded {
		if b == source {
			return true
		}
	}
	return false
}

// fxFeedSource reports whether source is one the forex worker writes to fx_fixings and fx_quotes: the hourly vendor's label or a
// reference-rate FX source (ECB, the daily primary, pegs, alone or joined to an anchor's source as "<anchor>+fx-peg"). A
// trade-feed FX source such as exchangeratesapi is not.
func fxFeedSource(source string) bool {
	_, ok := fxFeedSources[strings.TrimSuffix(source, "+fx-peg")]
	return ok
}

var fxFeedSources = map[string]struct{}{
	fxQuotesSourceLabel: {}, "ecb": {}, "frankfurter": {}, "frankfurter-historical": {}, "fx-peg": {},
}

// fxDailySources are the daily primary's labels: its live rows, its history re-derive, and pegs.
var fxDailySources = map[string]struct{}{"frankfurter": {}, "frankfurter-historical": {}, "fx-peg": {}}

// FXDailySource reports whether every provider of a "+"-joined source label is one of the daily primary's, so the row it names
// is daily and ages by [FXDailyMaxAge].
func FXDailySource(source string) bool {
	for _, p := range strings.Split(source, "+") {
		if _, ok := fxDailySources[p]; !ok {
			return false
		}
	}
	return source != ""
}

// SelectFXFixing is fxFixingAtOrBeforeSelect over held rows of one ticker: greatest effective time in (cutoff - its grain's max
// age, cutoff], then grain '1h' over '1d', then highest generation; an excluded source never binds.
func (p FXReadPolicy) SelectFXFixing(rows []FXFixing, cutoff time.Time, maxAge time.Duration) (FXFixing, bool) {
	var best FXFixing
	found := false
	for _, r := range rows {
		eff := r.Effective()
		if eff.After(cutoff) || !eff.After(cutoff.Add(-p.MaxAgeFor(r.Grain, maxAge))) || p.fixingExcluded(r.Source) {
			continue
		}
		if !found || fixingOutranks(r, best) {
			best, found = r, true
		}
	}
	return best, found
}

func fixingOutranks(a, b FXFixing) bool {
	if ea, eb := a.Effective(), b.Effective(); !ea.Equal(eb) {
		return ea.After(eb)
	}
	if a.Grain != b.Grain {
		return a.Grain > b.Grain
	}
	if a.Generation != b.Generation {
		return a.Generation > b.Generation
	}
	// A peg binding from its own day can tie the previous day's row binding at that day's end; the newer day wins.
	return a.BarStart.After(b.BarStart)
}

// Effective is the instant the fixing may first bind: binds_at, or bar_end when it has none.
func (f FXFixing) Effective() time.Time {
	if !f.BindsAt.IsZero() {
		return f.BindsAt
	}
	return f.BarEnd
}
