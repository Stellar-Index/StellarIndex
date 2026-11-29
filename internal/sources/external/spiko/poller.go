// Package spiko polls Spiko's keyless public API for the daily NAV per share of the share classes
// bound in internal/rwa. Rows are `raw:<symbol>` quoted in the class currency under source `spiko`:
// a raw leg can never become a pair, a VWAP input or a supply key, so only the RWA reference
// surface reads them, through the curated contract → symbol binding.
//
// GET https://public-api.spiko.io/v0/net-asset-values/{symbol}?startDay=YYYY-MM-DD (startDay is
// required) returns [{day, amount: {value, currency}, updatedAt}]. `day` is the valuation day the
// NAV is struck for; `updatedAt` is when it was published. A known-NAV class (EUTBL) publishes a
// weekend's days on the Friday, so a day after today is not yet in force and is skipped.
package spiko

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"sort"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/canonical"
	"github.com/Stellar-Index/StellarIndex/internal/sources/external"
)

// SourceName is stamped on every row and must match the registry key and rwa.IssuerNAVSourceSpiko.
const SourceName = "spiko"

// DefaultEndpoint is the public API base.
const DefaultEndpoint = "https://public-api.spiko.io/v0"

// DefaultPollInterval is hourly: a NAV strikes once per business day.
const DefaultPollInterval = time.Hour

// Decimals is the stored scale; Spiko publishes navDecimals 6, so 8 holds every NAV exactly.
const Decimals uint8 = 8

// LookbackDays spans a weekend plus a holiday, so a missed poll is back-filled by the next one.
const LookbackDays = 7

// Errors surfaced by the poller.
var (
	ErrNoClasses         = errors.New("spiko: no share classes to poll")
	ErrAPIRejected       = errors.New("spiko: API rejected request")
	ErrMalformedResponse = errors.New("spiko: malformed response")
	ErrCurrencyChanged   = errors.New("spiko: NAV currency differs from the binding")
)

// Poller implements external.Poller. Between polls it keeps only each series' last recorded NAV, for the step guard.
type Poller struct {
	guard external.NAVStepGuard

	// Endpoint overrides [DefaultEndpoint]; tests point at httptest.
	Endpoint string
	// Interval is the poll cadence; zero means [DefaultPollInterval].
	Interval time.Duration
	// Classes maps each bound share-class symbol to the currency its binding states.
	Classes map[string]string
	// Logger receives per-class failures when other classes succeeded; nil is slog.Default().
	Logger *slog.Logger
	// Now overrides the clock; nil is time.Now.
	Now func() time.Time
}

// NewPoller fails at startup on an empty class map, a wiring bug.
func NewPoller(classes map[string]string) (*Poller, error) {
	if len(classes) == 0 {
		return nil, ErrNoClasses
	}
	symbols := make([]string, 0, len(classes))
	for s := range classes {
		symbols = append(symbols, s)
	}
	external.InitNAVAge(SourceName, symbols)
	return &Poller{Endpoint: DefaultEndpoint, Interval: DefaultPollInterval, Classes: classes}, nil
}

// Name implements external.Connector.
func (p *Poller) Name() string { return SourceName }

// Class implements external.Connector.
func (p *Poller) Class() external.Class { return external.ClassOracle }

// PollInterval implements external.Poller.
func (p *Poller) PollInterval() time.Duration {
	if p.Interval <= 0 {
		return DefaultPollInterval
	}
	return p.Interval
}

type navRow struct {
	Day    string `json:"day"`
	Amount struct {
		Value    external.DecimalText `json:"value"`
		Currency string               `json:"currency"`
	} `json:"amount"`
}

// PollOnce implements external.Poller: one row per (class, NAV day) in the lookback window. A failing class does not discard
// the others; the error is returned only when every class failed. Retrying is the next tick's job.
func (p *Poller) PollOnce(ctx context.Context, _ []canonical.Pair) ([]canonical.Trade, []canonical.OracleUpdate, error) {
	now := time.Now
	if p.Now != nil {
		now = p.Now
	}
	today := now().UTC()
	symbols := make([]string, 0, len(p.Classes))
	for s := range p.Classes {
		symbols = append(symbols, s)
	}
	sort.Strings(symbols)
	logger := p.Logger
	if logger == nil {
		logger = slog.Default()
	}
	var (
		updates []canonical.OracleUpdate
		errs    []error
	)
	for _, symbol := range symbols {
		rows, err := p.pollClass(ctx, symbol, today)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		sort.Slice(rows, func(i, j int) bool { return rows[i].Timestamp.Before(rows[j].Timestamp) })
		for _, u := range rows {
			if p.guard.Admit(u, logger) {
				updates = append(updates, u)
			}
		}
	}
	if len(errs) == len(symbols) {
		return nil, nil, errors.Join(errs...)
	}
	for _, err := range errs {
		logger.Warn("spiko: share class poll failed", "source", SourceName, "err", err)
	}
	external.ObserveNAVAge(SourceName, updates, today)
	if len(updates) == 0 {
		return nil, nil, nil
	}
	return nil, updates, nil
}

func (p *Poller) pollClass(ctx context.Context, symbol string, today time.Time) ([]canonical.OracleUpdate, error) {
	endpoint := p.Endpoint
	if endpoint == "" {
		endpoint = DefaultEndpoint
	}
	start := today.AddDate(0, 0, -LookbackDays).Format(time.DateOnly)
	status, body, err := external.GetBody(ctx, external.GetRequest{
		URL:        endpoint + "/net-asset-values/" + url.PathEscape(symbol) + "?startDay=" + start,
		Headers:    map[string]string{"Accept": "application/json"},
		LimitBytes: 1 << 20,
	})
	if err != nil {
		return nil, fmt.Errorf("spiko %s: %w", symbol, err)
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("%w: %s: http %d", ErrAPIRejected, symbol, status)
	}
	var rows []navRow
	if err := json.Unmarshal(body, &rows); err != nil {
		return nil, fmt.Errorf("%w: %s: %w", ErrMalformedResponse, symbol, err)
	}
	return rowsToUpdates(symbol, p.Classes[symbol], rows, today)
}

// rowsToUpdates converts one class's rows. A row in another currency fails the class: the binding no longer describes it.
func rowsToUpdates(symbol, currency string, rows []navRow, today time.Time) ([]canonical.OracleUpdate, error) {
	out := make([]canonical.OracleUpdate, 0, len(rows))
	for _, r := range rows {
		day, err := parseDay(r.Day)
		if err != nil {
			return nil, fmt.Errorf("%w: %s: day %q", ErrMalformedResponse, symbol, r.Day)
		}
		if day.After(today) {
			continue
		}
		if r.Amount.Currency != currency {
			return nil, fmt.Errorf("%w: %s: %q, bound %q", ErrCurrencyChanged, symbol, r.Amount.Currency, currency)
		}
		u, err := external.NAVUpdate(external.NAVRow{
			Source: SourceName, Symbol: symbol, Currency: currency, Value: string(r.Amount.Value),
			AsOf: day, Seed: "SPIKO-" + symbol + "-" + day.Format("20060102"),
		}, Decimals)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrMalformedResponse, err)
		}
		out = append(out, u)
	}
	return out, nil
}

// parseDay reads a valuation day, served as an ISO instant at midnight UTC or as a bare date.
func parseDay(s string) (time.Time, error) {
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.UTC().Truncate(24 * time.Hour), nil
	}
	return time.Parse(time.DateOnly, s)
}
