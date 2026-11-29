// Copyright (c) 2026 Stellar Index contributors.
// SPDX-License-Identifier: Apache-2.0

package v1_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	v1 "github.com/Stellar-Index/StellarIndex/internal/api/v1"
	"github.com/Stellar-Index/StellarIndex/internal/canonical"
)

func getProtocolIncidents(t *testing.T, path string) (int, map[string]any) {
	t.Helper()
	ts := httptest.NewServer(v1.New(v1.Options{}).Handler())
	t.Cleanup(ts.Close)
	resp, err := http.Get(ts.URL + path)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var body map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("%s: decode: %v", path, err)
	}
	return resp.StatusCode, body
}

func incidentIDs(t *testing.T, body map[string]any) []string {
	t.Helper()
	data, _ := body["data"].(map[string]any)
	rows, _ := data["incidents"].([]any)
	if n, _ := data["count"].(float64); int(n) != len(rows) {
		t.Errorf("count = %v, rows = %d", data["count"], len(rows))
	}
	ids := []string{}
	for _, r := range rows {
		ids = append(ids, r.(map[string]any)["id"].(string))
	}
	return ids
}

func TestProtocolIncidents_ListAndFilters(t *testing.T) {
	const comet, yieldblox = "2026-08-25-comet-pool-exploit", "2026-02-22-yieldblox-pool-oracle-exploit"
	cases := []struct {
		query string
		want  []string
	}{
		{"", []string{comet, yieldblox}},
		{"?protocol=blend", []string{comet, yieldblox}},
		{"?protocol=comet", []string{comet}},
		{"?protocol=soroswap", []string{}},
		{"?contract=CCCCIQSDILITHMM7PBSLVDT5MISSY7R26MNZXCX4H7J5JQ5FPIYOGYFS", []string{yieldblox}},
		{"?contract=CAS3FL6TLZKDGGSISDBWGGPXT3NRR4DYTZD7YOD3HMYO6LTJUVGRVEAM", []string{comet, yieldblox}},
		{"?protocol=comet&contract=CCCCIQSDILITHMM7PBSLVDT5MISSY7R26MNZXCX4H7J5JQ5FPIYOGYFS", []string{}},
	}
	for _, tc := range cases {
		status, body := getProtocolIncidents(t, "/v1/protocol-incidents"+tc.query)
		if status != http.StatusOK {
			t.Fatalf("%q: status %d", tc.query, status)
		}
		got := incidentIDs(t, body)
		if len(got) != len(tc.want) {
			t.Errorf("%q: ids %v, want %v", tc.query, got, tc.want)
			continue
		}
		for i := range got {
			if got[i] != tc.want[i] {
				t.Errorf("%q: ids %v, want %v", tc.query, got, tc.want)
			}
		}
	}
}

func TestProtocolIncidents_RejectsBadFilters(t *testing.T) {
	for _, q := range []string{"?protocol=nope", "?contract=GA5ZSEJYB37JRC5AVCIA5MOP4RHTM335X2KGX3IHOJAPP5RE34K4KZVN", "?contract=USDC"} {
		if status, _ := getProtocolIncidents(t, "/v1/protocol-incidents"+q); status != http.StatusBadRequest {
			t.Errorf("%q: status %d, want 400", q, status)
		}
	}
}

func TestProtocolIncident_DetailAnd404(t *testing.T) {
	status, body := getProtocolIncidents(t, "/v1/protocol-incidents/2026-02-22-yieldblox-pool-oracle-exploit")
	if status != http.StatusOK {
		t.Fatalf("status %d", status)
	}
	data := body["data"].(map[string]any)
	if data["title"] != "YieldBlox pool oracle exploit" {
		t.Errorf("title = %v", data["title"])
	}
	if status, body := getProtocolIncidents(t, "/v1/protocol-incidents/nope"); status != http.StatusNotFound {
		t.Errorf("unknown id: status %d, want 404 (%v)", status, body)
	}
}

// Amounts travel as decimal strings on both routes: a JSON number loses precision above 2^53.
func TestProtocolIncidents_AmountsSerialiseAsStrings(t *testing.T) {
	_, list := getProtocolIncidents(t, "/v1/protocol-incidents")
	rows := list["data"].(map[string]any)["incidents"].([]any)
	var figures []any
	for _, r := range rows {
		figures = append(figures, r.(map[string]any)["headline_figures"].([]any)...)
	}
	_, detail := getProtocolIncidents(t, "/v1/protocol-incidents/2026-02-22-yieldblox-pool-oracle-exploit")
	figures = append(figures, detail["data"].(map[string]any)["figures"].([]any)...)
	if len(figures) == 0 {
		t.Fatal("no figures served")
	}
	for _, f := range figures {
		m := f.(map[string]any)
		if _, ok := m["amount"].(string); !ok {
			t.Errorf("%v: amount is %T, want a string", m["key"], m["amount"])
		}
		if m["basis"] == "estimate" && m["headline"] == true {
			t.Errorf("%v: an estimate is served as a headline", m["key"])
		}
	}
}

// The records name mainnet contracts; a testnet deployment must not serve them as its own.
func TestProtocolIncidents_ServedOnlyOnMainnet(t *testing.T) {
	canonical.InstallNetworkPassphrase(canonical.TestnetPassphrase)
	t.Cleanup(func() { canonical.InstallNetworkPassphrase("") })
	_, body := getProtocolIncidents(t, "/v1/protocol-incidents")
	if ids := incidentIDs(t, body); len(ids) != 0 {
		t.Errorf("testnet served %v", ids)
	}
	if status, _ := getProtocolIncidents(t, "/v1/protocol-incidents/2026-08-25-comet-pool-exploit"); status != http.StatusNotFound {
		t.Errorf("testnet detail: status %d, want 404", status)
	}
}
