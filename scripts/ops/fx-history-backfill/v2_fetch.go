package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/atomicfile"
	"github.com/Stellar-Index/StellarIndex/internal/sources/external/forex"
	"github.com/Stellar-Index/StellarIndex/internal/sources/external/frankfurter"
)

// rowsPerRequest bounds one request's records; every response is checked against it.
const rowsPerRequest = 10000

// ecbMaxQuotes bounds the currencies ECB quotes on one day, which sizes its requests in calendar days.
const ecbMaxQuotes = 50

// edgeGapDays is how far an ECB range's first or last business day may sit inside the requested range (Easter: Good Friday to
// Easter Monday), and maxStepDays the longest step between its consecutive business days.
const (
	edgeGapDays = 4
	maxStepDays = 5
)

// chunkCache keeps each fetched range on disk, so an interrupted snapshot re-run fetches only the ranges it lacks, and spaces
// the requests it does make.
type chunkCache struct {
	dir     string
	spacing time.Duration
	last    time.Time
	logger  *slog.Logger
}

func newChunkCache(dir string, logger *slog.Logger) (*chunkCache, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	return &chunkCache{dir: dir, spacing: time.Second, logger: logger}, nil
}

// cacheName is the kind and range plus a hash of the whole query, so a changed ticker set, base or expansion misses the cache.
func cacheName(kind string, q frankfurter.RangeQuery) (string, error) {
	b, err := json.Marshal(q)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(append([]byte(kind+"\n"), b...))
	return fmt.Sprintf("%s_%s_%s_%x", kind, q.From.Format(time.DateOnly), q.To.Format(time.DateOnly), sum[:6]), nil
}

// get serves q from the cache, or calls and caches a response that check accepts. An empty response is returned but not
// cached, so a re-run asks again.
func (c *chunkCache) get(ctx context.Context, kind string, q frankfurter.RangeQuery, check func([]frankfurter.Rate) error,
	call func(context.Context) ([]frankfurter.Rate, error),
) ([]frankfurter.Rate, error) {
	name, err := cacheName(kind, q)
	if err != nil {
		return nil, err
	}
	path := filepath.Join(c.dir, name+".json")
	if b, err := os.ReadFile(path); err == nil { //nolint:gosec // a file this cache wrote under the operator's snapshot path
		var recs []frankfurter.Rate
		if err := json.Unmarshal(b, &recs); err == nil {
			return recs, nil
		}
	}
	if wait := c.spacing - time.Since(c.last); wait > 0 {
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return nil, ctx.Err()
		case <-t.C:
		}
	}
	recs, err := call(ctx)
	c.last = time.Now()
	if err == nil && len(recs) > 0 {
		err = check(recs)
	}
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	if len(recs) == 0 {
		return nil, nil
	}
	b, err := json.Marshal(recs)
	if err != nil {
		return nil, err
	}
	if err := atomicfile.WriteBytes(path, 0o600, b); err != nil {
		return nil, err
	}
	c.logger.Info("chunk fetched", "chunk", name, "records", len(recs))
	return recs, nil
}

// fetchECB reads ECB's EUR-base series over [from, to] in pieces of at most [rowsPerRequest] records.
func fetchECB(ctx context.Context, v2 *frankfurter.V2, c *chunkCache, from, to time.Time) ([]frankfurter.Rate, error) {
	days := rowsPerRequest / ecbMaxQuotes
	var recs []frankfurter.Rate
	for lo := from; !lo.After(to); lo = lo.AddDate(0, 0, days) {
		q := frankfurter.RangeQuery{From: lo, To: earliest(lo.AddDate(0, 0, days-1), to), Base: "EUR"}
		chunk, err := c.get(ctx, "ecb", q, func(r []frankfurter.Rate) error { return checkCoverage(q, r, edgeGapDays, maxStepDays) },
			func(ctx context.Context) ([]frankfurter.Rate, error) { return v2.ProviderRates(ctx, "ECB", q) })
		if err != nil {
			return nil, err
		}
		recs = append(recs, chunk...)
	}
	return recs, nil
}

// fetchBlend reads the blend, with its provider entries, for tickers over [from, to] in pieces of at most [rowsPerRequest]
// records.
func fetchBlend(ctx context.Context, v2 *frankfurter.V2, c *chunkCache, tickers []string, from, to time.Time) ([]frankfurter.Rate, error) {
	if len(tickers) == 0 {
		return nil, nil
	}
	days := max(1, rowsPerRequest/len(tickers))
	var recs []frankfurter.Rate
	for lo := from; !lo.After(to); lo = lo.AddDate(0, 0, days) {
		q := frankfurter.RangeQuery{From: lo, To: earliest(lo.AddDate(0, 0, days-1), to), Quotes: tickers, Providers: true}
		chunk, err := c.get(ctx, "blend", q, func(r []frankfurter.Rate) error { return checkCoverage(q, r, 0, 1) },
			func(ctx context.Context) ([]frankfurter.Rate, error) { return v2.Rates(ctx, q) })
		if err != nil {
			return nil, err
		}
		recs = append(recs, chunk...)
	}
	return recs, nil
}

// checkCoverage refuses a response that is not the whole answer to q: past [rowsPerRequest] records, a record outside the
// range, base or ticker set, a first or last date more than edge days inside the range, or a step between consecutive dates
// longer than step days. A blend (every calendar day) passes edge 0 and step 1; a quote with history inside the range must
// then also be present on its last date.
func checkCoverage(q frankfurter.RangeQuery, recs []frankfurter.Rate, edge, step int) error {
	if len(recs) > rowsPerRequest {
		return fmt.Errorf("%d records, past the %d a request may return", len(recs), rowsPerRequest)
	}
	base := q.Base
	if base == "" {
		base = "USD"
	}
	want := map[string]bool{}
	for _, t := range q.Quotes {
		want[t] = true
	}
	byDate := map[string]map[string]bool{}
	lo, hi := q.From.Format(time.DateOnly), q.To.Format(time.DateOnly)
	for _, r := range recs {
		if r.Date < lo || r.Date > hi || r.Base != base || (len(want) > 0 && !want[r.Quote]) {
			return fmt.Errorf("record %s %s/%s outside the query", r.Date, r.Base, r.Quote)
		}
		if byDate[r.Date] == nil {
			byDate[r.Date] = map[string]bool{}
		}
		byDate[r.Date][r.Quote] = true
	}
	dates := make([]string, 0, len(byDate))
	for d := range byDate {
		dates = append(dates, d)
	}
	sort.Strings(dates)
	// Bracketed by the days just outside the range, so the edge rule covers the range's first and last date.
	if err := checkSteps(append(append([]string{shiftDay(lo, -1)}, dates...), shiftDay(hi, 1)), step, edge); err != nil {
		return err
	}
	if len(want) > 0 {
		return checkLastDate(byDate, dates)
	}
	return nil
}

// checkLastDate refuses a quote with rows in the response but none on its last date.
func checkLastDate(byDate map[string]map[string]bool, dates []string) error {
	lastDate := dates[len(dates)-1]
	for _, d := range dates {
		for t := range byDate[d] {
			if !byDate[lastDate][t] {
				return fmt.Errorf("%s has rows from %s but none on the last date %s: truncated", t, d, lastDate)
			}
		}
	}
	return nil
}

// checkSteps refuses consecutive dates further apart than step days; the first and last are the edge bounds.
func checkSteps(dates []string, step, edge int) error {
	for i := 1; i < len(dates); i++ {
		a, errA := time.Parse(time.DateOnly, dates[i-1])
		b, errB := time.Parse(time.DateOnly, dates[i])
		if errA != nil || errB != nil {
			return fmt.Errorf("bad date %q or %q", dates[i-1], dates[i])
		}
		limit := step
		if i == 1 || i == len(dates)-1 {
			limit = edge + 1
		}
		if days := int(b.Sub(a).Hours() / 24); days > limit {
			return fmt.Errorf("no records between %s and %s: incomplete", dates[i-1], dates[i])
		}
	}
	return nil
}

func shiftDay(d string, n int) string {
	t, err := time.Parse(time.DateOnly, d)
	if err != nil {
		return d
	}
	return t.AddDate(0, 0, n).Format(time.DateOnly)
}

func earliest(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

// blendTickers is every ticker whose history some policy row takes from the blend request, sorted.
func blendTickers(policies []forex.SourcePolicy) []string {
	seen := map[string]bool{}
	for _, p := range policies {
		if forex.BlendHistoryTicker(p) {
			seen[p.Ticker] = true
		}
	}
	out := make([]string, 0, len(seen))
	for t := range seen {
		out = append(out, t)
	}
	sort.Strings(out)
	return out
}

// printCoverage writes each non-withheld policy ticker's first covered date, and NONE for a ticker the rows never cover.
func printCoverage(w io.Writer, rows []forex.HistoryRow, policies []forex.SourcePolicy) {
	first := map[string]string{}
	for _, r := range rows {
		if d, ok := first[r.Ticker]; !ok || r.Date < d {
			first[r.Ticker] = r.Date
		}
	}
	want := map[string]bool{}
	for _, p := range policies {
		if p.Kind != forex.PolicyWithhold {
			want[p.Ticker] = true
		}
	}
	tickers := make([]string, 0, len(want))
	for t := range want {
		tickers = append(tickers, t)
	}
	sort.Strings(tickers)
	for _, t := range tickers {
		d := first[t]
		if d == "" {
			d = "NONE"
		}
		_, _ = fmt.Fprintf(w, "%s\t%s\n", t, d)
	}
}
