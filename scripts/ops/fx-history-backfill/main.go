// scripts/ops/fx-history-backfill — one-off historical FX backfill.
//
// Fetches ECB daily reference rates from Frankfurter (frankfurter.dev)
// and writes them into the fx_quotes hypertable. Frankfurter publishes
// back to 1999-01-04 for ~32 currencies; one HTTP request returns the
// entire range, so a 25-year backfill is a single (large) JSON
// response, not 9,000 paid Massive requests.
//
// Idempotent on the (ticker, bucket) primary key — re-running on
// the same range upserts identical values.
//
// Why a separate binary not a worker hook: a 25-year backfill is a
// one-shot operator concern (we do it once on a fresh deployment),
// distinct from the forex worker's continuous ~5min refresh loop.
// Keeping it out-of-band makes progress observable on the operator's
// stderr stream instead of the API server log.
//
// Usage:
//
//	export DATABASE_URL=postgres://...
//	go run ./scripts/ops/fx-history-backfill \
//	    --years=25
//
// Flags:
//
//	--years=N              window depth (default 25 — covers ECB
//	                       inception in 1999)
//	--from=YYYY-MM-DD      override window start (overrides --years)
//	--to=YYYY-MM-DD        override window end (default and latest: the
//	                       day before the live forex worker's window,
//	                       which is today and the 7 days before it)
//	--chunk-years=N        split the fetch into N-year chunks
//	                       (default 5; reduces peak memory + lets the
//	                       operator see progress every chunk)
//	--dry-run              fetch + print row counts but skip the DB write
//	--ticker=USD,EUR,...   restrict to a subset (default: all
//	                       Frankfurter-supported currencies)
//	--series=fixings       backfill fx_fixings from Massive instead
//	                       (MASSIVE_API_KEY): hourly bars from the first
//	                       the vendor has, daily bars below it; tickers
//	                       default to every fx_quotes ticker
//	--generation=N         fixings only: write at correction generation N
//	                       (default 0, the live appender's generation)
//	--source=frankfurter-v2
//	                       re-derive fx_quotes from ECB's EUR-base series
//	                       under fx_source_policy, in two steps:
//	--snapshot-out=FILE    fetch and resolve into a CSV (reads policy only):
//	                       ECB's EUR-base series for the ECB tickers and
//	                       pegs, the blend request for the rest; fetched
//	                       ranges are cached in FILE.chunks/, so a re-run
//	                       resumes. With --dry-run, print each ticker's
//	                       first covered date (NONE when uncovered).
//	--apply=FILE           copy each row it changes to fx_quotes_archive
//	                       (run = the file's sha256), then overwrite it;
//	                       one commit per chunk or month, so re-running
//	                       the same file resumes an interrupted run.
//	                       With --dry-run, print per-ticker counts only.
//	--decompress-chunks    let --apply change compressed fx_quotes chunks
//
// The script logs one line per chunk to stderr; final summary writes
// total rows + elapsed. Exit status is non-zero if any chunk failed or the
// run was interrupted before covering the whole window.
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/sources/external/frankfurter"
	"github.com/Stellar-Index/StellarIndex/internal/storage/timescale"
)

func main() {
	os.Exit(run())
}

// run returns the process exit code so deferred cleanup (store.Close) runs
// before main calls os.Exit.
func run() int {
	cfg, logger := parseFlags()

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	if cfg.series == seriesFixings {
		return runFixingsMain(ctx, logger, cfg)
	}
	if cfg.source == sourceV2 {
		return runV2Main(ctx, logger, cfg)
	}

	client := frankfurter.NewClient()

	var store *timescale.Store
	if !cfg.dryRun {
		var err error
		store, err = openBackfillStore(ctx, cfg.dsn)
		if err != nil {
			logger.Error("open timescale", "err", err)
			return 1
		}
		defer func() { _ = store.Close() }()
	}

	logger.Info("fx-history-backfill: start",
		"source", "frankfurter",
		"from", cfg.from.Format("2006-01-02"),
		"to", cfg.to.Format("2006-01-02"),
		"chunk_years", cfg.chunkYears,
		"dry_run", cfg.dryRun)

	return runBackfill(ctx, logger, client, store, cfg).report(logger)
}

// openBackfillStore opens the timescale store and stamps a POSITIVE
// derive_generation before any write. This tool is
// a generation-guarded corrective entry point: it writes historical (ticker, bucket)
// rows with source='frankfurter-historical' over the same key the live
// forex worker owns (source='massive', generation 0). Stamping
// time.Now().Unix() makes each correction win the fx_quotes generation
// guard (`derive_generation <= EXCLUDED.derive_generation`) AND survive a
// later live gen-0 worker refresh, so an operator correction is durable —
// mirroring every other corrective tool (backfill.go:204,
// backfill_external.go:120, supply.go:173, ch_rebuild.go:162). Without this
// stamp the tool writes at generation 0 and its correction is silently
// reverted by the next daily worker refresh (last-writer-wins).
func openBackfillStore(ctx context.Context, dsn string) (*timescale.Store, error) {
	store, err := timescale.Open(ctx, dsn)
	if err != nil {
		return nil, err
	}
	store.SetDeriveGeneration(time.Now().Unix())
	return store, nil
}

// liveWindowDays is how many days before today the live forex worker rewrites on each refresh (today's rate plus its
// trailing daily bars, with a day's margin).
const liveWindowDays = 7

// quotesLiveFrom is the first day the live forex worker owns in fx_quotes. This tool writes at a positive generation, and
// the worker's generation-0 refresh never replaces such a row, so a row written on or after this day would freeze a rate
// the worker is still correcting.
func quotesLiveFrom(now time.Time) time.Time {
	return now.UTC().Truncate(24*time.Hour).AddDate(0, 0, -liveWindowDays)
}

// clampToLiveWindow pulls a quotes window's end back to the day before the live worker's window. Other series pass through
// with no live window.
func clampToLiveWindow(logger *slog.Logger, series string, to, now time.Time) (clamped, liveFrom time.Time) {
	if series != seriesQuotes {
		return to, time.Time{}
	}
	liveFrom = quotesLiveFrom(now)
	if to.Before(liveFrom) {
		return to, liveFrom
	}
	clamped = liveFrom.AddDate(0, 0, -1)
	logger.Warn("--to reaches into the live forex worker's window; stopping the day before it",
		"to", to.Format("2006-01-02"), "clamped_to", clamped.Format("2006-01-02"))
	return clamped, liveFrom
}

type backfillConfig struct {
	dsn  string
	from time.Time
	to   time.Time
	// liveFrom, when set, is the first day the quotes series must not write.
	liveFrom     time.Time
	chunkYears   int
	dryRun       bool
	tickerFilter map[string]struct{}
	series       string
	generation   int64
	source       string
	snapshotOut  string
	apply        string
	decompress   bool
}

const (
	seriesQuotes  = "quotes"
	seriesFixings = "fixings"
)

// parseFlags pulls all CLI + env config and validates it. Exits the
// process on validation failure.
func parseFlags() (backfillConfig, *slog.Logger) {
	var (
		years      int
		fromStr    string
		toStr      string
		chunkYears int
		dryRun     bool
		tickerCSV  string
		series     string
		generation int64
	)
	flag.IntVar(&years, "years", 25, "trailing window depth in years (default 25)")
	flag.StringVar(&fromStr, "from", "", "window start date YYYY-MM-DD (overrides --years)")
	flag.StringVar(&toStr, "to", "", "window end date YYYY-MM-DD (default: today UTC; quotes stop the day before the live worker's 7-day window)")
	flag.IntVar(&chunkYears, "chunk-years", 5, "split the fetch into N-year chunks (default 5)")
	flag.BoolVar(&dryRun, "dry-run", false, "skip DB writes; report row counts only")
	flag.StringVar(&tickerCSV, "ticker", "", "comma-separated ticker subset (default: all)")
	flag.StringVar(&series, "series", seriesQuotes, "quotes (Frankfurter → fx_quotes) or fixings (Massive → fx_fixings)")
	flag.Int64Var(&generation, "generation", 0, "fixings only: correction generation to write at (default 0)")
	source := flag.String("source", sourceV1, "quotes only: frankfurter (v1 blend, direct write) or frankfurter-v2 (policy re-derive)")
	snapshotOut := flag.String("snapshot-out", "", "frankfurter-v2: write the re-derived rows to this CSV; no DB write")
	apply := flag.String("apply", "", "frankfurter-v2: archive and overwrite fx_quotes from this snapshot CSV")
	decompress := flag.Bool("decompress-chunks", false, "frankfurter-v2 --apply: allow changing rows in compressed fx_quotes chunks (pauses the compression policy; each chunk is decompressed, written, recompressed)")
	flag.Parse()

	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))

	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" && !dryRun {
		logger.Error("DATABASE_URL environment variable is required (use --dry-run to skip the DB)")
		os.Exit(1)
	}

	to := time.Now().UTC().Truncate(24 * time.Hour)
	if toStr != "" {
		t, err := time.Parse("2006-01-02", toStr)
		if err != nil {
			logger.Error("invalid --to", "err", err)
			os.Exit(1)
		}
		to = t.UTC()
	}
	to, liveFrom := clampToLiveWindow(logger, series, to, time.Now())
	from := to.AddDate(-years, 0, 0)
	if fromStr != "" {
		f, err := time.Parse("2006-01-02", fromStr)
		if err != nil {
			logger.Error("invalid --from", "err", err)
			os.Exit(1)
		}
		from = f.UTC()
	}
	if !from.Before(to) {
		logger.Error("--from must be before --to", "from", from, "to", to)
		os.Exit(1)
	}
	if chunkYears < 1 {
		chunkYears = 1
	}
	if series != seriesQuotes && series != seriesFixings {
		logger.Error("invalid --series", "series", series)
		os.Exit(1)
	}
	if generation < 0 || (generation > 0 && series != seriesFixings) {
		logger.Error("--generation must be non-negative and applies to --series=fixings only")
		os.Exit(1)
	}

	tickerFilter := map[string]struct{}{}
	if tickerCSV != "" {
		for _, t := range strings.Split(tickerCSV, ",") {
			tickerFilter[strings.ToUpper(strings.TrimSpace(t))] = struct{}{}
		}
	}

	return backfillConfig{
		dsn:          dsn,
		from:         from,
		to:           to,
		liveFrom:     liveFrom,
		chunkYears:   chunkYears,
		dryRun:       dryRun,
		tickerFilter: tickerFilter,
		series:       series,
		generation:   generation,
		source:       *source,
		snapshotOut:  *snapshotOut,
		apply:        *apply,
		decompress:   *decompress,
	}, logger
}

// backfillResult summarises a run. A failed chunk or an interrupted walk
// leaves a hole in fx_quotes history, so either makes the run unsuccessful.
type backfillResult struct {
	totalRows int
	// skippedLive counts rows the upstream returned for a day the live worker owns; they are never written.
	skippedLive  int
	chunks       int
	failedChunks int
	interrupted  bool
	elapsed      time.Duration
}

// exitCode is non-zero whenever the requested window was not fully written,
// so a wrapper script or operator cannot mistake a partial backfill for done.
func (r backfillResult) exitCode() int {
	if r.failedChunks > 0 || r.interrupted {
		return 1
	}
	return 0
}

// report logs the final summary at a level matching the outcome and returns
// the exit code.
func (r backfillResult) report(logger *slog.Logger) int {
	attrs := []any{
		"chunks", r.chunks,
		"failed_chunks", r.failedChunks,
		"interrupted", r.interrupted,
		"rows", r.totalRows,
		"skipped_live_window_rows", r.skippedLive,
		"elapsed", r.elapsed,
	}
	code := r.exitCode()
	if code != 0 {
		logger.Error("fx-history-backfill: incomplete, re-run the failed ranges", attrs...)
		return code
	}
	logger.Info("fx-history-backfill: done", attrs...)
	return code
}

// wantsTicker reports whether the ticker filter, when set, admits ticker.
func (c backfillConfig) wantsTicker(ticker string) bool {
	if len(c.tickerFilter) == 0 {
		return true
	}
	_, ok := c.tickerFilter[ticker]
	return ok
}

// runBackfill walks the window in chunkYears-sized segments. Sequential,
// not parallel — Frankfurter is a free service and one operator-side
// backfill doesn't justify hammering it. Each chunk is one HTTP
// request returning every day for every currency in that window.
func runBackfill(
	ctx context.Context,
	logger *slog.Logger,
	client *frankfurter.Client,
	store *timescale.Store,
	cfg backfillConfig,
) backfillResult {
	started := time.Now()
	var res backfillResult
	chunkStart := cfg.from
	for chunkStart.Before(cfg.to) {
		if ctx.Err() != nil {
			res.interrupted = true
			break
		}
		chunkEnd := chunkStart.AddDate(cfg.chunkYears, 0, 0)
		if chunkEnd.After(cfg.to) {
			chunkEnd = cfg.to
		}
		rows, skipped, err := fetchAndPersist(ctx, client, store, chunkStart, chunkEnd, cfg)
		res.skippedLive += skipped
		if err != nil {
			res.failedChunks++
			logger.Error("chunk failed",
				"from", chunkStart.Format("2006-01-02"),
				"to", chunkEnd.Format("2006-01-02"),
				"err", err)
		} else {
			res.totalRows += rows
			logger.Info("chunk done",
				"from", chunkStart.Format("2006-01-02"),
				"to", chunkEnd.Format("2006-01-02"),
				"rows", rows)
		}
		res.chunks++
		chunkStart = chunkEnd.AddDate(0, 0, 1)
	}
	res.elapsed = time.Since(started).Round(time.Second)
	return res
}

// fetchAndPersist pulls one chunk of daily snapshots and projects each
// (date × ticker × rate) tuple into an fx_quotes row. A day on or after
// cfg.liveFrom is counted and skipped: the upstream answers a range with
// whatever days it holds, and those belong to the live worker.
func fetchAndPersist(
	ctx context.Context,
	client *frankfurter.Client,
	store *timescale.Store,
	from, to time.Time,
	cfg backfillConfig,
) (written, skippedLive int, err error) {
	days, err := client.RangeUSDRates(ctx, from, to)
	if err != nil {
		return 0, 0, err
	}
	if len(days) == 0 {
		return 0, 0, nil
	}

	rows := make([]timescale.FXQuote, 0, len(days)*16)
	for _, day := range days {
		bucket := day.Date.UTC().Truncate(24 * time.Hour)
		live := !cfg.liveFrom.IsZero() && !bucket.Before(cfg.liveFrom)
		for code, rate := range day.Rates {
			ticker := strings.ToUpper(code)
			if rate <= 0 || !cfg.wantsTicker(ticker) {
				continue
			}
			if live {
				skippedLive++
				continue
			}
			rows = append(rows, timescale.FXQuote{
				Bucket:  bucket,
				Ticker:  ticker,
				RateUSD: rate,
				Source:  "frankfurter-historical",
			})
		}
	}
	if cfg.dryRun || store == nil {
		return len(rows), skippedLive, nil
	}
	if err := store.InsertFXQuoteBatch(ctx, rows); err != nil {
		return 0, skippedLive, fmt.Errorf("insert %s..%s: %w", from.Format("2006-01-02"), to.Format("2006-01-02"), err)
	}
	return len(rows), skippedLive, nil
}
