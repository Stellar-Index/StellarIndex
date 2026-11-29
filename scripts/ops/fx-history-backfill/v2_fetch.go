package main

import (
	"context"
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

// blendRowsPerRequest bounds one blend request: days × tickers stays under it.
const blendRowsPerRequest = 10000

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

func (c *chunkCache) get(ctx context.Context, name string, call func(context.Context) ([]frankfurter.Rate, error)) ([]frankfurter.Rate, error) {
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
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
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

// fetchECB reads ECB's EUR-base series over [from, to] in chunkYears pieces.
func fetchECB(ctx context.Context, v2 *frankfurter.V2, c *chunkCache, from, to time.Time, chunkYears int) ([]frankfurter.Rate, error) {
	var recs []frankfurter.Rate
	for lo := from; !lo.After(to); lo = lo.AddDate(chunkYears, 0, 0) {
		hi := earliest(lo.AddDate(chunkYears, 0, 0).AddDate(0, 0, -1), to)
		q := frankfurter.RangeQuery{From: lo, To: hi, Base: "EUR"}
		chunk, err := c.get(ctx, "ecb_"+lo.Format(time.DateOnly)+"_"+hi.Format(time.DateOnly), func(ctx context.Context) ([]frankfurter.Rate, error) {
			return v2.ProviderRates(ctx, "ECB", q)
		})
		if err != nil {
			return nil, err
		}
		recs = append(recs, chunk...)
	}
	return recs, nil
}

// fetchBlend reads the blend, with its provider entries, for tickers over [from, to] in pieces of at most [blendRowsPerRequest]
// rows.
func fetchBlend(ctx context.Context, v2 *frankfurter.V2, c *chunkCache, tickers []string, from, to time.Time) ([]frankfurter.Rate, error) {
	if len(tickers) == 0 {
		return nil, nil
	}
	days := max(1, blendRowsPerRequest/len(tickers))
	var recs []frankfurter.Rate
	for lo := from; !lo.After(to); lo = lo.AddDate(0, 0, days) {
		hi := earliest(lo.AddDate(0, 0, days-1), to)
		q := frankfurter.RangeQuery{From: lo, To: hi, Quotes: tickers, Providers: true}
		chunk, err := c.get(ctx, "blend_"+lo.Format(time.DateOnly)+"_"+hi.Format(time.DateOnly), func(ctx context.Context) ([]frankfurter.Rate, error) {
			return v2.Rates(ctx, q)
		})
		if err != nil {
			return nil, err
		}
		recs = append(recs, chunk...)
	}
	return recs, nil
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
