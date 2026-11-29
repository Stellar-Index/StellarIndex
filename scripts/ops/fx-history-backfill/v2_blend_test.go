package main

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/sources/external/forex"
	"github.com/Stellar-Index/StellarIndex/internal/sources/external/frankfurter"
)

// TestSnapshotV2_BlendHistoryAndCoverage: a blend ticker and a non-ECB provider ticker get history from the blend request, a
// ticker the responses never carry is reported NONE, and a re-run is served from the chunk cache.
func TestSnapshotV2_BlendHistoryAndCoverage(t *testing.T) {
	rangeBody, err := os.ReadFile("../../../internal/sources/external/frankfurter/testdata/v2_rates_range_providers.json")
	if err != nil {
		t.Fatal(err)
	}
	rangeBody = []byte(strings.Replace(string(rangeBody), "[", `[{"date":"2026-11-27","base":"USD","quote":"GBP","rate":0.76244},`, 1))
	ecbBody, err := os.ReadFile("../../../internal/sources/external/forex/testdata/frankfurter_ecb_eur.json")
	if err != nil {
		t.Fatal(err)
	}
	var hits []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits = append(hits, r.URL.Path)
		switch r.URL.Path {
		case "/rates":
			_, _ = w.Write(rangeBody)
		case "/providers/ECB/rates":
			_, _ = w.Write(ecbBody)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	from := time.Date(1999, 1, 1, 0, 0, 0, 0, time.UTC)
	row := func(p forex.SourcePolicy) forex.SourcePolicy {
		p.EffectiveFrom, p.Citation = from, "c"
		return p
	}
	policies := []forex.SourcePolicy{
		row(forex.SourcePolicy{Ticker: "EUR", Kind: forex.PolicyProvider, ProviderKey: "ECB"}),
		row(forex.SourcePolicy{Ticker: "LBP", Kind: forex.PolicyProvider, ProviderKey: "BDL"}),
		row(forex.SourcePolicy{Ticker: "GBP", Kind: forex.PolicyBlend}),
		row(forex.SourcePolicy{Ticker: "XYZ", Kind: forex.PolicyBlend}),
	}
	cfg := backfillConfig{
		from: time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC), to: time.Date(2026, 11, 27, 0, 0, 0, 0, time.UTC),
		chunkYears: 5, dryRun: true, snapshotOut: filepath.Join(t.TempDir(), "snap.csv"),
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	var out bytes.Buffer
	v2 := frankfurter.NewV2().WithBase(srv.URL)
	if err := snapshotV2(context.Background(), logger, v2, policies, cfg, &out); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"GBP\t2026-11-27", "LBP\t2026-11-26", "XYZ\tNONE"} {
		if !strings.Contains(out.String(), want+"\n") {
			t.Errorf("coverage lacks %q:\n%s", want, out.String())
		}
	}
	if _, err := os.Stat(cfg.snapshotOut); !os.IsNotExist(err) {
		t.Errorf("dry run wrote the snapshot (stat err %v)", err)
	}
	n := len(hits)
	cfg.dryRun = false
	if err := snapshotV2(context.Background(), logger, v2, policies, cfg, io.Discard); err != nil {
		t.Fatal(err)
	}
	if len(hits) != n {
		t.Errorf("re-run made %d requests, want none (cached)", len(hits)-n)
	}
	b, err := os.ReadFile(cfg.snapshotOut)
	if err != nil || !strings.Contains(string(b), "2026-11-27,GBP,0.76244,frankfurter-historical") {
		t.Errorf("snapshot lacks the GBP blend row (err %v):\n%s", err, b)
	}
}
