// Package etherfuse polls Etherfuse's keyless lookup API for the token price of the Stablebonds
// bound in internal/rwa. Rows are `raw:<symbol>` quoted in the bond's own currency under source
// `etherfuse`; a raw leg can never become a pair, a VWAP input or a supply key.
//
// GET https://api.etherfuse.com/lookup/stablebonds returns {calculatedAt, stablebonds: [{symbol,
// bondCurrency, tokenPriceDecimal, endOfLifeAt, blockchains: [{blockchain, tokenIdentifier,
// totalSupply}]}]}. tokenPriceDecimal is per token in bondCurrency (CETES ~1.19 MXN), accruing
// continuously, so calculatedAt is the valuation instant. A bond past endOfLifeAt has matured: the
// price it still lists is a redemption value, not a NAV of a live instrument, so no row is emitted.
package etherfuse

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"net/http"
	"sync"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/canonical"
	"github.com/Stellar-Index/StellarIndex/internal/obs"
	"github.com/Stellar-Index/StellarIndex/internal/sources/external"
)

// SourceName is stamped on every row and must match the registry key and rwa.IssuerNAVSourceEtherfuse.
const SourceName = "etherfuse"

// DefaultEndpoint is the lookup API base.
const DefaultEndpoint = "https://api.etherfuse.com"

// DefaultPollInterval is hourly; the price accrues slowly, so faster adds rows, not information.
const DefaultPollInterval = time.Hour

// Decimals is the stored scale; prices are published at 6 dp, so 8 holds each exactly.
const Decimals uint8 = 8

// MaxClockSkew is how far past now a calculatedAt may sit before the response is refused as future-dated.
const MaxClockSkew = 5 * time.Minute

// Errors surfaced by the poller.
var (
	ErrNoBonds           = errors.New("etherfuse: no bonds to poll")
	ErrAPIRejected       = errors.New("etherfuse: API rejected request")
	ErrMalformedResponse = errors.New("etherfuse: malformed response")
	ErrEveryBondFailed   = errors.New("etherfuse: every bound bond failed")
)

// Bond is what a binding states about one Stablebond: its Stellar identity and price currency.
type Bond struct {
	// Identity is the exact `CODE-ISSUER` the API must name as the bond's stellar tokenIdentifier.
	Identity string
	Currency string
}

// Poller implements external.Poller. Between polls it keeps each bond's last recorded price, for the step guard and for
// the NAV-age gauge: calculatedAt stamps the whole response, so a bond whose price froze ages from its last change.
type Poller struct {
	Endpoint string
	Interval time.Duration
	// Bonds maps each bound symbol to its binding.
	Bonds  map[string]Bond
	Logger *slog.Logger
	// Now overrides the clock; nil is time.Now.
	Now func() time.Time

	guard external.NAVStepGuard
	mu    sync.Mutex
	// seen holds each bond's last recorded figure, stamped with when that figure first appeared.
	seen map[string]canonical.OracleUpdate
}

// NewPoller fails at startup on an empty bond map, a wiring bug.
func NewPoller(bonds map[string]Bond) (*Poller, error) {
	if len(bonds) == 0 {
		return nil, ErrNoBonds
	}
	symbols := make([]string, 0, len(bonds))
	for s := range bonds {
		symbols = append(symbols, s)
	}
	external.InitNAVAge(SourceName, symbols)
	return &Poller{Endpoint: DefaultEndpoint, Interval: DefaultPollInterval, Bonds: bonds}, nil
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

type response struct {
	CalculatedAt string `json:"calculatedAt"`
	Stablebonds  []bond `json:"stablebonds"`
}

type bond struct {
	Symbol      string               `json:"symbol"`
	Currency    string               `json:"bondCurrency"`
	TokenPrice  external.DecimalText `json:"tokenPriceDecimal"`
	EndOfLifeAt *string              `json:"endOfLifeAt"`
	Blockchains []struct {
		Blockchain  string               `json:"blockchain"`
		Identifier  string               `json:"tokenIdentifier"`
		TotalSupply external.DecimalText `json:"totalSupply"`
	} `json:"blockchains"`
}

// PollOnce implements external.Poller: one row per bound, live bond, dated calculatedAt. Retrying is the next tick's job.
func (p *Poller) PollOnce(ctx context.Context, _ []canonical.Pair) ([]canonical.Trade, []canonical.OracleUpdate, error) {
	endpoint := p.Endpoint
	if endpoint == "" {
		endpoint = DefaultEndpoint
	}
	status, body, err := external.GetBody(ctx, external.GetRequest{
		URL:        endpoint + "/lookup/stablebonds",
		Headers:    map[string]string{"Accept": "application/json"},
		LimitBytes: 1 << 20,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("etherfuse: %w", err)
	}
	if status != http.StatusOK {
		return nil, nil, fmt.Errorf("%w: http %d", ErrAPIRejected, status)
	}
	var resp response
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, nil, fmt.Errorf("%w: %w", ErrMalformedResponse, err)
	}
	updates, err := p.toUpdates(resp)
	if err != nil {
		return nil, nil, err
	}
	if len(updates) == 0 {
		return nil, nil, nil
	}
	return nil, updates, nil
}

func (p *Poller) now() time.Time {
	if p.Now != nil {
		return p.Now()
	}
	return time.Now()
}

func (p *Poller) logger() *slog.Logger {
	if p.Logger != nil {
		return p.Logger
	}
	return slog.Default()
}

// toUpdates converts the bound bonds. A bond whose identity or currency no longer matches its binding is skipped and logged,
// never emitted under the binding: the series would describe another token. A bond with an unusable price is counted,
// logged and skipped; the poll fails only when every bound live bond did.
func (p *Poller) toUpdates(resp response) ([]canonical.OracleUpdate, error) {
	at, err := time.Parse(time.RFC3339Nano, resp.CalculatedAt)
	if err != nil {
		return nil, fmt.Errorf("%w: calculatedAt %q", ErrMalformedResponse, resp.CalculatedAt)
	}
	at = at.UTC().Truncate(time.Second)
	if at.After(p.now().Add(MaxClockSkew)) {
		return nil, fmt.Errorf("%w: calculatedAt %s is in the future", ErrMalformedResponse, at.Format(time.RFC3339))
	}
	logger := p.logger()
	var (
		out            []canonical.OracleUpdate
		tried, failed  int
		lastMalformErr error
	)
	for _, b := range resp.Stablebonds {
		want, bound := p.Bonds[b.Symbol]
		if !bound {
			continue
		}
		if matured(b, at) {
			obs.IssuerNAVAsOfUnix.DeleteLabelValues(SourceName, b.Symbol)
			logger.Info("etherfuse: bond past end of life; no NAV recorded", "symbol", b.Symbol, "end_of_life_at", *b.EndOfLifeAt)
			continue
		}
		tried++
		u, ok, err := p.bondUpdate(b, want, at, logger)
		if err != nil {
			failed++
			lastMalformErr = err
			external.RefuseMalformedNAV(SourceName, b.Symbol, err, logger)
			continue
		}
		if ok {
			out = append(out, u)
		}
	}
	if tried > 0 && failed == tried {
		return nil, fmt.Errorf("%w: %w", ErrEveryBondFailed, lastMalformErr)
	}
	return out, nil
}

// bondUpdate converts one bound live bond. ok is false for a bond skipped by a rule (a changed binding, the step guard);
// err is an unusable price.
func (p *Poller) bondUpdate(b bond, want Bond, at time.Time, logger *slog.Logger) (canonical.OracleUpdate, bool, error) {
	supply, onStellar := stellarSupply(b, want.Identity)
	if !onStellar || b.Currency != want.Currency {
		logger.Warn("etherfuse: bond no longer matches its binding; skipped",
			"symbol", b.Symbol, "currency", b.Currency, "bound_currency", want.Currency, "stellar_identity_found", onStellar)
		return canonical.OracleUpdate{}, false, nil
	}
	u, err := external.NAVUpdate(external.NAVRow{
		Source: SourceName, Symbol: b.Symbol, Currency: b.Currency, Value: string(b.TokenPrice),
		AsOf: at, Seed: "EF-" + b.Symbol + "-" + at.Format("20060102150405"),
	}, Decimals)
	if err != nil {
		return canonical.OracleUpdate{}, false, err
	}
	if !p.guard.Admit(u, logger) {
		return canonical.OracleUpdate{}, false, nil
	}
	p.observeAge(u)
	if f, ok := new(big.Rat).SetString(string(supply)); ok {
		v, _ := f.Float64() // i128:ok a token count exported to a gauge as a cross-check; never served or summed
		obs.IssuerNAVReportedSupply.WithLabelValues(SourceName, b.Symbol).Set(v)
	}
	return u, true, nil
}

// observeAge stamps the NAV-age gauge with [external.NAVAgeOrigin] over the bond's previous figure and this one, so a
// frozen price ages although every response carries a fresh calculatedAt.
func (p *Poller) observeAge(u canonical.OracleUpdate) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.seen == nil {
		p.seen = map[string]canonical.OracleUpdate{}
	}
	rows := []canonical.OracleUpdate{u}
	if prev, ok := p.seen[u.Asset.Code]; ok {
		rows = append(rows, prev)
	}
	since := external.NAVAgeOrigin(SourceName, rows, u.Timestamp)[u.Asset.Code]
	held := u
	held.Timestamp = since
	p.seen[u.Asset.Code] = held
	obs.IssuerNAVAsOfUnix.WithLabelValues(SourceName, u.Asset.Code).Set(float64(since.Unix()))
}

// matured reports a bond whose end of life is at or before the valuation instant; an unparseable date counts as matured.
func matured(b bond, at time.Time) bool {
	if b.EndOfLifeAt == nil || *b.EndOfLifeAt == "" {
		return false
	}
	end, err := time.Parse(time.RFC3339Nano, *b.EndOfLifeAt)
	return err != nil || !end.After(at)
}

// stellarSupply returns the bond's reported Stellar supply when its stellar tokenIdentifier is exactly identity.
func stellarSupply(b bond, identity string) (external.DecimalText, bool) {
	for _, c := range b.Blockchains {
		if c.Blockchain == "stellar" && c.Identifier == identity {
			return c.TotalSupply, true
		}
	}
	return "", false
}
