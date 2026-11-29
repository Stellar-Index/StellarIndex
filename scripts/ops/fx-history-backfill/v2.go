package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/csv"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"sort"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/domain"
	"github.com/Stellar-Index/StellarIndex/internal/sources/external/forex"
	"github.com/Stellar-Index/StellarIndex/internal/sources/external/frankfurter"
	"github.com/Stellar-Index/StellarIndex/internal/storage/timescale"
)

const (
	sourceV1 = "frankfurter"
	sourceV2 = "frankfurter-v2"
)

var snapshotHeader = []string{"date", "ticker", "rate_usd", "source"}

// runV2Main runs exactly one of the two re-derive steps.
func runV2Main(ctx context.Context, logger *slog.Logger, cfg backfillConfig) int {
	if (cfg.snapshotOut == "") == (cfg.apply == "") {
		logger.Error("--source=frankfurter-v2 takes exactly one of --snapshot-out or --apply")
		return 1
	}
	store, err := openBackfillStore(ctx, cfg.dsn)
	if err != nil {
		logger.Error("open timescale", "err", err)
		return 1
	}
	defer func() { _ = store.Close() }()
	if cfg.snapshotOut != "" {
		var rows []domain.FXSourcePolicy
		if rows, err = store.FXSourcePolicies(ctx); err == nil {
			err = snapshotV2(ctx, logger, frankfurter.NewV2(), forex.PoliciesFromRows(rows), cfg, os.Stdout)
		}
	} else {
		err = applyV2(ctx, logger, store, cfg.apply, quotesLiveFrom(time.Now()),
			applyOptions{dryRun: cfg.dryRun, decompress: cfg.decompress, out: os.Stdout})
	}
	if err != nil {
		logger.Error("fx-history-backfill frankfurter-v2", "err", err)
		return 1
	}
	return 0
}

// snapshotV2 resolves history under the policy: ECB's EUR-base series for the ECB tickers and pegs, the blend request (with its
// provider entries) for the rest. Each fetched range is cached beside the snapshot, so a re-run resumes. With dryRun it prints
// each ticker's first covered date instead of writing the snapshot.
func snapshotV2(ctx context.Context, logger *slog.Logger, v2 *frankfurter.V2, policies []forex.SourcePolicy, cfg backfillConfig, out io.Writer) error {
	cache, err := newChunkCache(cfg.snapshotOut+".chunks", logger)
	if err != nil {
		return err
	}
	ecb, err := fetchECB(ctx, v2, cache, cfg.from, cfg.to, cfg.chunkYears)
	if err != nil {
		return err
	}
	blend, err := fetchBlend(ctx, v2, cache, blendTickers(policies), cfg.from, cfg.to)
	if err != nil {
		return err
	}
	var rows []forex.HistoryRow
	for _, r := range append(forex.HistoryFromECB(ecb, policies), forex.HistoryFromBlend(blend, policies)...) {
		if cfg.wantsTicker(r.Ticker) {
			rows = append(rows, r)
		}
	}
	if cfg.dryRun {
		printCoverage(out, rows, policies)
		return nil
	}
	var buf bytes.Buffer
	w := csv.NewWriter(&buf)
	_ = w.Write(snapshotHeader)
	for _, r := range rows {
		_ = w.Write([]string{r.Date, r.Ticker, r.Rate, r.Source})
	}
	w.Flush()
	if err := w.Error(); err != nil {
		return err
	}
	if err := os.WriteFile(cfg.snapshotOut, buf.Bytes(), 0o600); err != nil {
		return err
	}
	logger.Info("snapshot written", "file", cfg.snapshotOut, "rows", len(rows), "run", snapshotRun(buf.Bytes()))
	return nil
}

func snapshotRun(b []byte) string {
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// applyV2 writes (or with dryRun plans) a snapshot through [timescale.Store.RederiveFXQuotes]; a row on or after liveFrom
// belongs to the live worker and refuses the whole file.
func applyV2(ctx context.Context, logger *slog.Logger, store *timescale.Store, path string, liveFrom time.Time, o applyOptions) error {
	b, err := os.ReadFile(path) //nolint:gosec // the operator names the snapshot file to apply
	if err != nil {
		return err
	}
	rows, err := readSnapshot(b, liveFrom)
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	run := snapshotRun(b)
	var counts map[string]timescale.FXRederiveCounts
	if o.dryRun {
		counts, err = store.PlanFXRederive(ctx, run, rows)
	} else {
		counts, err = store.RederiveFXQuotes(ctx, timescale.FXRederiveOptions{Run: run, DecompressChunks: o.decompress}, rows)
	}
	if errors.Is(err, timescale.ErrFXRederiveCompressed) {
		return fmt.Errorf("%w; re-run with --decompress-chunks under run-heavy-job.sh", err)
	}
	if err != nil {
		return err
	}
	printFXCounts(o.out, counts)
	logger.Info("snapshot "+map[bool]string{true: "planned", false: "applied"}[o.dryRun], "run", run, "rows", len(rows))
	return nil
}

type applyOptions struct {
	dryRun, decompress bool
	out                io.Writer
}

// printFXCounts writes one line per ticker, sorted: archive, overwrite, insert.
func printFXCounts(w io.Writer, counts map[string]timescale.FXRederiveCounts) {
	tickers := make([]string, 0, len(counts))
	for t := range counts {
		tickers = append(tickers, t)
	}
	sort.Strings(tickers)
	_, _ = fmt.Fprintln(w, "ticker\tarchive\toverwrite\tinsert")
	for _, t := range tickers {
		c := counts[t]
		_, _ = fmt.Fprintf(w, "%s\t%d\t%d\t%d\n", t, c.Archive, c.Overwrite, c.Insert)
	}
}

func readSnapshot(b []byte, liveFrom time.Time) ([]timescale.FXQuoteText, error) {
	r := csv.NewReader(bytes.NewReader(b))
	r.FieldsPerRecord = len(snapshotHeader)
	head, err := r.Read()
	if err != nil || fmt.Sprint(head) != fmt.Sprint(snapshotHeader) {
		return nil, fmt.Errorf("header %v, want %v", head, snapshotHeader)
	}
	var out []timescale.FXQuoteText
	for {
		rec, err := r.Read()
		if errors.Is(err, io.EOF) {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
		day, err := time.Parse(time.DateOnly, rec[0])
		if err != nil {
			return nil, err
		}
		if !day.Before(liveFrom) {
			return nil, fmt.Errorf("row %s %s is inside the live worker's window (from %s)", rec[0], rec[1], liveFrom.Format(time.DateOnly))
		}
		out = append(out, timescale.FXQuoteText{Bucket: day.UTC(), Ticker: rec[1], RateUSD: rec[2], Source: rec[3]})
	}
}
