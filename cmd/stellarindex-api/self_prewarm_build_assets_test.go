// Copyright (c) 2026 Stellar Index contributors.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
)

// TestExplorerBuildWarmSet_MatchesExplorer: the warm asks exactly the reads the explorer build makes. The build takes its paths
// from build-warm-set.json, so a read added there and not here fails this test instead of reaching the API cold.
func TestExplorerBuildWarmSet_MatchesExplorer(t *testing.T) {
	raw, err := os.ReadFile("../../web/explorer/src/lib/build-warm-set.json")
	if err != nil {
		t.Fatal(err)
	}
	var explorer map[string]string
	if err := json.Unmarshal(raw, &explorer); err != nil {
		t.Fatal(err)
	}
	if !maps.Equal(explorer, explorerBuildWarmSet) {
		t.Fatalf("explorerBuildWarmSet = %v\nexplorer build reads %v", explorerBuildWarmSet, explorer)
	}
	// Every per-row read must expand, or the warm would skip a read the build makes.
	rows := buildWarmListing{{AssetID: "native", Base: "native", Quote: "fiat:USD"}}
	for key, tmpl := range explorerBuildWarmSet {
		if strings.HasSuffix(key, "Listing") {
			continue
		}
		if got := buildWarmPaths(map[string]string{key: tmpl}, rows, rows); len(got) != 1 || strings.Contains(got[0], "{") {
			t.Errorf("%s (%s) expands to %v; the warm cannot fill its slots", key, tmpl, got)
		}
	}
}

// TestWarmExplorerBuildSet_WarmsEveryBuildRead: each listed asset gets its detail and pools reads, each listed market its pools
// read, spelled as the explorer spells them so they share the handler's cache key.
func TestWarmExplorerBuildSet_WarmsEveryBuildRead(t *testing.T) {
	const usdc = "USDC-GA5ZSEJYB37JRC5AVCIA5MOP4RHTM335X2KGX3IHOJAPP5RE34K4KZVN"
	var (
		mu  sync.Mutex
		got []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.RequestURI() {
		case explorerBuildWarmSet["assetListing"]:
			_, _ = w.Write([]byte(`{"data":[{"asset_id":"native"},{"asset_id":"` + usdc + `"},{"asset_id":""}]}`))
		case explorerBuildWarmSet["marketListing"]:
			_, _ = w.Write([]byte(`{"data":[{"base":"native","quote":"` + usdc + `"},{"base":"crypto:BTC","quote":"fiat:USD"},{"base":"","quote":"x"}]}`))
		default:
			mu.Lock()
			got = append(got, r.URL.RequestURI())
			mu.Unlock()
			if strings.Contains(r.URL.RawQuery, "BTC") {
				w.WriteHeader(http.StatusServiceUnavailable)
			}
		}
	}))
	defer srv.Close()

	sent, notOK := warmExplorerBuildSet(context.Background(), slog.Default(), testGet(t, srv))

	want := []string{
		"/v1/assets/native",
		"/v1/assets/" + usdc,
		"/v1/pools?asset=native&limit=100&order_by=volume_24h_usd_desc",
		"/v1/pools?asset=" + usdc + "&limit=100&order_by=volume_24h_usd_desc",
		"/v1/pools?base=native&quote=" + usdc + "&limit=50",
		"/v1/pools?base=crypto%3ABTC&quote=fiat%3AUSD&limit=50",
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("warmed\n%v\nwant\n%v", got, want)
	}
	if sent != len(want) || notOK != 1 {
		t.Errorf("sent=%d not_ok=%d, want %d and 1", sent, notOK, len(want))
	}
}

func TestWarmExplorerBuildSet_SkipsAFailedListingsReads(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.RequestURI() {
		case explorerBuildWarmSet["assetListing"], explorerBuildWarmSet["marketListing"]:
			w.WriteHeader(http.StatusServiceUnavailable)
		default:
			t.Errorf("unexpected warm of %s after failed listings", r.URL.RequestURI())
		}
	}))
	defer srv.Close()
	if sent, _ := warmExplorerBuildSet(context.Background(), slog.Default(), testGet(t, srv)); sent != 0 {
		t.Errorf("sent %d reads, want 0", sent)
	}
}

func testGet(t *testing.T, srv *httptest.Server) func(string) *http.Response {
	return func(path string) *http.Response {
		resp, err := http.Get(srv.URL + path)
		if err != nil {
			t.Errorf("GET %s: %v", path, err)
			return nil
		}
		return resp
	}
}
