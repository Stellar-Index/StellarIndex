package v1_test

import (
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	v1 "github.com/Stellar-Index/StellarIndex/internal/api/v1"
)

// goldenVolatile masks wall-clock stamps and request ids, the only bytes the fixture universe does not fix.
var goldenVolatile = regexp.MustCompile(`\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(\.\d+)?Z|"request_id":"[^"]*"`)

// TestPriceNonFXAnswers_Golden: every non-fiat-base answer of the equivalence universe on /v1/price, /v1/price/batch and
// /v1/price/tip, status and body, against a recorded fixture, so relabelling the fiat cross changes no other byte.
// STELLARINDEX_UPDATE_GOLDEN=1 rewrites it.
func TestPriceNonFXAnswers_Golden(t *testing.T) {
	ts := startHTTPTest(t, v1.New(eqUniverseOptions(t)).Handler())
	var ids []string
	for _, id := range eqSpecs()[0].ids {
		if !strings.HasPrefix(id, "fiat:") {
			ids = append(ids, id)
		}
	}
	got := map[string]string{}
	record := func(path string) {
		status, body := getBody(t, ts.URL+path)
		got[path] = strconv.Itoa(status) + " " + goldenVolatile.ReplaceAllString(body, "<V>")
	}
	for _, quote := range eqQuotes {
		for _, id := range ids {
			q := url.Values{"asset": {id}, "quote": {quote}}.Encode()
			record("/v1/price?" + q)
			record("/v1/price/tip?" + q)
		}
		record("/v1/price/batch?" + url.Values{"asset_ids": {strings.Join(ids, ",")}, "quote": {quote}}.Encode())
	}
	path := filepath.Join("testdata", "price_non_fx_golden.json")
	if os.Getenv("STELLARINDEX_UPDATE_GOLDEN") != "" {
		raw, err := json.MarshalIndent(got, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, append(raw, '\n'), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var want map[string]string
	if err := json.Unmarshal(raw, &want); err != nil {
		t.Fatal(err)
	}
	if len(want) != len(got) {
		t.Errorf("fixture has %d answers, the run %d", len(want), len(got))
	}
	for k, w := range want {
		if got[k] != w {
			t.Errorf("%s changed\n want %s\n got  %s", k, w, got[k])
		}
	}
}
