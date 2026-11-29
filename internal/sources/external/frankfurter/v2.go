package frankfurter

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// BaseV2 is the Frankfurter v2 API root. v2 blends many central-bank providers; v1 serves ECB only.
const BaseV2 = "https://api.frankfurter.dev/v2"

// ErrRateLimited is returned (wrapped) for an HTTP 429, so a poller backs off and keeps its last row.
var ErrRateLimited = errors.New("frankfurter: rate limited")

// V2 is a client for the v2 endpoints. Every rate is kept as validated decimal text, never a float.
type V2 struct {
	c *Client
}

// NewV2 returns a [V2] pointed at [BaseV2].
func NewV2() *V2 {
	c := NewClient()
	c.base = BaseV2
	return &V2{c: c}
}

// WithBase returns a copy pointed at base, for tests against an httptest.Server.
func (v *V2) WithBase(base string) *V2 {
	return &V2{c: v.c.WithBase(base)}
}

// Rate is one v2 rate record: units of Quote per 1 Base on value date Date. For the blend, Date is
// the requested calendar day (weekends included) and each provider's ObsDate is the day it
// actually published, which can be earlier.
type Rate struct {
	Date      string
	Base      string
	Quote     string
	Rate      string
	Providers []ProviderObservation
}

// ProviderObservation is one contributor's rate inside a blended record, rebased to the record's base.
// Excluded is true when the blend left it out (outlier or peg override).
type ProviderObservation struct {
	Key      string
	ObsDate  string
	Rate     string
	Excluded bool
}

// Provider is one /v2/providers entry, reduced to the fields policy and attribution use.
type Provider struct {
	Key            string   `json:"key"`
	Name           string   `json:"name"`
	RateType       string   `json:"rate_type"`
	PivotCurrency  string   `json:"pivot_currency"`
	DataURL        string   `json:"data_url"`
	EndDate        string   `json:"end_date"`
	PublishCadence string   `json:"publish_cadence"`
	Currencies     []string `json:"currencies"`
}

// Currency is one /v2/currencies entry. Type is "currency", "metal" or "crypto".
type Currency struct {
	Code string `json:"iso_code"`
	Name string `json:"name"`
	Type string `json:"type"`
}

// RangeQuery selects a /v2/rates or provider-rates request. Zero From and To mean the latest rates.
type RangeQuery struct {
	From, To  time.Time
	Quotes    []string
	Providers bool   // expand=providers
	Base      string // "" = USD; a provider's own pivot (ECB: EUR) avoids the API's rounded rebasing
}

// Latest returns the newest USD-base blended rates for quotes (all when empty).
func (v *V2) Latest(ctx context.Context, quotes []string) ([]Rate, error) {
	return v.Rates(ctx, RangeQuery{Quotes: quotes})
}

// Rates returns USD-base blended rates for q.
func (v *V2) Rates(ctx context.Context, q RangeQuery) ([]Rate, error) {
	return v.rates(ctx, v.c.base+"/rates", q)
}

// ProviderRates returns one provider's own USD-base series (key as on /v2/providers, e.g. "ECB").
// Unlike the providers= filter on /v2/rates, the path names exactly one provider; an unknown key
// is an upstream error rather than a silently ignored filter entry.
func (v *V2) ProviderRates(ctx context.Context, key string, q RangeQuery) ([]Rate, error) {
	if !providerKey.MatchString(key) {
		return nil, fmt.Errorf("frankfurter: invalid provider key %q", key)
	}
	return v.rates(ctx, v.c.base+"/providers/"+url.PathEscape(key)+"/rates", q)
}

// Providers lists the data providers behind the blend.
func (v *V2) Providers(ctx context.Context) ([]Provider, error) {
	var out []Provider
	if err := v.getJSON(ctx, v.c.base+"/providers", &out); err != nil {
		return nil, err
	}
	return out, nil
}

// Currencies lists the current currencies, metals and crypto assets.
func (v *V2) Currencies(ctx context.Context) ([]Currency, error) {
	var out []Currency
	if err := v.getJSON(ctx, v.c.base+"/currencies", &out); err != nil {
		return nil, err
	}
	return out, nil
}

var (
	isoCode     = regexp.MustCompile(`^[A-Z0-9]{2,10}$`)
	providerKey = regexp.MustCompile(`^[A-Z][A-Z0-9]*(\.[A-Z0-9]+)?$`)
	plainDec    = regexp.MustCompile(`^[0-9]+(\.[0-9]+)?$`)
)

func (v *V2) rates(ctx context.Context, endpoint string, q RangeQuery) ([]Rate, error) {
	base := q.Base
	if base == "" {
		base = "USD"
	}
	params := url.Values{"base": {base}}
	if !q.From.IsZero() {
		params.Set("from", q.From.UTC().Format(time.DateOnly))
		params.Set("to", q.To.UTC().Format(time.DateOnly))
	}
	if len(q.Quotes) > 0 {
		params.Set("quotes", strings.Join(q.Quotes, ","))
	}
	if q.Providers {
		params.Set("expand", "providers")
	}
	var raw []struct {
		Date      string      `json:"date"`
		Base      string      `json:"base"`
		Quote     string      `json:"quote"`
		Rate      json.Number `json:"rate"`
		Providers []struct {
			Key      string      `json:"key"`
			Date     string      `json:"date"`
			Rate     json.Number `json:"rate"`
			Excluded bool        `json:"excluded"`
		} `json:"providers"`
	}
	full := endpoint + "?" + params.Encode()
	if err := v.getJSON(ctx, full, &raw); err != nil {
		return nil, err
	}
	out := make([]Rate, 0, len(raw))
	for _, r := range raw {
		// A reply in another base than asked would be silently mislabelled.
		if r.Base != base {
			return nil, fmt.Errorf("frankfurter %s: record base %q, want %s", full, r.Base, base)
		}
		rec := Rate{Date: r.Date, Base: r.Base, Quote: r.Quote}
		var err error
		if rec.Rate, err = recordFields(r.Date, r.Quote, r.Rate); err != nil {
			return nil, fmt.Errorf("frankfurter %s: %w", full, err)
		}
		for _, p := range r.Providers {
			text, err := recordFields(p.Date, r.Quote, p.Rate)
			if err != nil || !providerKey.MatchString(p.Key) {
				return nil, fmt.Errorf("frankfurter %s: provider %q: %w", full, p.Key, errors.Join(err, errors.New("invalid provider entry")))
			}
			rec.Providers = append(rec.Providers, ProviderObservation{Key: p.Key, ObsDate: p.Date, Rate: text, Excluded: p.Excluded})
		}
		out = append(out, rec)
	}
	return out, nil
}

func recordFields(date, quote string, rate json.Number) (string, error) {
	if _, err := time.Parse(time.DateOnly, date); err != nil {
		return "", fmt.Errorf("%s: bad date %q", quote, date)
	}
	if !isoCode.MatchString(quote) {
		return "", fmt.Errorf("bad quote code %q", quote)
	}
	text, err := ExactDecimal(rate.String())
	if err != nil {
		return "", fmt.Errorf("%s %s: %w", quote, date, err)
	}
	return text, nil
}

// ExactDecimal validates a JSON number as a positive rate and returns it as plain decimal text with
// the same value: a plain decimal is returned byte for byte, an exponent form is expanded exactly.
func ExactDecimal(s string) (string, error) {
	r, ok := new(big.Rat).SetString(s)
	if !ok || r.Sign() <= 0 {
		return "", fmt.Errorf("rate %q is not a positive decimal", s)
	}
	if plainDec.MatchString(s) {
		return s, nil
	}
	mant, exp, found := strings.Cut(strings.ToLower(s), "e")
	if !found || strings.HasPrefix(mant, "-") {
		return "", fmt.Errorf("rate %q is not a positive decimal", s)
	}
	var e int
	if _, err := fmt.Sscan(exp, &e); err != nil {
		return "", fmt.Errorf("rate %q: exponent: %w", s, err)
	}
	_, frac, _ := strings.Cut(mant, ".")
	return r.FloatString(max(len(frac)-e, 0)), nil
}

func (v *V2) getJSON(ctx context.Context, u string, dst any) error {
	body, err := v.c.get(ctx, u)
	if err != nil {
		return fmt.Errorf("frankfurter %s: %w", u, err)
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	if err := dec.Decode(dst); err != nil {
		return fmt.Errorf("decode %s: %w", u, err)
	}
	return nil
}

func statusError(code int) error {
	if code == http.StatusTooManyRequests {
		return fmt.Errorf("status %d: %w", code, ErrRateLimited)
	}
	return fmt.Errorf("status %d", code)
}
