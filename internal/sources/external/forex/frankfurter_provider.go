package forex

import (
	"context"
	_ "embed"
	"encoding/csv"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/domain"
	"github.com/Stellar-Index/StellarIndex/internal/obs"
	"github.com/Stellar-Index/StellarIndex/internal/sources/external/frankfurter"
)

//go:embed currency_names.csv
var currencyNamesCSV string

// CurrencyNamesTable is the static ISO 4217 names of every code the daily primary may serve, keyed upper-case.
func CurrencyNamesTable() map[string]string {
	recs, _ := csv.NewReader(strings.NewReader(currencyNamesCSV)).ReadAll()
	out := make(map[string]string, len(recs))
	for _, r := range recs[1:] {
		out[r[0]] = r[1]
	}
	return out
}

// Observation series, as fx_observations.series (migration 0244).
const (
	SeriesBlend    = domain.FXSeriesBlend
	SeriesProvider = domain.FXSeriesProvider
)

// ObservationFetch is one upstream request's log row.
type ObservationFetch = domain.FXObservationFetch

// Observation is one reported cell ([domain.FXObservation]).
type Observation = domain.FXObservation

// ObservationWriter appends a fetch and its changed cells (fx_observations); *timescale.Store satisfies it.
type ObservationWriter interface {
	RecordFXObservations(ctx context.Context, f ObservationFetch, cells []Observation) (int, error)
}

const (
	// dailyWindowDays is the trailing value-date window each fetch covers: the worker's 7-day history plus the longest settle.
	dailyWindowDays = 10
	// dailyRefetchEvery spaces full re-fetches; about 12 a day at 8 requests each.
	dailyRefetchEvery = 2 * time.Hour
	// ecbFixTime is the UTC instant an ECB reference rate is taken as fixed (published about 16:00 CET).
	ecbFixTime = 16 * time.Hour
	ecbKey     = "ECB"
)

// FrankfurterProvider is the daily primary: Frankfurter v2 cells resolved through fx_source_policy. The ECB series is read in its
// own EUR base and crossed exactly, because the API's USD rebasing rounds it.
type FrankfurterProvider struct {
	v2       *frankfurter.V2
	policies map[string]SourcePolicy
	switchAt time.Time
	writer   ObservationWriter
	logger   *slog.Logger
	spacing  time.Duration
	now      func() time.Time

	fetchedAt time.Time
	blend     map[string]map[string]string            // value date → ticker → rate
	prov      map[string]map[string]map[string]string // provider → its observation date → ticker → rate
	home      map[string]string                       // ticker → its home central bank's provider key

	exact       map[string]map[string]string // value date → ticker → the decimal text behind each float handed out
	exactLatest map[string]string
	latestDates map[string]time.Time
}

// ExactUSDRate is the decimal text behind a rate this provider returned for ticker, from the value date day or the latest
// answer; false unless the text parses to exactly rate, so a float the worker changed is never paired with a text.
func (f *FrankfurterProvider) ExactUSDRate(ticker string, day time.Time, rate float64) (string, bool) {
	ticker = strings.ToUpper(ticker)
	for _, m := range []map[string]string{f.exact[day.UTC().Format(time.DateOnly)], f.exactLatest} {
		if t, ok := m[ticker]; ok {
			if v, err := strconv.ParseFloat(t, 64); err == nil && v == rate {
				return t, true
			}
		}
	}
	return "", false
}

// FrankfurterOptions configures [NewFrankfurterProvider]. Writer may be nil (no observation log); a nil Logger discards.
type FrankfurterOptions struct {
	V2       *frankfurter.V2
	Policies []SourcePolicy
	SwitchAt time.Time // bars never bind before it
	Writer   ObservationWriter
	Logger   *slog.Logger
}

// NewFrankfurterProvider resolves the policy rows in force now.
func NewFrankfurterProvider(o FrankfurterOptions) (*FrankfurterProvider, error) {
	pol := PolicyAt(o.Policies, time.Now())
	for _, p := range pol {
		if err := p.Validate(); err != nil {
			return nil, err
		}
	}
	logger := o.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	return &FrankfurterProvider{
		v2: o.V2, policies: pol, switchAt: o.SwitchAt.UTC(), writer: o.Writer, logger: logger,
		spacing: time.Second, now: time.Now,
	}, nil
}

// Name implements [PrimaryProvider].
func (f *FrankfurterProvider) Name() string { return FrankfurterSource }

// CurrencyNames is the static table; the upstream list is not consulted, so a renamed code never changes the served set.
func (f *FrankfurterProvider) CurrencyNames(context.Context) (map[string]string, error) {
	return CurrencyNamesTable(), nil
}

// LatestUSDRates resolves every policy ticker at its newest value date. publishedAt is the newest blend value date.
func (f *FrankfurterProvider) LatestUSDRates(ctx context.Context) (map[string]float64, time.Time, error) {
	if err := f.refresh(ctx); err != nil {
		return nil, time.Time{}, err
	}
	dates := sortedKeys(f.blend)
	if len(dates) == 0 {
		return nil, time.Time{}, errors.New("frankfurter: no blended rates in the window")
	}
	return f.ratesAt(dates[len(dates)-1], true)
}

// LatestResolved is [FrankfurterProvider.LatestUSDRates] as exact rates, with the tickers it could not resolve; it sets no
// metric, for read-only checks.
func (f *FrankfurterProvider) LatestResolved(ctx context.Context) (map[string]Resolved, []string, error) {
	if err := f.refresh(ctx); err != nil {
		return nil, nil, err
	}
	dates := sortedKeys(f.blend)
	if len(dates) == 0 {
		return nil, nil, errors.New("frankfurter: no blended rates in the window")
	}
	out, unresolved := f.resolvedAt(dates[len(dates)-1], resolveLive)
	return out, unresolved, nil
}

// resolvedAt resolves every policy ticker at value date d; unresolved lists the non-withheld ones that got no rate, each as
// "TICKER: reason".
func (f *FrankfurterProvider) resolvedAt(d string, mode resolveMode) (map[string]Resolved, []string) {
	out := map[string]Resolved{}
	var unresolved []string
	for ticker, p := range f.policies {
		r, err := f.resolve(ticker, d, mode)
		if err != nil {
			if p.Kind != PolicyWithhold {
				unresolved = append(unresolved, ticker+": "+strings.TrimPrefix(err.Error(), ticker+": "))
			}
			continue
		}
		out[ticker] = r
	}
	sort.Strings(unresolved)
	return out, unresolved
}

// HistoricalUSDRates resolves every policy ticker for one value date of the cached window.
func (f *FrankfurterProvider) HistoricalUSDRates(ctx context.Context, date string) (map[string]float64, time.Time, error) {
	if err := f.refresh(ctx); err != nil {
		return nil, time.Time{}, err
	}
	if _, ok := f.blend[date]; !ok {
		return nil, time.Time{}, fmt.Errorf("frankfurter: %s outside the fetched window", date)
	}
	return f.ratesAt(date, false)
}

// LatestValueDates is the value date of each rate the last [FrankfurterProvider.LatestUSDRates] returned: older than its
// publishedAt for a rate carried from an earlier date.
func (f *FrankfurterProvider) LatestValueDates() map[string]time.Time { return f.latestDates }

// ratesAt is the tip map for value date d: with latest, the live view ([resolveLive]) that also records value dates and the
// unresolved gauge; without, d's own cells.
func (f *FrankfurterProvider) ratesAt(d string, latest bool) (map[string]float64, time.Time, error) {
	out := map[string]float64{}
	mode := resolveAtDate
	if latest {
		mode = resolveLive
	}
	resolved, unresolved := f.resolvedAt(d, mode)
	texts, dates := map[string]string{}, map[string]time.Time{}
	for ticker, r := range resolved {
		if v, err := strconv.ParseFloat(r.RateString(), 64); err == nil {
			out[ticker], texts[ticker] = v, r.RateString()
			if at, err := time.Parse(time.DateOnly, r.ValueDate); err == nil {
				dates[ticker] = at.UTC()
			}
		}
	}
	if f.exact == nil {
		f.exact = map[string]map[string]string{}
	}
	f.exact[d] = texts
	if latest {
		f.exactLatest, f.latestDates = texts, dates
		obs.FXPolicyUnresolved.Set(float64(len(unresolved)))
		if len(unresolved) > 0 {
			f.logger.Warn("forex: fx policy unresolved", "value_date", d, "tickers", unresolved)
		}
	}
	day, _ := time.Parse(time.DateOnly, d)
	return out, day.UTC(), nil
}

// resolveMode selects which cells answer for value date d.
type resolveMode int

const (
	// resolveAtDate reads only d's own cells: the fixing bars and the tip map of a past date.
	resolveAtDate resolveMode = iota
	// resolveProviderNewest lets a provider series answer with its newest observation on or before d: the history backfill.
	resolveProviderNewest
	// resolveLive also lets a blend ticker answer with its newest published cell on or before d, so a partial newest date leaves
	// it on its last published value: the live tip only.
	resolveLive
)

// resolve applies the ticker's policy to value date d under mode and stamps the value date its cells are for; a cross peg
// takes its anchor's.
func (f *FrankfurterProvider) resolve(ticker, d string, mode resolveMode) (Resolved, error) {
	p, ok := f.policies[ticker]
	if !ok {
		return Resolved{}, errWithheld
	}
	cells, asOf, ok := f.cellsFor(p, d, mode)
	if !ok {
		return Resolved{}, fmt.Errorf("%s: %w", ticker, errProviderStale)
	}
	r, err := Resolve(p, cells, func(anchor string) (Resolved, error) {
		a, err := f.resolve(anchor, d, mode)
		asOf = a.ValueDate
		return a, err
	})
	if err != nil {
		return Resolved{}, err
	}
	r.ValueDate = asOf
	return r, nil
}

// cellsFor is the cells p resolves from at value date d and the date they are for; false when p's provider series has nothing
// within [providerStaleAfter]. A blend ticker with no cell that recent keeps d's (empty) cells, so it is withheld as before.
func (f *FrankfurterProvider) cellsFor(p SourcePolicy, d string, mode resolveMode) (Cells, string, bool) {
	cells := Cells{Blend: f.blend[d], Provider: map[string]map[string]string{}}
	switch {
	case p.Kind == PolicyProvider && mode == resolveAtDate:
		cells.Provider[p.ProviderKey] = f.prov[p.ProviderKey][d]
	case p.Kind == PolicyProvider:
		date, series, ok := f.providerLatest(p.ProviderKey, d)
		if !ok {
			return Cells{}, "", false
		}
		cells.Provider[p.ProviderKey] = series
		return cells, date, true
	case p.Kind == PolicyBlend && mode == resolveLive:
		if date, ok := f.blendLatest(p.Ticker, d); ok {
			cells.Blend = f.blend[date]
			return cells, date, true
		}
	}
	return cells, d, true
}

// providerStaleAfter bounds how far a provider series' newest observation, or a blend ticker's newest cell, may lag the value
// date it answers for.
const providerStaleAfter = 5 * 24 * time.Hour

// errProviderStale names why a provider-policy ticker is withheld when its series has gone quiet.
var errProviderStale = errors.New("provider observation older than 5 days")

// providerLatest is key's newest series on or before d and its date; false when that is past [providerStaleAfter].
func (f *FrankfurterProvider) providerLatest(key, d string) (string, map[string]string, bool) {
	series := f.prov[key]
	var best string
	for date := range series {
		if date <= d && date > best {
			best = date
		}
	}
	if !withinStaleLimit(d, best) {
		return "", nil, false
	}
	return best, series[best], true
}

// blendLatest is the newest value date on or before d with a blend cell for ticker; false when there is none within
// [providerStaleAfter]. It never mixes days: the cell is the one the blend published for that date.
func (f *FrankfurterProvider) blendLatest(ticker, d string) (string, bool) {
	var best string
	for date, cells := range f.blend {
		if date <= d && date > best && cells[ticker] != "" {
			best = date
		}
	}
	return best, withinStaleLimit(d, best)
}

// withinStaleLimit reports whether value date obs is a date no more than [providerStaleAfter] before d.
func withinStaleLimit(d, obs string) bool {
	day, err1 := time.Parse(time.DateOnly, d)
	at, err2 := time.Parse(time.DateOnly, obs)
	return err1 == nil && err2 == nil && day.Sub(at) <= providerStaleAfter
}

// refresh re-fetches the window when it is older than [dailyRefetchEvery]; a failed fetch keeps the previous window.
func (f *FrankfurterProvider) refresh(ctx context.Context) error {
	now := f.now().UTC()
	if !f.fetchedAt.IsZero() && now.Sub(f.fetchedAt) < dailyRefetchEvery {
		return nil
	}
	today := now.Truncate(24 * time.Hour)
	q := frankfurter.RangeQuery{From: today.AddDate(0, 0, -dailyWindowDays), To: today, Providers: true, Quotes: f.servedTickers()}
	recs, err := f.fetch(ctx, "/v2/rates?expand=providers", "", func(ctx context.Context) ([]frankfurter.Rate, error) { return f.v2.Rates(ctx, q) })
	if err != nil {
		return err
	}
	blend, prov := splitRecords(recs)
	q.Providers, q.Base, q.Quotes = false, "EUR", nil
	ecbEUR, err := f.fetch(ctx, "/v2/providers/ECB/rates?base=EUR", ecbKey, func(ctx context.Context) ([]frankfurter.Rate, error) {
		return f.v2.ProviderRates(ctx, ecbKey, q)
	})
	if err != nil {
		return err
	}
	prov[ecbKey] = crossFromEUR(ecbEUR)
	if f.home == nil {
		f.home = f.homeBanks(ctx) // nil on failure, so the next refresh retries
	}
	f.blend, f.prov, f.fetchedAt, f.exact = blend, prov, now, nil
	return nil
}

// fetch runs one spaced request and logs it, with its cells, to the observation writer; provider names a one-provider request.
func (f *FrankfurterProvider) fetch(ctx context.Context, endpoint, provider string, call func(context.Context) ([]frankfurter.Rate, error)) ([]frankfurter.Rate, error) {
	if f.spacing > 0 {
		t := time.NewTimer(f.spacing)
		select {
		case <-ctx.Done():
			t.Stop()
			return nil, ctx.Err()
		case <-t.C:
		}
	}
	start := f.now()
	recs, err := call(ctx)
	status := 200
	switch {
	case errors.Is(err, frankfurter.ErrRateLimited):
		status = 429
	case err != nil:
		status = 0
	}
	obs.FXObservationFetchesTotal.WithLabelValues(strconv.Itoa(status)).Inc()
	if f.writer == nil || errors.Is(err, context.Canceled) {
		return recs, err
	}
	log := ObservationFetch{FetchedAt: start, Endpoint: endpoint, HTTPStatus: status, Latency: f.now().Sub(start)}
	if err != nil {
		log.Error = err.Error()
	}
	changed, werr := f.writer.RecordFXObservations(ctx, log, observations(recs, provider))
	if werr != nil {
		f.logger.Warn("forex: fx_observations write failed", "endpoint", endpoint, "err", werr)
	}
	obs.FXObservationCellsChangedTotal.Add(float64(changed))
	return recs, err
}

// homeBanks maps each pivot currency to the provider publishing in it, the peg witness that must hold on two days running.
func (f *FrankfurterProvider) homeBanks(ctx context.Context) map[string]string {
	provs, err := f.v2.Providers(ctx)
	if err != nil {
		f.logger.Warn("forex: frankfurter providers list failed; pegs checked without a home bank", "err", err)
		return nil
	}
	out := map[string]string{}
	for _, p := range provs {
		if p.PivotCurrency != "" && p.PublishCadence == "daily" {
			out[p.PivotCurrency] = p.Key
		}
	}
	return out
}

// splitRecords indexes the blend by value date and each provider entry by its own observation date.
func splitRecords(recs []frankfurter.Rate) (blend map[string]map[string]string, prov map[string]map[string]map[string]string) {
	blend, prov = map[string]map[string]string{}, map[string]map[string]map[string]string{}
	for _, r := range recs {
		put(blend, r.Date, r.Quote, r.Rate)
		for _, p := range r.Providers {
			if prov[p.Key] == nil {
				prov[p.Key] = map[string]map[string]string{}
			}
			put(prov[p.Key], p.ObsDate, r.Quote, p.Rate)
		}
	}
	return blend, prov
}

func put(m map[string]map[string]string, a, b, v string) {
	if m[a] == nil {
		m[a] = map[string]string{}
	}
	m[a][b] = v
}

// crossFromEUR turns the ECB's EUR-base series into units per 1 USD exactly: X/USD = (X per EUR) ÷ (USD per EUR).
func crossFromEUR(recs []frankfurter.Rate) map[string]map[string]string {
	byDate := map[string]map[string]string{}
	for _, r := range recs {
		put(byDate, r.Date, r.Quote, r.Rate)
	}
	out := map[string]map[string]string{}
	for d, rates := range byDate {
		usd, ok := new(big.Rat).SetString(rates["USD"])
		if !ok || usd.Sign() <= 0 {
			continue
		}
		put(out, d, "EUR", RateText(new(big.Rat).Inv(usd)))
		for q, v := range rates {
			x, ok := new(big.Rat).SetString(v)
			if q == "USD" || q == "EUR" || !ok {
				continue
			}
			put(out, d, q, RateText(x.Quo(x, usd)))
		}
	}
	return out
}

// observations flattens a response into cells. provider names the series when the request was one provider's (its records carry
// no provider entries); a blend cell's obs_date is its newest non-excluded contributor's.
func observations(recs []frankfurter.Rate, provider string) []Observation {
	var out []Observation
	for _, r := range recs {
		day, err := time.Parse(time.DateOnly, r.Date)
		if err != nil || r.Base == "" {
			continue
		}
		if provider != "" {
			out = append(out, Observation{Series: SeriesProvider, Provider: provider, Ticker: r.Quote, Base: r.Base, ValueDate: day, Rate: r.Rate, ObsDate: r.Date})
			continue
		}
		var newest string
		for _, p := range r.Providers {
			if !p.Excluded && p.ObsDate > newest {
				newest = p.ObsDate
			}
		}
		out = append(out, Observation{Series: SeriesBlend, Ticker: r.Quote, Base: r.Base, ValueDate: day, Rate: r.Rate, ObsDate: newest})
		for _, p := range r.Providers {
			out = append(out, Observation{
				Series: SeriesProvider, Provider: p.Key, Ticker: r.Quote, Base: r.Base, ValueDate: day,
				Rate: p.Rate, ObsDate: p.ObsDate, Excluded: p.Excluded,
			})
		}
	}
	return out
}

// servedTickers is every non-withheld policy ticker, the blend request's quote list.
func (f *FrankfurterProvider) servedTickers() []string {
	var out []string
	for t, p := range f.policies {
		if p.Kind != PolicyWithhold {
			out = append(out, t)
		}
	}
	sort.Strings(out)
	return out
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
