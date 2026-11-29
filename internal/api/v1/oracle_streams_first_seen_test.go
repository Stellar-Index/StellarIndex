package v1_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"

	v1 "github.com/Stellar-Index/StellarIndex/internal/api/v1"
	"github.com/Stellar-Index/StellarIndex/internal/canonical"
	"github.com/Stellar-Index/StellarIndex/internal/storage/timescale"
)

type registryOracleReader struct {
	stubOracleReader
	firstSeen map[timescale.OracleStreamKey]time.Time
	fsErr     error
	fsCalls   int
}

func (r *registryOracleReader) OracleStreamFirstSeen(context.Context) (map[timescale.OracleStreamKey]time.Time, error) {
	r.fsCalls++
	return r.firstSeen, r.fsErr
}

func streamKey(u canonical.OracleUpdate) timescale.OracleStreamKey {
	return timescale.OracleStreamKey{Source: u.Source, ContractID: u.ContractID, Asset: u.Asset.String(), Quote: u.Quote.String()}
}

func getStreamRows(t *testing.T, url string) []map[string]json.RawMessage {
	t.Helper()
	resp := mustGet(t, url)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	var env struct {
		Data []map[string]json.RawMessage `json:"data"`
	}
	mustDecode(t, resp, &env)
	return env.Data
}

var newStreamKeys = []string{"first_seen_at", "published_name", "oracle_only"}

// A mapped row with a registry row gets first_seen_at only; a raw row with none gets the oracle-only label and its verbatim
// symbol and NO first_seen_at (absent, never a stand-in).
func TestOracleStreams_FirstSeenAndOracleOnly(t *testing.T) {
	mapped := mkReflectorUpdate("reflector-cex", "12000000000000", 14)
	raw := mkRawUpdate(t, "redstone", "SolvBTC.BBN_FUNDAMENTAL/USD")
	seen := time.Date(2026, 11, 20, 9, 30, 0, 0, time.UTC)
	reader := &registryOracleReader{
		stubOracleReader: stubOracleReader{updates: []canonical.OracleUpdate{mapped, raw}},
		firstSeen:        map[timescale.OracleStreamKey]time.Time{streamKey(mapped): seen},
	}
	ts := httpTestServer(t, v1.New(v1.Options{Oracle: reader}))

	rows := getStreamRows(t, ts.URL+"/v1/oracle/streams?include_unmapped=true")
	if len(rows) != 2 {
		t.Fatalf("rows = %d, want 2", len(rows))
	}
	m, r := rows[0], rows[1]
	if got := string(m["first_seen_at"]); got != `"2026-11-20T09:30:00Z"` {
		t.Errorf("mapped first_seen_at = %s, want RFC 3339 UTC", got)
	}
	for _, k := range []string{"published_name", "oracle_only"} {
		if _, ok := m[k]; ok {
			t.Errorf("mapped row carries %s, want it absent", k)
		}
	}
	if string(r["oracle_only"]) != "true" || string(r["published_name"]) != `"SolvBTC.BBN_FUNDAMENTAL/USD"` || string(r["asset"]) != `"raw:SolvBTC.BBN_FUNDAMENTAL/USD"` {
		t.Errorf("raw row = %v, want oracle_only:true, verbatim published_name and raw asset", r)
	}
	if _, ok := r["first_seen_at"]; ok {
		t.Error("raw row with no registry row carries first_seen_at, want it absent")
	}
}

// The pre-existing fields serialise exactly as before: a reader with no registry yields the old bytes, and with the registry
// the old keys keep their bytes.
func TestOracleStreams_OldFieldsByteIdentical(t *testing.T) {
	mapped := mkReflectorUpdate("reflector-cex", "12000000000000", 14)
	// Keys sorted: each value keeps its served bytes through the map round-trip below.
	const golden = `{"asset":"native","confidence":0.95,"contract_id":"CAS3J7GYLGXMF6TDJBBYYSE3HQ6BBSMLNUQ34T6TZMYMW2EVH34XOWMA","decimals":14,"mapped":true,"observer":"GRELAYER123","price":"0.12000000000000","price_raw":"12000000000000","quote":"fiat:USD","source":"reflector-cex","ts":"2026-02-25T06:13:20Z"}`

	plain := &stubOracleReader{updates: []canonical.OracleUpdate{mapped}}
	tsPlain := httpTestServer(t, v1.New(v1.Options{Oracle: plain}))
	rows := getStreamRows(t, tsPlain.URL+"/v1/oracle/streams")
	got, err := json.Marshal(rows[0])
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != golden {
		t.Errorf("old fields changed:\n got %s\nwant %s", got, golden)
	}

	withReg := &registryOracleReader{
		stubOracleReader: stubOracleReader{updates: []canonical.OracleUpdate{mapped}},
		firstSeen:        map[timescale.OracleStreamKey]time.Time{streamKey(mapped): time.Unix(1_771_000_000, 0).UTC()},
	}
	tsReg := httpTestServer(t, v1.New(v1.Options{Oracle: withReg}))
	rows = getStreamRows(t, tsReg.URL+"/v1/oracle/streams")
	for _, k := range newStreamKeys {
		delete(rows[0], k)
	}
	got, err = json.Marshal(rows[0])
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != golden {
		t.Errorf("old fields changed once the registry is read:\n got %s\nwant %s", got, golden)
	}
}

// A registry failure must not fail the endpoint: rows serve without first_seen_at.
func TestOracleStreams_RegistryErrorServesRowsWithoutFirstSeen(t *testing.T) {
	reader := &registryOracleReader{
		stubOracleReader: stubOracleReader{updates: []canonical.OracleUpdate{mkReflectorUpdate("reflector-cex", "12000000000000", 14)}},
		fsErr:            errors.New("registry down"),
	}
	ts := httpTestServer(t, v1.New(v1.Options{Oracle: reader}))
	rows := getStreamRows(t, ts.URL+"/v1/oracle/streams")
	if len(rows) != 1 {
		t.Fatalf("rows = %d, want 1", len(rows))
	}
	if _, ok := rows[0]["first_seen_at"]; ok {
		t.Error("first_seen_at served although the registry read failed")
	}
}

// Withheld sources stay out even when the registry holds a row for them.
func TestOracleStreams_WithheldSourcesStayExcludedWithRegistryRows(t *testing.T) {
	ok := mkReflectorUpdate("reflector-dex", "12000000000000", 14)
	tiingo := mkReflectorUpdate("tiingo", "12000000000000", 14)
	pyth := mkReflectorUpdate("pyth-onchain", "12000000000000", 14)
	seen := time.Unix(1_771_000_000, 0).UTC()
	reader := &registryOracleReader{
		stubOracleReader: stubOracleReader{updates: []canonical.OracleUpdate{ok, tiingo, pyth}},
		firstSeen: map[timescale.OracleStreamKey]time.Time{
			streamKey(ok): seen, streamKey(tiingo): seen, streamKey(pyth): seen,
		},
	}
	ts := httpTestServer(t, v1.New(v1.Options{Oracle: reader}))
	plain := getStreams(t, ts.URL+"/v1/oracle/streams")
	base := httpTestServer(t, v1.New(v1.Options{Oracle: &stubOracleReader{updates: reader.updates}}))
	want := getStreams(t, base.URL+"/v1/oracle/streams")
	if len(plain) != len(want) {
		t.Fatalf("registry changed the served set: %d rows, %d without it", len(plain), len(want))
	}
	for _, r := range plain {
		if r.Source == "tiingo" || r.Source == "pyth-onchain" {
			t.Errorf("withheld source %q served", r.Source)
		}
	}
}

// The in-process cache holds the registry read for its TTL.
func TestCachedOracleReader_FirstSeenHeldForTTL(t *testing.T) {
	up := &registryOracleReader{firstSeen: map[timescale.OracleStreamKey]time.Time{{Source: "band"}: time.Unix(1, 0).UTC()}}
	c := v1.NewCachedOracleReader(up, time.Minute)
	for range 3 {
		m, err := c.OracleStreamFirstSeen(context.Background())
		if err != nil || len(m) != 1 {
			t.Fatalf("got %v, %v", m, err)
		}
	}
	if up.fsCalls != 1 {
		t.Errorf("upstream registry reads = %d, want 1 within the TTL", up.fsCalls)
	}
	up.fsErr = errors.New("boom")
	zero := v1.NewCachedOracleReader(up, 0)
	if _, err := zero.OracleStreamFirstSeen(context.Background()); err == nil {
		t.Error("a failing upstream read must surface, not be cached as empty")
	}
}
