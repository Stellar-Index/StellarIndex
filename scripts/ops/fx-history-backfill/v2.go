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
		err = snapshotV2(ctx, logger, frankfurter.NewV2(), store, cfg)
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

// snapshotV2 fetches ECB's EUR-base series chunk by chunk and writes every row the policy resolves.
func snapshotV2(ctx context.Context, logger *slog.Logger, v2 *frankfurter.V2, store *timescale.Store, cfg backfillConfig) error {
	rows, err := store.FXSourcePolicies(ctx)
	if err != nil {
		return err
	}
	policies := forex.PoliciesFromRows(rows)
	var recs []frankfurter.Rate
	for from := cfg.from; from.Before(cfg.to); from = from.AddDate(cfg.chunkYears, 0, 1) {
		to := from.AddDate(cfg.chunkYears, 0, 0)
		if to.After(cfg.to) {
			to = cfg.to
		}
		chunk, err := v2.ProviderRates(ctx, "ECB", frankfurter.RangeQuery{From: from, To: to, Base: "EUR"})
		if err != nil {
			return fmt.Errorf("ECB %s..%s: %w", from.Format(time.DateOnly), to.Format(time.DateOnly), err)
		}
		recs = append(recs, chunk...)
		logger.Info("chunk fetched", "from", from.Format(time.DateOnly), "to", to.Format(time.DateOnly), "records", len(chunk))
	}
	var buf bytes.Buffer
	w := csv.NewWriter(&buf)
	_ = w.Write(snapshotHeader)
	n := 0
	for _, r := range forex.HistoryFromECB(recs, policies) {
		if cfg.wantsTicker(r.Ticker) {
			_ = w.Write([]string{r.Date, r.Ticker, r.Rate, r.Source})
			n++
		}
	}
	w.Flush()
	if err := w.Error(); err != nil {
		return err
	}
	if err := os.WriteFile(cfg.snapshotOut, buf.Bytes(), 0o600); err != nil {
		return err
	}
	logger.Info("snapshot written", "file", cfg.snapshotOut, "rows", n, "run", snapshotRun(buf.Bytes()))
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
