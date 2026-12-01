package forex

import (
	"context"
	"math/big"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/obs"
)

// pegLead is how far ahead of its value date a USD peg row is written: the peg binds from the day's start.
const pegLead = 24 * time.Hour

// settleLead is how long before binds_at a settled daily row is written from the newest observed value.
const settleLead = time.Hour

// dailyBar is a candidate fx_fixings row and the instant from which the writer may insert it.
type dailyBar struct {
	bar           FXBar
	eligibleFrom  time.Time
	witnessFailed bool
}

// FixingCandidates gates ticker's daily bars (fx_fixings grain 1d) and keeps those whose write time has come.
func (f *FrankfurterProvider) FixingCandidates(ctx context.Context, ticker string, now time.Time) (accepted, refused []FXBar, err error) {
	if err := f.refresh(ctx); err != nil {
		return nil, nil, err
	}
	bars := f.dailyBars(ticker, now)
	series := make([]FXBar, 0, len(bars))
	ready := map[time.Time]bool{}
	for _, b := range bars {
		if b.witnessFailed {
			continue
		}
		series = append(series, b.bar)
		ready[b.bar.BarStart] = !now.Before(b.eligibleFrom)
	}
	accepted, refused = GateFixings(series, func(b FXBar) bool { return ready[b.BarStart] })
	return accepted, refused, nil
}

// dailyBars builds ticker's bars over the cached window under its policy.
//
//   - ECB series: bar [D, D+16h], binding at the fix.
//   - Blend or another provider: bar [d, d+24h], binding settle_hours after bar_end.
//   - USD peg: bar [d, d+24h], binding from d; cross peg: the anchor's schedule.
//
// No bar binds before switchAt − [FixingBindLag], so rows written at or before the switch for earlier days never change a bucket
// ending before switchAt, and the bucket ending at switchAt already binds one.
func (f *FrankfurterProvider) dailyBars(ticker string, now time.Time) []dailyBar {
	p, ok := f.policies[ticker]
	if !ok || p.Kind == PolicyWithhold {
		return nil
	}
	var out []dailyBar
	for _, d := range f.scheduleDates(p, now) {
		r, err := f.resolve(ticker, d, resolveAtDate)
		if err != nil {
			continue
		}
		b := f.schedule(p, d)
		b.bar.Ticker, b.bar.CloseText, b.bar.Source, b.bar.Provider = ticker, r.RateString(), r.Source, r.Provider
		if p.Kind == PolicyPeg {
			b.witnessFailed = f.pegDeparted(p, d, r)
		}
		if floor := f.switchAt.Add(-FixingBindLag); b.bar.BindsAt.Before(floor) {
			// fx_fixings refuses a binds_at past bar_end + 72 h, and the whole ticker's batch with it; a bar that old is
			// superseded at the switch by a newer one in the window, so it is left out.
			if floor.After(b.bar.BarEnd.Add(fixingMaxSettle)) {
				continue
			}
			b.bar.BindsAt = floor
		}
		out = append(out, b)
	}
	return out
}

// scheduleDates is the value dates ticker has a bar on: its series' own dates, or every calendar day (plus tomorrow) for a USD peg.
func (f *FrankfurterProvider) scheduleDates(p SourcePolicy, now time.Time) []string {
	switch {
	case p.Kind == PolicyProvider:
		return sortedKeys(f.prov[p.ProviderKey])
	case p.Kind == PolicyPeg && p.PegAnchor != "USD":
		if anchor, ok := f.policies[p.PegAnchor]; ok {
			return f.scheduleDates(anchor, now)
		}
		return nil
	case p.Kind == PolicyPeg:
		today := now.UTC().Truncate(24 * time.Hour)
		var out []string
		for i := -dailyWindowDays; i <= 1; i++ {
			out = append(out, today.AddDate(0, 0, i).Format(time.DateOnly))
		}
		return out
	}
	return sortedKeys(f.blend)
}

func (f *FrankfurterProvider) schedule(p SourcePolicy, d string) dailyBar {
	start, _ := time.Parse(time.DateOnly, d)
	start = start.UTC()
	switch {
	case p.Kind == PolicyPeg && p.PegAnchor != "USD":
		return f.schedule(f.policies[p.PegAnchor], d)
	case p.Kind == PolicyPeg:
		return dailyBar{
			bar:          FXBar{Grain: GrainDay, BarStart: start, BarEnd: start.Add(24 * time.Hour), BindsAt: start},
			eligibleFrom: start.Add(-pegLead),
		}
	case p.Kind == PolicyProvider && p.ProviderKey == ecbKey:
		fix := start.Add(ecbFixTime)
		return dailyBar{bar: FXBar{Grain: GrainDay, BarStart: start, BarEnd: fix, BindsAt: fix}, eligibleFrom: fix}
	}
	end := start.Add(24 * time.Hour)
	binds := end.Add(time.Duration(p.SettleHours) * time.Hour)
	return dailyBar{bar: FXBar{Grain: GrainDay, BarStart: start, BarEnd: end, BindsAt: binds}, eligibleFrom: binds.Add(-settleLead)}
}

// pegDeparted runs [PegWitnessCheck] on the resolved rate for value date d and publishes the verdict.
func (f *FrankfurterProvider) pegDeparted(p SourcePolicy, d string, r Resolved) bool {
	homeObs, others := f.pegWitnesses(p, d)
	departed, warn := PegWitnessCheck(r.Rate, homeObs, others)
	gaugeValue := 0.0
	switch {
	case departed:
		gaugeValue = 1
		f.logger.Warn("forex: peg witnesses departed — no peg row written", "ticker", p.Ticker, "value_date", d)
	case warn:
		gaugeValue = 0.5
	case !PegWitnessed(homeObs, others):
		gaugeValue = -1
	}
	obs.FXPegWitnessDeparted.WithLabelValues(p.Ticker).Set(gaugeValue)
	return departed
}

// UnwitnessedPegs lists, sorted, the peg tickers whose witnesses on the newest value date are too few for [PegWitnessCheck] to
// refute the peg.
func (f *FrankfurterProvider) UnwitnessedPegs() []string {
	dates := sortedKeys(f.blend)
	if len(dates) == 0 {
		return nil
	}
	var out []string
	for _, t := range sortedKeys(f.policies) {
		if p := f.policies[t]; p.Kind == PolicyPeg && !PegWitnessed(f.pegWitnesses(p, dates[len(dates)-1])) {
			out = append(out, t)
		}
	}
	return out
}

// PegWitnessVerdict is [PegWitnessCheck] of rate against ticker's witnesses on the newest value date, with the observations it
// judged (home first); false, false and none when there is no window or no such peg.
func (f *FrankfurterProvider) PegWitnessVerdict(ticker string, rate *big.Rat) (departed, warn bool, obs []PegWitnessObs) {
	dates := sortedKeys(f.blend)
	p, ok := f.policies[ticker]
	if len(dates) == 0 || !ok || rate == nil || rate.Sign() <= 0 {
		return false, false, nil
	}
	home, others := f.pegWitnessObs(p, dates[len(dates)-1])
	departed, warn = PegWitnessCheck(rate, PegWitnessRates(home), PegWitnessRates(others))
	return departed, warn, append(home, others...)
}

// PegWitnessObs is one witness observation of a peg: the provider, the value date it reported and its rate per USD.
type PegWitnessObs struct{ Witness, AsOf, Rate string }

// PegWitnessRates is the rates of obs, in order.
func PegWitnessRates(obs []PegWitnessObs) []string {
	out := make([]string, 0, len(obs))
	for _, o := range obs {
		out = append(out, o.Rate)
	}
	return out
}

// pegWitnesses is the home central bank's last two observations on or before d (oldest first) and each other witness's.
func (f *FrankfurterProvider) pegWitnesses(p SourcePolicy, d string) (homeObs, others []string) {
	home, rest := f.pegWitnessObs(p, d)
	return PegWitnessRates(home), PegWitnessRates(rest)
}

func (f *FrankfurterProvider) pegWitnessObs(p SourcePolicy, d string) (homeObs, others []PegWitnessObs) {
	home := f.home[p.Ticker]
	if home != "" {
		for _, date := range sortedKeys(f.prov[home]) {
			if v := f.prov[home][date][p.Ticker]; date <= d && v != "" {
				homeObs = append(homeObs, PegWitnessObs{Witness: home, AsOf: date, Rate: v})
			}
		}
		if len(homeObs) > 2 {
			homeObs = homeObs[len(homeObs)-2:]
		}
	}
	for _, w := range p.Witnesses {
		if w == home {
			continue
		}
		if date, series, ok := f.providerLatest(w, d); ok && series[p.Ticker] != "" {
			others = append(others, PegWitnessObs{Witness: w, AsOf: date, Rate: series[p.Ticker]})
		}
	}
	return homeObs, others
}
