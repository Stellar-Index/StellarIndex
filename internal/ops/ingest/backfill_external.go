package ingest

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/canonical"
	"github.com/Stellar-Index/StellarIndex/internal/config"
	"github.com/Stellar-Index/StellarIndex/internal/ops/opsutil"
	"github.com/Stellar-Index/StellarIndex/internal/sources/external"
	externalbinance "github.com/Stellar-Index/StellarIndex/internal/sources/external/binance"
	externalbitstamp "github.com/Stellar-Index/StellarIndex/internal/sources/external/bitstamp"
	externalcoinbase "github.com/Stellar-Index/StellarIndex/internal/sources/external/coinbase"
	externalcoingecko "github.com/Stellar-Index/StellarIndex/internal/sources/external/coingecko"
	externalkraken "github.com/Stellar-Index/StellarIndex/internal/sources/external/kraken"
	externalpoloniex "github.com/Stellar-Index/StellarIndex/internal/sources/external/poloniex"
	externalvendorcsv "github.com/Stellar-Index/StellarIndex/internal/sources/external/vendorcsv"
	"github.com/Stellar-Index/StellarIndex/internal/storage/timescale"
)

// externalInsertBudget bounds the DATABASE half of backfill-external on its own clock, so a long paced venue walk cannot leave nothing
// to write the fills it fetched.
const externalInsertBudget = 12 * time.Hour

// backfillExternal drives the Backfiller interface for one external venue; the operator passes the venue-native symbol ("XLMUSDT"
// Binance, "XLM/USD" Kraken, "xlmusd" Bitstamp, "XLM-USD" Coinbase).
//
//nolint:gocognit,gocyclo,funlen // ops-CLI subcommand: flag parsing + venue dispatch + insert-loop in one function is the most readable shape
func backfillExternal(args []string) error {
	fs := flag.NewFlagSet("backfill-external", flag.ContinueOnError)
	cfgPath := fs.String("config", "", "Path to TOML config file (required)")
	source := fs.String("source", "", "Venue: binance | kraken | bitstamp | coinbase | poloniex_via_btc | coingecko_daily | coingecko (required)")
	pairSym := fs.String("pair", "", "Venue-native symbol, e.g. XLMUSDT / XLM/USD / xlmusd / XLM-USD; coingecko takes all or BASE/QUOTE (required)")
	file := fs.String("file", "", "Owner-exported daily close CSV; only with -source coingecko_daily")
	fromStr := fs.String("from", "", "Start time, RFC 3339 (required, e.g. 2024-01-01T00:00:00Z)")
	toStr := fs.String("to", "", "End time, RFC 3339 (required, e.g. 2024-12-31T00:00:00Z)")
	granStr := fs.String("granularity", "1h", "Candle granularity as a Go duration (1m / 15m / 1h / 4h / 1d / 1w)")
	rawTrades := fs.Bool("raw-trades", false, "kraken only: walk the /Trades fills endpoint instead of /OHLC — the deep-history path (OHLC serves only the most recent 720 candles, so an older window returns none). Slower (rate-limited pagination) but reaches the pair's full history with exact per-fill prices.")
	allowOverlap := fs.Bool("allow-overlap", false, "Write even though the trades table already holds rows for this source+pair inside [-from, -to). Rows from another path (live stream, candles vs fills) carry a different tx_hash and would be counted twice; use only to re-run or resume a window this command itself wrote. A candle or -raw-trades run is still refused if the window holds a row it would not overwrite (e.g. one written at another -granularity, or candles under fills).")
	edgeRollups := fs.Bool("allow-mixed-rollups", false, "poloniex_via_btc only: write although a week or month bucket the window touches holds exchange fills. Those week and month bars then combine both kinds and name both in `sources`; a day that holds exchange fills is still refused.")
	gate := opsutil.RegisterWriteGate(fs)
	progressEvery := fs.Int("progress-every", 1000, "Print a progress line every N trades inserted")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *cfgPath == "" || *source == "" || *pairSym == "" || *fromStr == "" || *toStr == "" {
		fs.Usage()
		return fmt.Errorf("-config, -source, -pair, -from, -to all required")
	}
	gate.Banner()
	dryRun := gate.DryRun()

	from, err := time.Parse(time.RFC3339, *fromStr)
	if err != nil {
		return fmt.Errorf("parse -from %q: %w", *fromStr, err)
	}
	to, err := time.Parse(time.RFC3339, *toStr)
	if err != nil {
		return fmt.Errorf("parse -to %q: %w", *toStr, err)
	}
	if !from.Before(to) {
		return fmt.Errorf("-from %v must be before -to %v", from, to)
	}
	// An aggregator's history is oracle updates, not candles: none of the trades-path guards apply.
	if *source == externalcoingecko.SourceName {
		return backfillCoinGecko(*cfgPath, *pairSym, from, to, dryRun)
	}
	if *source == externalpoloniex.SourceName {
		if err := externalpoloniex.CheckRange(from, to); err != nil {
			return err
		}
	} else if *edgeRollups {
		return fmt.Errorf("-allow-mixed-rollups is only for -source %s", externalpoloniex.SourceName)
	}
	granularity, err := time.ParseDuration(*granStr)
	if err != nil {
		return fmt.Errorf("parse -granularity %q: %w", *granStr, err)
	}

	backfiller, pair, err := buildBackfiller(*source, *pairSym, *file)
	if err != nil {
		return err
	}
	// Before the walk, which can take a day: the probe is cheap and the
	// refusal is the common outcome for a window that reaches live data.
	if !dryRun {
		if err := checkStoredOverlap(*cfgPath, *source, pair, from, to, *allowOverlap, *edgeRollups); err != nil {
			return err
		}
	}

	fmt.Fprintf(os.Stderr, "backfill-external: source=%s pair=%s granularity=%v from=%s to=%s dry-run=%v\n",
		*source, pair.String(), granularity,
		from.Format(time.RFC3339), to.Format(time.RFC3339), dryRun)

	if *rawTrades {
		kr, ok := backfiller.(*externalkraken.Streamer)
		if !ok {
			return fmt.Errorf("-raw-trades is kraken-only (venue %q has no fills-pagination path)", *source)
		}
		return backfillKrakenRawTrades(kr, pair, from, to, dryRun, *allowOverlap, *cfgPath, *progressEvery)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()

	t0 := time.Now()
	trades, err := backfiller.Backfill(ctx, pair, from, to, granularity)
	trades, dropped := dropUnsettledCandles(trades, to, time.Now())
	if dropped > 0 {
		fmt.Fprintf(os.Stderr, "backfill-external: dropped %d candle(s) not closed by min(-to, now)\n", dropped)
	}
	resumeFrom, partial := partialFetchResume(trades, err)
	if err != nil && !partial {
		return fmt.Errorf("backfill: %w", err)
	}
	if partial {
		fmt.Fprintf(os.Stderr, "backfill-external: WARNING venue walk ended early (%v) holding %d trade(s) — writing them, then exiting non-zero. Resume with -from %s\n",
			err, len(trades), resumeFrom.UTC().Format(time.RFC3339Nano))
	}
	fmt.Fprintf(os.Stderr, "backfill-external: fetched %d trades in %v\n",
		len(trades), time.Since(t0).Round(time.Millisecond))

	if dryRun {
		summariseDryRun(trades)
		if partial {
			return partialWalkError(len(trades), resumeFrom, nil)
		}
		return nil
	}

	// The walk's context may already be expired (that is exactly the
	// case `partial` covers), so the write half runs on its own.
	insCtx, insCancel := context.WithTimeout(context.Background(), externalInsertBudget)
	defer insCancel()

	store, err := openBackfillStore(insCtx, *cfgPath)
	if err != nil {
		return err
	}
	defer func() { _ = store.Close() }()

	if err := refuseCandleRunRows(insCtx, store, *source, *pairSym, pair, from, walkedTo(to, resumeFrom, partial), granularity, trades); err != nil {
		return err
	}
	insErr := insertRefreshingCAGGs(store, os.Stderr, func(w tradeInserter) error {
		return insertBackfilledTrades(insCtx, w, trades, *progressEvery, os.Stderr, t0)
	})
	if partial {
		return partialWalkError(len(trades), resumeFrom, insErr)
	}
	return insErr
}

// openBackfillStore opens the trades store wired exactly as live ingest
// writes, so a backfilled row is derived the same way a streamed one is.
func openBackfillStore(ctx context.Context, cfgPath string) (*timescale.Store, error) {
	cfg, err := config.LoadWithEnv(cfgPath)
	if err != nil {
		return nil, err
	}
	store, err := timescale.Open(ctx, cfg.Storage.PostgresDSN)
	if err != nil {
		return nil, fmt.Errorf("storage: %w", err)
	}

	// Re-derive path (migration 0109): stamp a positive derive_generation so
	// a corrected trade re-derive UPDATEs the stored row in place
	// (usd_volume et al.) and wins over the live gen-0 value.
	store.SetDeriveGeneration(time.Now().Unix())

	// Mirror the indexer's USD-volume wiring. MUST install every tier: a
	// store missing the FX resolver computes NULL and then wins the upsert,
	// overwriting correct stored values. See InstallUSDVolumeResolution.
	if err := timescale.InstallUSDVolumeResolution(
		store,
		cfg.Trades.USDPeggedClassicAssets,
		cfg.Supply.SACWrappers,
		cfg.PricingGuard.FiatPeggedClassicAssets,
	); err != nil {
		_ = store.Close()
		return nil, err
	}
	return store, nil
}

// dropUnsettledCandles keeps only candle trades whose bar closed before min(to, now).
// Candles are stamped at their last instant (close-1s, or close-1ms for binance), so truncating the cutoff to the second makes "stamp < cutoff" mean "bar end <= cutoff".
func dropUnsettledCandles(trades []canonical.Trade, to, now time.Time) ([]canonical.Trade, int) {
	cutoff := to
	if now.Before(cutoff) {
		cutoff = now
	}
	cutoff = cutoff.Truncate(time.Second)
	kept := trades[:0]
	for _, tr := range trades {
		if tr.Timestamp.Before(cutoff) {
			kept = append(kept, tr)
		}
	}
	return kept, len(trades) - len(kept)
}

// partialFetchResume reports whether a venue walk that ended early (context expiry or ErrDepthExceeded) still returned usable fills, and the instant to resume from.
// The high-water timestamp is the cursor; inserts are idempotent (ON CONFLICT), so a re-run costs at most one duplicate page. Any other error is a real fault and must not be salvaged.
func partialFetchResume(trades []canonical.Trade, err error) (time.Time, bool) {
	if err == nil || len(trades) == 0 {
		return time.Time{}, false
	}
	if !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) &&
		!errors.Is(err, externalkraken.ErrDepthExceeded) {
		return time.Time{}, false
	}
	high := trades[0].Timestamp
	for _, tr := range trades[1:] {
		if tr.Timestamp.After(high) {
			high = tr.Timestamp
		}
	}
	return high, true
}

// partialWalkError is the non-zero exit for a salvaged run: the range was NOT covered, so it must never exit 0 or a scripted chunked
// walk cannot tell a truncated slice from a complete one.
func partialWalkError(n int, resumeFrom time.Time, insErr error) error {
	at := resumeFrom.UTC().Format(time.RFC3339Nano)
	if insErr != nil {
		return fmt.Errorf("backfill-external: venue walk ended early with %d trade(s) salvaged AND the write had faults (%w) — range incomplete, resume with -from %s -allow-overlap", n, insErr, at)
	}
	return fmt.Errorf("backfill-external: venue walk ended early — %d trade(s) salvaged but the requested range is NOT complete; resume with -from %s -allow-overlap", n, at)
}

// errBackfillOverlap marks a refused run whose window already holds rows.
var errBackfillOverlap = errors.New("backfill window overlaps stored trades")

// storedTradeProbe is the storage seam refuseStoredOverlap depends on.
type storedTradeProbe interface {
	EarliestTradeInWindow(ctx context.Context, source string, pair canonical.Pair, from, to time.Time) (time.Time, bool, error)
}

// refuseStoredOverlap refuses a window that already holds trades for (source, pair).
// Writing over live rows would double-count volume with no VWAP, outlier or divergence guard; any stored row refuses because the tool cannot tell its own rows from others, and -allow-overlap covers its own re-runs.
func refuseStoredOverlap(ctx context.Context, probe storedTradeProbe, source string, pair canonical.Pair, from, to time.Time) error {
	first, found, err := probe.EarliestTradeInWindow(ctx, source, pair, from, to)
	if err != nil {
		return fmt.Errorf("backfill-external: overlap probe: %w", err)
	}
	if !found {
		return nil
	}
	at := first.UTC().Format(time.RFC3339Nano)
	return fmt.Errorf("backfill-external: %w: %s %s already has stored rows from %s inside [-from, -to); "+
		"end the run with -to %s, or pass -allow-overlap only to re-run a window this command wrote",
		errBackfillOverlap, source, pair.String(), at, at)
}

// errBackfillMixedBuckets marks a run refused because a price rollup bucket would blend a vendor close into a VWAP.
var errBackfillMixedBuckets = errors.New("backfill window would mix VWAP and non-VWAP sources in one bucket")

// sourceSetProbe is the storage seam refuseMixedBuckets depends on.
type sourceSetProbe interface {
	TradeSourcesInWindow(ctx context.Context, pair canonical.Pair, from, to time.Time, sources []string) ([]string, error)
}

// refuseMixedBuckets keeps a vendor series and a VWAP-eligible series out of one price rollup bucket in
// either direction: a bucket's `sources` is all that tells them apart, and the rollups would blend a
// vendor close into a fill-derived VWAP. The probe covers every bucket the window touches, not the
// window itself, because the week and month rollups extend past any run boundary. With daysOnly the
// probe covers only the days the window touches: the week and month bars at its edges then hold both.
func refuseMixedBuckets(ctx context.Context, probe sourceSetProbe, source string, pair canonical.Pair, from, to time.Time, daysOnly bool) error {
	lo, hi := bucketSpan(from, to)
	if daysOnly {
		lo, hi = from.UTC().Truncate(24*time.Hour), to.UTC().Add(24*time.Hour-time.Nanosecond).Truncate(24*time.Hour)
	}
	runVWAP := external.Lookup(source).IncludeInVWAP
	stored, err := probe.TradeSourcesInWindow(ctx, pair, lo, hi, sourcesOfVWAPKind(!runVWAP))
	if err != nil {
		return fmt.Errorf("backfill-external: %w", err)
	}
	for _, other := range stored {
		if other == source || external.Lookup(other).IncludeInVWAP == runVWAP {
			continue
		}
		return fmt.Errorf("backfill-external: %w: %s %s already has %s rows in a bucket [-from, -to) touches (%s to %s); end the run at that series' bucket boundary",
			errBackfillMixedBuckets, source, pair.String(), other, lo.Format(time.RFC3339), hi.Format(time.RFC3339))
	}
	return nil
}

// sourcesOfVWAPKind is the sorted registry subset whose IncludeInVWAP equals include.
func sourcesOfVWAPKind(include bool) []string {
	var names []string
	for name, md := range external.Registry {
		if md.IncludeInVWAP == include {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names
}

// bucketSpan widens [from, to) to the coarsest price rollup buckets it touches: the Monday-aligned
// week (Timescale's time_bucket('1 week') origin is a Monday) and the calendar month, neither of
// which has a source filter.
func bucketSpan(from, to time.Time) (lo, hi time.Time) {
	last := to.UTC().Add(-time.Nanosecond)
	lo = weekFloor(from)
	if m := monthFloor(from); m.Before(lo) {
		lo = m
	}
	hi = weekFloor(last).AddDate(0, 0, 7)
	if m := monthFloor(last).AddDate(0, 1, 0); m.After(hi) {
		hi = m
	}
	return lo, hi
}

func weekFloor(t time.Time) time.Time {
	t = t.UTC()
	d := time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
	return d.AddDate(0, 0, -((int(d.Weekday()) + 6) % 7))
}

func monthFloor(t time.Time) time.Time {
	t = t.UTC()
	return time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC)
}

// preWalkProbe is the storage seam refuseStoredRows depends on.
type preWalkProbe interface {
	storedTradeProbe
	sourceSetProbe
	prices1mRetentionProbe
}

// refuseStoredRows runs the pre-walk refusals. -allow-overlap waives only the overlap check: a re-run
// of a vendor window is still a vendor window, so the mixed-bucket check always runs.
func refuseStoredRows(ctx context.Context, probe preWalkProbe, source string, pair canonical.Pair, from, to time.Time, allowOverlap, mixedRollups bool) error {
	if err := refuseArmedRetention(ctx, probe); err != nil {
		return err
	}
	if !allowOverlap {
		if err := refuseStoredOverlap(ctx, probe, source, pair, from, to); err != nil {
			return err
		}
	}
	return refuseMixedBuckets(ctx, probe, source, pair, from, to, mixedRollups)
}

// errBackfillForeignRows marks an -allow-overlap run refused because the
// window holds stored rows the run would not overwrite.
var errBackfillForeignRows = errors.New("backfill window holds rows this run would not rewrite")

// foreignTradeProbe is the storage seam refuseForeignRows depends on.
type foreignTradeProbe interface {
	TradesInWindowOutside(ctx context.Context, source string, pair canonical.Pair, from, to time.Time, keep []canonical.Trade) (int64, time.Time, error)
}

// foreignRowsError is an errBackfillForeignRows refusal: endBy is the -to that admits the run with -from unchanged, and nothing
// before bucketEnd can be written by a run starting at or after endBy's bucket open.
type foreignRowsError struct {
	msg              string
	endBy, bucketEnd time.Time
}

func (e *foreignRowsError) Error() string { return e.msg }
func (e *foreignRowsError) Unwrap() error { return errBackfillForeignRows }

// foreignRowsAdvice names the -to that admits a run starting at from, or says that none does.
func foreignRowsAdvice(from, endBy, bucketEnd time.Time) string {
	if endBy.After(from) {
		return "Keep -from and end the run with -to " + endBy.UTC().Format(time.RFC3339Nano)
	}
	return "No -to admits this -from: nothing in [" + from.UTC().Format(time.RFC3339Nano) + ", " + bucketEnd.UTC().Format(time.RFC3339Nano) +
		") can be written beside that row"
}

// refuseForeignRows bounds -allow-overlap to re-running a window this command wrote at the same granularity.
// A stored row outside the run's identities would sit beside the new rows and double the window's volume, so the write is refused.
func refuseForeignRows(ctx context.Context, probe foreignTradeProbe, source string, pair canonical.Pair, from, to time.Time, trades []canonical.Trade) error {
	n, first, err := probe.TradesInWindowOutside(ctx, source, pair, from, to, trades)
	if err != nil {
		return fmt.Errorf("backfill-external: overlap probe: %w", err)
	}
	if n == 0 {
		return nil
	}
	// A kraken row on a candle stamp may be that candle, whose volume starts at its bucket's open, so a -to between the open and
	// the stamp would be refused again by the straddling-candle probe.
	endBy, bucketEnd := first.UTC(), first.UTC().Add(time.Microsecond)
	if open, end, ok := krakenCandleBucket(first); ok && source == externalkraken.SourceName {
		endBy, bucketEnd = open, end
	}
	return &foreignRowsError{endBy: endBy, bucketEnd: bucketEnd, msg: fmt.Sprintf("backfill-external: %v: %s %s has %d stored row(s) from %s inside the walked window that this run would not overwrite "+
		"(another -granularity, candles under -raw-trades fills, the live stream, or pre-granularity candle identities); writing would count their volume twice. "+
		"Re-run the path and granularity that wrote the window. %s",
		errBackfillForeignRows, source, pair.String(), n, first.UTC().Format(time.RFC3339Nano), foreignRowsAdvice(from, endBy, bucketEnd))}
}

// refuseCandleRunRows refuses a candle write beside stored rows it would not overwrite: inside its walked window (widened to the
// first candle's open, which the pre-walk probe did not see), or, on kraken, inside a stored candle's bucket that the walk ends in.
func refuseCandleRunRows(ctx context.Context, probe foreignTradeProbe, source, symbol string, pair canonical.Pair, from, end time.Time, granularity time.Duration, trades []canonical.Trade) error {
	if err := refuseForeignRows(ctx, probe, source, pair, candleCoverStart(trades, from, granularity), end, trades); err != nil {
		return err
	}
	if source != externalkraken.SourceName {
		return nil
	}
	// A probed stamp on this run's grid may hold this run's own candle from an earlier run reaching further; its bucket starts at or
	// after end, so it covers nothing written here.
	keep := slices.Clip(trades)
	for _, g := range externalkraken.OHLCIntervals() {
		open, ok := straddlingBucket(end, g)
		if !ok || open.Add(g).Unix()%int64(granularity/time.Second) != 0 {
			continue
		}
		stamp := open.Add(g - time.Second)
		hash, err := externalkraken.CandleTxHash(symbol, stamp, granularity)
		if err != nil {
			return fmt.Errorf("backfill-external: %w", err)
		}
		keep = append(keep, canonical.Trade{TxHash: hash, Timestamp: stamp})
	}
	return refuseStraddlingCandles(ctx, probe, source, pair, from, end, keep)
}

// candleCoverStart is where the volume of the run's candles begins: a candle stamped at or after from may have opened before it.
// Candles are stamped at their last second or millisecond, so the next whole second is the close.
func candleCoverStart(trades []canonical.Trade, from time.Time, granularity time.Duration) time.Time {
	start := from
	for _, tr := range trades {
		if open := tr.Timestamp.Add(time.Second).Truncate(time.Second).Add(-granularity); open.Before(start) {
			start = open
		}
	}
	return start
}

// krakenCandleBucket is the earliest-opening kraken candle bucket whose stamp is ts, if ts is a candle stamp at all.
func krakenCandleBucket(ts time.Time) (open, end time.Time, ok bool) {
	if !ts.Equal(ts.Truncate(time.Second)) {
		return time.Time{}, time.Time{}, false
	}
	end = ts.UTC().Add(time.Second)
	for _, g := range slices.Backward(externalkraken.OHLCIntervals()) {
		if end.Unix()%int64(g/time.Second) == 0 {
			return end.Add(-g), end, true
		}
	}
	return time.Time{}, time.Time{}, false
}

// refuseStraddlingCandles refuses rows written from from up to at when a stored kraken candle's bucket contains at: the candle is
// stamped at or after at, so no probe bounded by at sees it, yet its volume covers those rows. Only each grain's one candidate stamp
// is probed, so stored fills elsewhere past at (the run's own, or the live stream's) are not mistaken for candles.
func refuseStraddlingCandles(ctx context.Context, probe foreignTradeProbe, source string, pair canonical.Pair, from, at time.Time, keep []canonical.Trade) error {
	// Coarsest first: the first stored candle found then has the earliest open, so the -to it names is not refused by a coarser one.
	for _, g := range slices.Backward(externalkraken.OHLCIntervals()) {
		open, ok := straddlingBucket(at, g)
		if !ok {
			continue
		}
		stamp := open.Add(g - time.Second)
		n, _, err := probe.TradesInWindowOutside(ctx, source, pair, stamp, stamp.Add(time.Microsecond), keep)
		if err != nil {
			return fmt.Errorf("backfill-external: overlap probe: %w", err)
		}
		if n > 0 {
			return &foreignRowsError{endBy: open, bucketEnd: open.Add(g), msg: fmt.Sprintf("backfill-external: %v: %s %s has a stored row at %s, the stamp of a %v candle opened at %s whose volume covers rows this run would write up to %s; "+
				"writing would count that volume twice. %s",
				errBackfillForeignRows, source, pair.String(), stamp.Format(time.RFC3339), g, open.Format(time.RFC3339), at.UTC().Format(time.RFC3339Nano), foreignRowsAdvice(from, open, open.Add(g)))}
		}
	}
	return nil
}

// straddlingBucket is the open of the epoch-aligned g bucket holding the instant before at, if that bucket ends after at.
func straddlingBucket(at time.Time, g time.Duration) (time.Time, bool) {
	secs := int64(g / time.Second)
	open := time.Unix(at.UTC().Add(-time.Nanosecond).Unix()/secs*secs, 0).UTC()
	return open, open.Add(g).After(at)
}

// walkedTo is the exclusive end of the range a walk covered: the requested -to, or the end of the high-water candle of an
// early-ended walk (stamped at its last second or millisecond).
func walkedTo(to, resumeFrom time.Time, partial bool) time.Time {
	if partial && resumeFrom.Before(to) {
		return resumeFrom.Truncate(time.Second).Add(time.Second)
	}
	return to
}

// checkStoredOverlap runs refuseStoredRows against the configured store.
func checkStoredOverlap(cfgPath, source string, pair canonical.Pair, from, to time.Time, allowOverlap, mixedRollups bool) error {
	cfg, err := config.LoadWithEnv(cfgPath)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	store, err := timescale.Open(ctx, cfg.Storage.PostgresDSN)
	if err != nil {
		return fmt.Errorf("storage: %w", err)
	}
	defer func() { _ = store.Close() }()
	return refuseStoredRows(ctx, store, source, pair, from, to, allowOverlap, mixedRollups)
}

// windowPlan slices a fills walk into bounded spans of venue history.
type windowPlan struct {
	size time.Duration // history held in memory at once, and the checkpoint grain
	// overlap is re-fetched ahead of each window so a boundary fill survives an inclusive or exclusive `since` cursor; duplicates are
	// dropped by trade identity before the write.
	overlap time.Duration
	// pace spaces windows apart: the venue walker paces only between its
	// own pages, so back-to-back windows would otherwise burst requests.
	pace time.Duration
}

// krakenRawWindows bounds a -raw-trades run to one day of fills in memory: a pair's deep history (~10^7 fills) held whole is killed by
// the memory cap. pace mirrors kraken's tradesRateLimit.
var krakenRawWindows = windowPlan{size: 24 * time.Hour, overlap: time.Second, pace: 1100 * time.Millisecond}

type (
	windowFetch func(ctx context.Context, from, to time.Time) ([]canonical.Trade, error)
	windowSink  func(trades []canonical.Trade) error
)

// backfillKrakenRawTrades walks kraken fills one window at a time, writing each before fetching the next, so memory is bounded by a
// window.
func backfillKrakenRawTrades(kr *externalkraken.Streamer, pair canonical.Pair, from, to time.Time, dryRun, allowOverlap bool, cfgPath string, progressEvery int) error {
	// Deep pagination is slow by design (venue rate limit), so the walk
	// gets a day rather than the 30-minute candle budget.
	ctx, cancel := context.WithTimeout(context.Background(), 24*time.Hour)
	defer cancel()
	fetch := func(ctx context.Context, f, t time.Time) ([]canonical.Trade, error) {
		return kr.BackfillTrades(ctx, pair, f, t)
	}

	if dryRun {
		var sum dryRunSummary
		err := walkWindowed(ctx, krakenRawWindows, from, to, fetch, func(trades []canonical.Trade) error {
			sum.add(trades)
			return nil
		}, os.Stderr)
		sum.print()
		return err
	}

	openCtx, openCancel := context.WithTimeout(context.Background(), time.Minute)
	defer openCancel()
	store, err := openBackfillStore(openCtx, cfgPath)
	if err != nil {
		return err
	}
	defer func() { _ = store.Close() }()

	return walkRawTrades(ctx, store, krakenRawWindows, fetch, pair, from, to, allowOverlap, progressEvery, os.Stderr)
}

// rawTradesStore is the store surface a -raw-trades walk writes through.
type rawTradesStore interface {
	backfillTradeStore
	foreignTradeProbe
}

// walkRawTrades refuses a -to inside a stored candle's bucket before the walk, then writes the fills window by window.
func walkRawTrades(ctx context.Context, store rawTradesStore, plan windowPlan, fetch windowFetch, pair canonical.Pair, from, to time.Time, allowOverlap bool, progressEvery int, log io.Writer) error {
	probeCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	err := refuseStraddlingCandles(probeCtx, store, externalkraken.SourceName, pair, from, to, nil)
	cancel()
	if err != nil {
		return err
	}
	t0 := time.Now()
	fetch = refusingForeignFetch(fetch, store, externalkraken.SourceName, pair, allowOverlap)
	return insertRefreshingCAGGs(store, log, func(w tradeInserter) error { //nolint:contextcheck // the refresh must run after the walk's ctx expires; see insertRefreshingCAGGs
		return walkWindowed(ctx, plan, from, to, fetch, func(trades []canonical.Trade) error {
			insCtx, insCancel := context.WithTimeout(context.WithoutCancel(ctx), externalInsertBudget)
			defer insCancel()
			return insertBackfilledTrades(insCtx, w, trades, progressEvery, log, t0)
		}, log)
	})
}

// refusingForeignFetch bounds an -allow-overlap fills walk as refuseForeignRows bounds a candle run: each fetched window is probed
// against everything the fetch returned (overlap included) before any of it is written, and a refusal stops the walk there.
func refusingForeignFetch(fetch windowFetch, probe foreignTradeProbe, source string, pair canonical.Pair, allowOverlap bool) windowFetch {
	if !allowOverlap {
		return fetch
	}
	return func(ctx context.Context, from, to time.Time) ([]canonical.Trade, error) {
		trades, err := fetch(ctx, from, to)
		if err != nil {
			return nil, err
		}
		probeCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		defer cancel()
		if err := refuseForeignRows(probeCtx, probe, source, pair, from, to, trades); err != nil {
			return nil, err
		}
		// The next window's probe would see a candle straddling this window's end only after these fills are written.
		if err := refuseStraddlingCandles(probeCtx, probe, source, pair, from, to, trades); err != nil {
			return nil, err
		}
		return trades, nil
	}
}

// walkWindowed fetches [from, to) window by window, handing each to sink before the next.
// The stopping window's partial fills are discarded (writing them would trip refuseStoredOverlap on resume). A per-row write fault keeps the exit non-zero without stopping; an infra write fault stops the walk.
func walkWindowed(ctx context.Context, plan windowPlan, from, to time.Time, fetch windowFetch, sink windowSink, log io.Writer) error {
	var (
		written int
		faults  []error
		seen    map[string]struct{}
	)
	for start := from; start.Before(to); {
		end, fetchFrom := windowBounds(plan, from, to, start)
		if start.After(from) {
			if err := waitPace(ctx, plan.pace); err != nil {
				return windowStopError(start, end, written, append(faults, err))
			}
		}
		trades, err := fetch(ctx, fetchFrom, end)
		if err != nil {
			return windowStopError(start, end, written, append(faults, err))
		}
		trades, seen = dropSeen(trades, seen, end.Add(-plan.overlap))
		if len(trades) > 0 {
			if err := sink(trades); err != nil {
				if timescale.IsInfraError(err) {
					return windowStopError(start, end, written, append(faults, err))
				}
				faults = append(faults, err)
			}
		}
		written += len(trades)
		_, _ = fmt.Fprintf(log, "backfill-external: window %s -> %s done, %d trade(s) so far — checkpoint: resume with -from %s\n",
			start.UTC().Format(time.RFC3339), end.UTC().Format(time.RFC3339), written, end.UTC().Format(time.RFC3339Nano))
		start = end
	}
	return errors.Join(faults...)
}

// windowBounds returns the window starting at start, clamped to to, and
// the fetch start that re-reads plan.overlap before it, clamped to from.
func windowBounds(plan windowPlan, from, to, start time.Time) (end, fetchFrom time.Time) {
	end = start.Add(plan.size)
	if end.After(to) {
		end = to
	}
	fetchFrom = start.Add(-plan.overlap)
	if fetchFrom.Before(from) {
		fetchFrom = from
	}
	return end, fetchFrom
}

// dropSeen removes trades the previous window's overlap already handed to the sink and returns identities at or after tailFrom that the
// next overlap may repeat.
func dropSeen(trades []canonical.Trade, seen map[string]struct{}, tailFrom time.Time) ([]canonical.Trade, map[string]struct{}) {
	next := make(map[string]struct{})
	kept := trades[:0]
	for _, tr := range trades {
		if _, dup := seen[tr.TxHash]; dup {
			continue
		}
		kept = append(kept, tr)
		if !tr.Timestamp.Before(tailFrom) {
			next[tr.TxHash] = struct{}{}
		}
	}
	return kept, next
}

func waitPace(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// windowStopError is the non-zero exit of a windowed walk that did not reach -to; it carries every cause (errors.Is sees each) and the
// resume point, the window start, before which everything is written.
func windowStopError(start, end time.Time, written int, causes []error) error {
	cause := errors.Join(causes...)
	next := "resume with -from " + start.UTC().Format(time.RFC3339Nano)
	// A foreign-row refusal repeats on the same range, so name the end that admits it, or say that none does.
	if fe := (*foreignRowsError)(nil); errors.As(cause, &fe) {
		if fe.endBy.After(start) {
			next += " -to " + fe.endBy.UTC().Format(time.RFC3339Nano)
		} else {
			next = "nothing in [" + start.UTC().Format(time.RFC3339Nano) + ", " + fe.bucketEnd.UTC().Format(time.RFC3339Nano) + ") can be written as fills"
		}
	}
	return fmt.Errorf("backfill-external: walk stopped in window %s -> %s with %d trade(s) written — range incomplete, %s: %w",
		start.UTC().Format(time.RFC3339), end.UTC().Format(time.RFC3339), written, next, cause)
}

// tradeInserter is the storage seam for insertBackfilledTrades, so its failure policy (infra-abort vs data-fault-skip, non-zero exit on
// any drop) is unit-testable with a fake.
type tradeInserter interface {
	InsertTrade(ctx context.Context, t canonical.Trade) error
	BatchInsertTrades(ctx context.Context, trades []canonical.Trade) error
}

// backfillTradeStore is the trades store plus the refresh surface [refreshBackfilledTradesCAGGs] needs.
type backfillTradeStore interface {
	tradeInserter
	planStepRefresher
}

// insertRefreshingCAGGs runs insert, then refreshes the trades continuous aggregates over every row it handed the store: their
// policies reach back only a bounded offset, and off-chain rows carry ledger 0, so trades-cagg-refresh cannot find them by ledger.
// The window is printed first so an interrupted refresh is visible.
func insertRefreshingCAGGs(store backfillTradeStore, log io.Writer, insert func(tradeInserter) error) error {
	rec := &spanRecorder{tradeInserter: store}
	insErr := insert(rec)
	if !rec.seen {
		return insErr
	}
	_, _ = fmt.Fprintf(log, "backfill-external: refreshing trades continuous aggregates over [%s, %s]; if it fails or is interrupted, %s\n",
		rec.from.UTC().Format(time.RFC3339), rec.to.UTC().Format(time.RFC3339), backfillRefreshRecovery)
	ctx, cancel := context.WithTimeout(context.Background(), externalInsertBudget)
	defer cancel()
	plan := timescale.PlanCAGGRefresh(timescale.TradesCAGGs, func(c timescale.CAGGSpec) (time.Time, time.Time) {
		return timescale.PadRefreshWindow(rec.from, rec.to, c.MinWindow)
	})
	if err := runCAGGRefreshPlan(ctx, slog.New(slog.NewTextHandler(log, nil)), store, plan); err != nil {
		return errors.Join(insErr, fmt.Errorf("backfill-external: %w; %s", err, backfillRefreshRecovery))
	}
	return insErr
}

// backfillRefreshRecovery is the retry for a failed post-write refresh. A plain re-run is refused by the overlap check, because
// the rows this run wrote are now stored; -allow-overlap re-writes the same identities (idempotent) and refreshes again.
const backfillRefreshRecovery = "re-run this command with -allow-overlap (the rows are already written and re-inserting them is idempotent)"

// prices1mRetentionProbe is the storage seam refuseArmedRetention depends on.
type prices1mRetentionProbe interface {
	Prices1mRetentionArmed(ctx context.Context) (bool, error)
}

// refuseArmedRetention refuses a write before the walk while prices_1m's retention policy is armed: the post-write refresh would
// then refuse every view built on prices_1m, leaving the written rows' twap rungs unmaterialised after hours of fetching.
func refuseArmedRetention(ctx context.Context, probe prices1mRetentionProbe) error {
	armed, err := probe.Prices1mRetentionArmed(ctx)
	if err != nil {
		return fmt.Errorf("backfill-external: read prices_1m retention state: %w", err)
	}
	if armed {
		return errors.New("backfill-external: refused: prices_1m's retention policy is armed, so the post-write refresh of the " +
			"aggregates built on it would be refused; disarm it as migrations/0156_prices_1m_retention.up.sql states, confirm, and re-run")
	}
	return nil
}

// spanRecorder passes writes through and keeps the time hull of every trade offered, written or not: a failed batch may have
// committed nothing, and refreshing a window with no new rows is harmless.
type spanRecorder struct {
	tradeInserter
	seen     bool
	from, to time.Time
}

func (s *spanRecorder) observe(trades []canonical.Trade) {
	for _, t := range trades {
		if !s.seen || t.Timestamp.Before(s.from) {
			s.from = t.Timestamp
		}
		if !s.seen || t.Timestamp.After(s.to) {
			s.to = t.Timestamp
		}
		s.seen = true
	}
}

func (s *spanRecorder) BatchInsertTrades(ctx context.Context, trades []canonical.Trade) error {
	s.observe(trades)
	return s.tradeInserter.BatchInsertTrades(ctx, trades)
}

func (s *spanRecorder) InsertTrade(ctx context.Context, t canonical.Trade) error {
	s.observe([]canonical.Trade{t})
	return s.tradeInserter.InsertTrade(ctx, t)
}

// backfillInsertChunk is the rows per BatchInsertTrades call: well under the
// store's one-statement cap, so a chunk commits or fails as a whole.
const backfillInsertChunk = 1000

type insertTally struct{ inserted, skipped int }

// insertBackfilledTrades is the DB-seamed core of the insert loop.
// An infra fault aborts immediately (it hits every insert, so counting skips would misreport an outage as data faults); a per-row fault is skipped and logged, but any skip returns non-nil because a dropped row has no dead-letter.
func insertBackfilledTrades(ctx context.Context, store tradeInserter, trades []canonical.Trade, progressEvery int, log io.Writer, t0 time.Time) error {
	var n insertTally
	for start := 0; start < len(trades); start += backfillInsertChunk {
		end := min(start+backfillInsertChunk, len(trades))
		before := n.inserted
		if err := insertBackfillChunk(ctx, store, trades, start, end, &n, log); err != nil {
			return err
		}
		if progressEvery > 0 && n.inserted/progressEvery > before/progressEvery {
			_, _ = fmt.Fprintf(log, "  ... %d inserted, %d skipped\n", n.inserted, n.skipped)
		}
	}
	_, _ = fmt.Fprintf(log, "backfill-external: done — %d inserted, %d skipped in %v\n",
		n.inserted, n.skipped, time.Since(t0).Round(time.Millisecond))
	return opsutil.RunOutcome{
		Verb: "backfill-external", Noun: "trade",
		Attempted: len(trades), Written: n.inserted, Failed: n.skipped,
	}.Err()
}

// insertBackfillChunk writes trades[start:end] in one batch. Rows Validate rejects go through InsertTrade
// because BatchInsertTrades drops them silently; a non-infra batch fault is retried row by row (inserts are idempotent).
func insertBackfillChunk(ctx context.Context, store tradeInserter, trades []canonical.Trade, start, end int, n *insertTally, log io.Writer) error {
	valid := make([]canonical.Trade, 0, end-start)
	var rowByRow []int
	for i := start; i < end; i++ {
		if trades[i].Validate() != nil {
			rowByRow = append(rowByRow, i)
			continue
		}
		valid = append(valid, trades[i])
	}
	if len(valid) > 0 {
		err := store.BatchInsertTrades(ctx, valid)
		switch {
		case err == nil:
			n.inserted += len(valid)
		case timescale.IsInfraError(err):
			return infraAbortError(trades, start, *n, err)
		default:
			_, _ = fmt.Fprintf(log, "insert batch of trades %d-%d failed, isolating row by row: %v\n", start, end-1, err)
			rowByRow = rowByRow[:0]
			for i := start; i < end; i++ {
				rowByRow = append(rowByRow, i)
			}
		}
	}
	for _, i := range rowByRow {
		if err := store.InsertTrade(ctx, trades[i]); err != nil {
			if timescale.IsInfraError(err) {
				return infraAbortError(trades, i, *n, err)
			}
			n.skipped++
			_, _ = fmt.Fprintf(log, "insert trade %d (%s): %v\n", i, trades[i].TxHash, err)
			continue
		}
		n.inserted++
	}
	return nil
}

func infraAbortError(trades []canonical.Trade, i int, n insertTally, err error) error {
	return fmt.Errorf("backfill-external: aborting at trade %d/%d (%s) after infra fault — %d inserted, %d skipped so far, %d not attempted: %w",
		i, len(trades), trades[i].TxHash, n.inserted, n.skipped, len(trades)-i, err)
}

// buildBackfiller maps the -source flag to the venue's Backfiller, resolving the venue-native symbol via DefaultPairs; unknown sources or pairs return a clear error.
func buildBackfiller(source, symbol, file string) (external.Backfiller, canonical.Pair, error) {
	if file != "" && source != externalvendorcsv.SourceName {
		return nil, canonical.Pair{}, fmt.Errorf("-file applies only to -source %s", externalvendorcsv.SourceName)
	}
	switch source {
	case externalbinance.SourceName:
		pm, err := externalbinance.DefaultPairs()
		if err != nil {
			return nil, canonical.Pair{}, fmt.Errorf("binance pairs: %w", err)
		}
		pair, ok := pm[symbol]
		if !ok {
			return nil, canonical.Pair{}, unknownPairError(source, symbol, pm)
		}
		return externalbinance.NewStreamer(pm), pair, nil
	case externalkraken.SourceName:
		pm, err := externalkraken.DefaultPairs()
		if err != nil {
			return nil, canonical.Pair{}, fmt.Errorf("kraken pairs: %w", err)
		}
		pair, ok := pm[symbol]
		if !ok {
			return nil, canonical.Pair{}, unknownPairError(source, symbol, pm)
		}
		return externalkraken.NewStreamer(pm), pair, nil
	case externalbitstamp.SourceName:
		pm, err := externalbitstamp.DefaultPairs()
		if err != nil {
			return nil, canonical.Pair{}, fmt.Errorf("bitstamp pairs: %w", err)
		}
		pair, ok := pm[symbol]
		if !ok {
			return nil, canonical.Pair{}, unknownPairError(source, symbol, pm)
		}
		return externalbitstamp.NewStreamer(pm), pair, nil
	case externalcoinbase.SourceName:
		pm, err := externalcoinbase.DefaultPairs()
		if err != nil {
			return nil, canonical.Pair{}, fmt.Errorf("coinbase pairs: %w", err)
		}
		pair, ok := pm[symbol]
		if !ok {
			return nil, canonical.Pair{}, unknownPairError(source, symbol, pm)
		}
		return externalcoinbase.NewStreamer(pm), pair, nil
	case externalpoloniex.SourceName:
		return buildPoloniexBackfiller(symbol)
	case externalvendorcsv.SourceName:
		return buildVendorCSVBackfiller(symbol, file)
	}
	return nil, canonical.Pair{}, fmt.Errorf("unknown -source %q (supported: binance, kraken, bitstamp, coinbase, poloniex_via_btc, coingecko_daily)", source)
}

// buildPoloniexBackfiller wires the XLM/BTC x BTC/USD derivation. The BTC
// leg is Bitstamp's daily BTC/USD, which reaches back before 2015.
func buildPoloniexBackfiller(symbol string) (external.Backfiller, canonical.Pair, error) {
	xlm, err := canonical.NewCryptoAsset("XLM")
	if err != nil {
		return nil, canonical.Pair{}, err
	}
	usd, err := canonical.NewFiatAsset("USD")
	if err != nil {
		return nil, canonical.Pair{}, err
	}
	pair, err := canonical.NewPair(xlm, usd)
	if err != nil {
		return nil, canonical.Pair{}, err
	}
	if symbol != "XLM/USD" {
		return nil, canonical.Pair{}, fmt.Errorf("-source %s supports only -pair XLM/USD, got %q", externalpoloniex.SourceName, symbol)
	}
	pm, err := externalbitstamp.DefaultPairs()
	if err != nil {
		return nil, canonical.Pair{}, fmt.Errorf("bitstamp pairs: %w", err)
	}
	btcPair, ok := pm["btcusd"]
	if !ok {
		return nil, canonical.Pair{}, unknownPairError(externalbitstamp.SourceName, "btcusd", pm)
	}
	return &externalpoloniex.Backfiller{BTCLeg: externalbitstamp.NewStreamer(pm), BTCPair: btcPair}, pair, nil
}

// buildVendorCSVBackfiller wires the owner-exported close file behind the one pair it carries.
func buildVendorCSVBackfiller(symbol, file string) (external.Backfiller, canonical.Pair, error) {
	if file == "" {
		return nil, canonical.Pair{}, fmt.Errorf("-source %s requires -file", externalvendorcsv.SourceName)
	}
	if symbol != "XLM/USD" {
		return nil, canonical.Pair{}, fmt.Errorf("-source %s supports only -pair XLM/USD, got %q", externalvendorcsv.SourceName, symbol)
	}
	xlm, err := canonical.NewCryptoAsset("XLM")
	if err != nil {
		return nil, canonical.Pair{}, err
	}
	usd, err := canonical.NewFiatAsset("USD")
	if err != nil {
		return nil, canonical.Pair{}, err
	}
	pair, err := canonical.NewPair(xlm, usd)
	if err != nil {
		return nil, canonical.Pair{}, err
	}
	return &externalvendorcsv.Backfiller{Path: file}, pair, nil
}

// unknownPairError prints the configured set so the operator can
// see the venue-specific symbol format without consulting docs.
func unknownPairError(source, want string, pm map[string]canonical.Pair) error {
	keys := make([]string, 0, len(pm))
	for k := range pm {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return fmt.Errorf("pair %q not in %s DefaultPairs — known symbols: %v", want, source, keys)
}

// summariseDryRun prints first/last trade timestamps, count and per-pair volume so the operator can sanity-check a range before a large
// insert.
func summariseDryRun(trades []canonical.Trade) {
	var sum dryRunSummary
	sum.add(trades)
	sum.print()
}

// dryRunSummary accumulates the dry-run view incrementally so a windowed
// walk can report on its whole range without holding it.
type dryRunSummary struct {
	count                 int
	first, last           canonical.Trade
	totalBase, totalQuote float64
}

func (s *dryRunSummary) add(trades []canonical.Trade) {
	for _, t := range trades {
		if s.count == 0 {
			s.first = t
		}
		s.last = t
		s.count++
		// Convert 10^8-scaled Amount to float for display. Precision
		// loss here is fine — it's a dry-run summary, not a computed
		// price.
		s.totalBase += amountToFloat(t.BaseAmount, 8)
		s.totalQuote += amountToFloat(t.QuoteAmount, 8)
	}
}

func (s *dryRunSummary) print() {
	if s.count == 0 {
		fmt.Println("(no trades in range)")
		return
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(w, "FIELD\tVALUE")
	_, _ = fmt.Fprintf(w, "trade count\t%d\n", s.count)
	_, _ = fmt.Fprintf(w, "first ts\t%s\n", s.first.Timestamp.Format(time.RFC3339))
	_, _ = fmt.Fprintf(w, "last  ts\t%s\n", s.last.Timestamp.Format(time.RFC3339))
	_, _ = fmt.Fprintf(w, "pair\t%s\n", s.first.Pair.String())
	_, _ = fmt.Fprintf(w, "total base volume\t%.8f\n", s.totalBase)
	_, _ = fmt.Fprintf(w, "total quote volume\t%.8f\n", s.totalQuote)
	if s.totalBase > 0 {
		_, _ = fmt.Fprintf(w, "vwap (quote/base)\t%.8f\n", s.totalQuote/s.totalBase)
	}
	_ = w.Flush()
}

// amountToFloat converts a canonical.Amount at the given decimal scale to float64 for display only; lossy, never for storage.
func amountToFloat(a canonical.Amount, decimals int) float64 {
	bi := a.BigInt()
	if bi == nil {
		return 0
	}
	// Build "INT.FRAC" then parse via strconv.
	s := bi.String()
	neg := false
	if len(s) > 0 && s[0] == '-' {
		neg = true
		s = s[1:]
	}
	if len(s) <= decimals {
		s = strings.Repeat("0", decimals-len(s)+1) + s
	}
	cut := len(s) - decimals
	formatted := s[:cut] + "." + s[cut:]
	if neg {
		formatted = "-" + formatted
	}
	f, _ := strconv.ParseFloat(formatted, 64)
	return f
}

// ─── verify-decoders ─────────────────────────────────────────────
