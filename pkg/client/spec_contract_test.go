// Copyright (c) 2026 Stellar Index contributors.
// SPDX-License-Identifier: Apache-2.0

package client

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

// This file is the SDK↔spec reconciliation gate. The OpenAPI spec, the Go handlers and this SDK
// are three hand-maintained representations of one contract; lint-docs.sh already reconciles
// handlers↔spec, and this test closes the remaining edge:
//
//  1. Every SDK method's (HTTP method, path) exists in the spec.
//  2. Every spec operation is either covered by an SDK method or EXPLICITLY listed in
//     uncoveredOperations with a reason, so a new endpoint fails this test until its author
//     makes the choice. The allowlist is shrink-preferred: entries for operations that gain SDK
//     coverage (or leave the spec) fail as stale.
//  3. For covered operations, the spec's `data` schema properties must exactly match the SDK
//     payload struct's JSON tags (both directions), so a spec field the SDK doesn't mirror is
//     caught instead of drifting silently.
//  4. The generic envelope and its Flags object, the members every operation shares, must match
//     Envelope[T] and Flags the same way, both directions. The walk in (3) stops at `data`, so
//     a new envelope member or flag could otherwise ship with no SDK field to land in.

// coveredOperation maps one SDK method to the spec operation it calls; payload is the struct `data` decodes into (the
// ELEMENT type for arrays). A nil payload skips the schema check (non-struct payloads, 204 responses).
type coveredOperation struct {
	sdkMethod string
	method    string
	path      string // spec path template, without the /v1 prefix
	payload   any
	// envelopeRef picks the oneOf branch for operations whose 200 response has several envelopes (e.g. /ohlc single-bar vs
	// series, /assets/{asset_id}); it names the branch this SDK method maps to.
	envelopeRef string
}

var coveredOperations = []coveredOperation{
	{"Price", "GET", "/price", PriceSnapshot{}, ""},
	{"PriceTip", "GET", "/price/tip", PriceSnapshot{}, ""},
	{"PriceAt", "GET", "/price/at", PriceSnapshot{}, ""},
	{"PriceChanges", "GET", "/price/changes", PriceChanges{}, ""},
	{"PriceBatch", "GET", "/price/batch", PriceSnapshot{}, ""},
	{"PriceBatch", "POST", "/price/batch", PriceSnapshot{}, ""},
	{"History", "GET", "/history", TradeRow{}, ""},
	{"HistorySinceInception", "GET", "/history/since-inception", HistorySeries{}, ""},
	{"Observations", "GET", "/observations", TradeRow{}, ""},
	{"Chart", "GET", "/chart", ChartSeries{}, ""},
	{sdkMethod: "OHLC", method: "GET", path: "/ohlc", payload: OHLCBar{}, envelopeRef: "#/components/schemas/OHLCEnvelope"},
	{sdkMethod: "OHLCSeries", method: "GET", path: "/ohlc", payload: OHLCSeriesResponse{}, envelopeRef: "#/components/schemas/OHLCSeriesEnvelope"},
	{"VWAP", "GET", "/vwap", VWAPResult{}, ""},
	{"TWAP", "GET", "/twap", TWAPResult{}, ""},
	{"Assets", "GET", "/assets", AssetDetail{}, ""},
	// payload is nil: Asset() returns AssetLookup (ADR-0042), a hand-written dual-shape union with custom (Un)MarshalJSON,
	// which the jsonTags reflection check cannot walk. seen[key] is keyed by method+path, so a second entry would no-op;
	// TestAssetLookup_UnmarshalJSON_BothBranches covers both branches with real fixtures instead.
	{sdkMethod: "Asset", method: "GET", path: "/assets/{asset_id}", payload: nil, envelopeRef: "#/components/schemas/AssetEnvelope"},
	{"AssetMetadata", "GET", "/assets/{asset_id}/metadata", AssetMetadata{}, ""},
	{"AssetSupplyFlows", "GET", "/assets/{asset_id}/supply/flows", AssetSupplyFlows{}, ""},
	{"Sources", "GET", "/sources", Source{}, ""},
	{"Aggregators", "GET", "/aggregators", AggregatorRow{}, ""},
	{"Methodology", "GET", "/methodology", Methodology{}, ""},
	{"Markets", "GET", "/markets", Market{}, ""},
	{"Pair", "GET", "/pairs", Market{}, ""},
	{"Pools", "GET", "/pools", Pool{}, ""},
	{"LendingPools", "GET", "/lending/pools", LendingPool{}, ""},
	{"LendingPoolLiquidations", "GET", "/lending/pools/{pool}/liquidations", LendingLiquidations{}, ""},
	{"LendingPoolTopAccounts", "GET", "/lending/pools/{pool}/top-accounts", LendingTopAccounts{}, ""},
	{"SACWrappers", "GET", "/sac-wrappers", nil, ""}, // map[string]string payload
	{"RWAAssets", "GET", "/rwa/assets", RWAAssetsView{}, ""},
	{"RWAHistory", "GET", "/rwa/history", RWAHistoryView{}, ""},
	{"RWAPremiumHistory", "GET", "/rwa/premium", RWAPremiumHistoryView{}, ""},
	{"Issuers", "GET", "/issuers", IssuerListEntry{}, ""},
	{"Issuer", "GET", "/issuers/{g_strkey}", Issuer{}, ""},
	{"NetworkStats", "GET", "/network/stats", NetworkStats{}, ""},
	{"ChangeSummary", "GET", "/changes/{entity_type}/{id}", ChangeSummary{}, ""},
	{"Cursors", "GET", "/diagnostics/cursors", Cursor{}, ""},
	{"Incidents", "GET", "/incidents", IncidentsList{}, ""},
	{"Me", "GET", "/account/me", Account{}, ""},
	{"Usage", "GET", "/account/usage", UsageRow{}, ""},
	{"Keys", "GET", "/account/keys", Account{}, ""},
	{"CreateKey", "POST", "/account/keys", KeyCreated{}, ""},
	{"AdminCreateKey", "POST", "/admin/keys", KeyCreated{}, ""},
	{"RevokeKey", "DELETE", "/account/keys/{keyID}", nil, ""},           // 204, no body
	{"RevokeKeyWithReason", "DELETE", "/account/keys/{keyID}", nil, ""}, // RevokeKey plus X-Reason
	{"Status", "GET", "/status", Status{}, ""},
	{"Healthz", "GET", "/healthz", Health{}, ""},
	{"Readyz", "GET", "/readyz", Health{}, ""},
	{"Version", "GET", "/version", Version{}, ""},
}

// uncoveredOperations is the register of spec operations the SDK deliberately skips, each with a reason; a spec endpoint
// with neither an SDK method nor an entry here fails TestSDKCoversSpec.
var uncoveredOperations = map[string]string{
	"GET /stablecoins": "new surface; SDK method deferred until a customer asks",
	// types.go is at its line budget; the route is also off by default.
	"GET /lending/pools/{pool}/health": "flag-gated new surface; SDK method deferred",

	// SSE streams — the SDK has no streaming client yet. When one
	// lands, these five move to coveredOperations together.
	"GET /price/stream":        "SSE — no streaming client in the SDK yet",
	"GET /price/tip/stream":    "SSE — no streaming client in the SDK yet",
	"GET /observations/stream": "SSE — no streaming client in the SDK yet",
	"GET /ledger/stream":       "SSE — no streaming client in the SDK yet",
	"GET /oracle/streams":      "SEP-40 stream directory — pairs with the SSE gap",

	// Explorer read surface (ADR-0038) — served to the web explorer;
	// SDK is pricing-first. Deliberate until a customer asks.
	"GET /ledgers":                              "explorer surface — SDK is pricing-first",
	"GET /ledgers/at":                           "explorer surface — SDK is pricing-first",
	"GET /ledgers/{seq}":                        "explorer surface — SDK is pricing-first",
	"GET /ledgers/{seq}/transactions":           "explorer surface — SDK is pricing-first",
	"GET /ledgers/{seq}/operations":             "explorer surface — SDK is pricing-first",
	"GET /tx/{hash}":                            "explorer surface — SDK is pricing-first",
	"GET /operations":                           "explorer surface — SDK is pricing-first",
	"GET /contracts":                            "explorer surface — SDK is pricing-first",
	"GET /contracts/stats":                      "explorer surface — SDK is pricing-first",
	"GET /contracts/{contract_id}":              "explorer surface — SDK is pricing-first",
	"GET /contracts/{contract_id}/wasm":         "explorer surface — SDK is pricing-first",
	"GET /contracts/{contract_id}/interactions": "explorer surface — SDK is pricing-first",
	"GET /contracts/{contract_id}/code-history": "explorer surface — SDK is pricing-first",
	"GET /contracts/{contract_id}/invocations":  "explorer surface — SDK is pricing-first",
	"GET /tx/{hash}/invocations":                "explorer surface — SDK is pricing-first",
	"GET /contracts/{contract_id}/transfers":    "explorer surface — SDK is pricing-first",
	"GET /accounts":                             "explorer surface — SDK is pricing-first",
	"GET /directory":                            "explorer surface — SDK is pricing-first",
	"GET /accounts/stats":                       "explorer surface — SDK is pricing-first",
	"GET /accounts/creators":                    "account-creator league table — explorer surface; SDK is pricing-first",
	"GET /accounts/sponsors":                    "sponsor league table — explorer surface; SDK is pricing-first",
	"GET /accounts/{g_strkey}":                  "explorer surface — SDK is pricing-first",
	"GET /accounts/{g_strkey}/transactions":     "explorer surface — SDK is pricing-first",
	"GET /accounts/{g_strkey}/operations":       "explorer surface — SDK is pricing-first",
	"GET /accounts/{g_strkey}/movements":        "explorer surface — SDK is pricing-first",
	"GET /accounts/{g_strkey}/positions":        "explorer surface — SDK is pricing-first",
	"GET /accounts/{g_strkey}/trades":           "explorer surface — SDK is pricing-first",
	"GET /accounts/{g_strkey}/activity":         "explorer surface — SDK is pricing-first",
	"GET /accounts/{g_strkey}/graph":            "sponsorship/creation graph — explorer surface; SDK is pricing-first",
	"GET /accounts/{g_strkey}/sponsorships":     "sponsorship lifecycle — explorer surface; SDK is pricing-first",
	"GET /accounts/{g_strkey}/graph/history":    "sponsorship/creation graph over time — explorer surface; SDK is pricing-first",
	"GET /accounts/{g_strkey}/graph/cohort":     "explorer surface — SDK is pricing-first",
	"GET /search":                               "explorer surface — SDK is pricing-first",
	"GET /network/throughput":                   "explorer chart feed — SDK is pricing-first",

	// SEP-40 oracle passthrough — contract-shaped responses, served
	// for parity with the on-chain interface; Go consumers use the
	// native pricing endpoints instead.
	"GET /oracle/latest":       "SEP-40 passthrough — native endpoints preferred in Go",
	"GET /oracle/lastprice":    "SEP-40 passthrough — native endpoints preferred in Go",
	"GET /oracle/prices":       "SEP-40 passthrough — native endpoints preferred in Go",
	"GET /oracle/x_last_price": "SEP-40 passthrough — native endpoints preferred in Go",

	// Analytics/diagnostics surfaces — explorer-facing, not yet SDK.
	"GET /assets/verified":                               "explorer verified-badge feed",
	"GET /external/assets":                               "reference (non-Stellar) asset list — explorer surface",
	"GET /external/assets/{slug}":                        "reference (non-Stellar) asset detail — explorer surface",
	"GET /assets/{asset_id}/supply":                      "supply drill-down — explorer surface",
	"GET /assets/{asset_id}/holders":                     "holders drill-down — explorer surface",
	"GET /assets/{asset_id}/movements":                   "asset movement feed — explorer surface",
	"GET /accounts/{g_strkey}/entry-changes":             "account entry-change history — explorer surface",
	"GET /accounts/{g_strkey}/claimable-balances":        "account claimable balances — explorer surface",
	"GET /accounts/{g_strkey}/signer-on":                 "accounts a key signs for — explorer surface",
	"GET /assets/{asset_id}/entry-changes":               "asset entry-change history — explorer surface",
	"GET /assets/{asset_id}/trustline-history":           "asset trustline history — explorer surface",
	"GET /markets/sources":                               "markets-by-source directory — explorer surface",
	"GET /protocols":                                     "protocol analytics — explorer surface",
	"GET /protocols/{name}":                              "protocol analytics — explorer surface",
	"GET /protocols/{name}/tvl":                          "per-pool DEX TVL drill-down — explorer surface",
	"GET /protocol-incidents":                            "curated incident records — explorer surface; types.go is at its line budget",
	"GET /protocol-incidents/{id}":                       "curated incident record — explorer surface; types.go is at its line budget",
	"GET /sdex/orderbook":                                "order-book depth — explorer surface; SDK is pricing-first",
	"GET /lending/pools/{pool}/reserves":                 "lending drill-down — explorer surface",
	"GET /lending/pools/{pool}/config-history":           "lending drill-down — explorer surface",
	"GET /lending/pools/{pool}/backstop":                 "lending drill-down — explorer surface",
	"GET /lending/pools/{pool}/auctions":                 "lending drill-down — explorer surface",
	"GET /lending/pools/{pool}/reserves/{asset}/history": "lending drill-down — explorer surface",
	"GET /lending/pools/{pool}/backstop/history":         "lending drill-down — explorer surface",
	"GET /lending/pools/{pool}/history":                  "lending drill-down — explorer surface",
	"GET /lending/pools/{pool}/revenue":                  "lending drill-down — explorer surface",
	"GET /lending/pools/{pool}/bad-debt":                 "lending drill-down — explorer surface",
	"GET /lending/pools/{pool}/emissions":                "lending drill-down — explorer surface",
	"GET /lending/pools/{pool}/emissions/history":        "lending drill-down — explorer surface",
	"GET /lending/accounts/{account}/earnings":           "lending drill-down — explorer surface",
	"GET /lending/rates":                                 "lending rate comparison — explorer surface",
	"GET /lending/yields/summary":                        "lending yield ranking — explorer surface",
	"GET /lending/yields/history":                        "lending yield history chart feed — explorer surface",
	"GET /lending/protocols":                             "lending protocol totals — explorer surface",
	"GET /pools/reserves":                                "AMM reserve/depth drill-down — explorer surface",
	"GET /liquidity-pools":                               "native (CAP-38) pool reserve/depth drill-down — explorer surface",
	"GET /mev":                                           "MEV feed — explorer surface",
	"GET /anomalies":                                     "anomaly feed — explorer surface",
	"GET /divergence":                                    "divergence feed — explorer surface",
	"GET /divergence/series":                             "divergence history chart feed — explorer surface",
	"GET /oracle/board":                                  "display-only oracle board — explorer surface; types.go is at its line budget",
	"GET /coverage":                                      "coverage verdict — explorer/status surface",
	"GET /diagnostics/ingestion":                         "operator diagnostics",
	"GET /diagnostics/archive":                           "operator diagnostics — archive-completeness report, explorer surface",
	"GET /diagnostics/backups":                           "operator diagnostics — backup freshness vs SLO, public status-page surface",
	"GET /sources/{name}/health":                         "per-source health pane — explorer surface",
	"GET /ledger/tip":                                    "explorer tip feed",
	"GET /incidents.atom":                                "Atom feed — not JSON",

	// Auth/session/webhook flows — browser/dashboard interactions,
	// not machine-SDK surface.
	"POST /register":                              "one-shot curl-first onboarding — SDK consumers already hold a key; coverage lands with the account-management client if one ships",
	"POST /signup":                                "browser onboarding flow",
	"POST /auth/passkey/begin-login":              "browser WebAuthn ceremony — session-cookie dashboard surface",
	"POST /auth/passkey/finish-login":             "browser WebAuthn ceremony — session-cookie dashboard surface",
	"POST /auth/passkey/begin-register":           "browser WebAuthn ceremony — session-cookie dashboard surface",
	"POST /auth/passkey/finish-register":          "browser WebAuthn ceremony — session-cookie dashboard surface",
	"POST /auth/passkey/begin-signup":             "browser WebAuthn ceremony — session-cookie dashboard surface",
	"POST /auth/passkey/finish-signup":            "browser WebAuthn ceremony — session-cookie dashboard surface",
	"GET /auth/passkey/credentials":               "session-cookie dashboard surface",
	"DELETE /auth/passkey/credentials/{id}":       "session-cookie dashboard surface",
	"GET /signup/verify":                          "browser onboarding flow — HTML confirmation page",
	"POST /signup/verify":                         "browser onboarding flow — the confirmation page's form submit",
	"GET /dashboard/keys":                         "session-cookie dashboard surface",
	"POST /dashboard/keys":                        "session-cookie dashboard surface",
	"DELETE /dashboard/keys/{id}":                 "session-cookie dashboard surface",
	"GET /dashboard/webhooks":                     "session-cookie dashboard surface",
	"POST /dashboard/webhooks":                    "session-cookie dashboard surface",
	"PATCH /dashboard/webhooks/{id}":              "session-cookie dashboard surface",
	"DELETE /dashboard/webhooks/{id}":             "session-cookie dashboard surface",
	"GET /dashboard/webhooks/{id}/deliveries":     "session-cookie dashboard surface",
	"POST /dashboard/webhooks/{id}/rotate-secret": "session-cookie dashboard surface",
	"GET /dashboard/price-alerts":                 "session-cookie dashboard surface",
	"POST /dashboard/price-alerts":                "session-cookie dashboard surface",
	"PATCH /dashboard/price-alerts/{id}":          "session-cookie dashboard surface",
	"DELETE /dashboard/price-alerts/{id}":         "session-cookie dashboard surface",
	// POST rather than GET, and read-only despite the verb: the look-up
	// term is a customer email address, which must not travel in a URL.
	// See dashboardauth.adminLookupRequest.
	"POST /account/admin/lookup":    "session-cookie dashboard surface — staff-only customer look-up",
	"DELETE /dashboard/account":     "session-cookie dashboard surface",
	"GET /dashboard/account/export": "session-cookie dashboard surface",
	"GET /livez/lake":               "load-balancer lake-health probe (ADR-0050 §7.3) — infrastructure surface, not an SDK data call",
	"POST /auth/login":              "magic-link browser flow",
	"GET /auth/callback":            "magic-link browser flow",
	"POST /auth/verify-code":        "magic-link browser flow",
	"POST /auth/logout":             "magic-link browser flow",
	"GET /auth/sep10/challenge":     "SEP-10 wallet flow — wallet SDKs handle this",
	"POST /auth/sep10/token":        "SEP-10 wallet flow — wallet SDKs handle this",

	// Operator/admin surfaces (admin Phase 1.5) — staff-issued
	// operator-tier credentials only; not a machine-SDK surface.
	"GET /admin/accounts/{id}":                "operator surface — staff-issued credential only",
	"PATCH /admin/accounts/{id}":              "operator surface — staff-issued credential only",
	"DELETE /admin/keys/{keyID}":              "operator kill switch — staff-issued credential only",
	"GET /admin/status-notices":               "operator surface — staff-issued credential only",
	"POST /admin/status-notices":              "operator surface — staff-issued credential only",
	"POST /admin/status-notices/{id}/resolve": "operator surface — staff-issued credential only",
	"GET /status/notices":                     "status-page banner feed — explorer/status surface",
}

// schemaExceptions lists per-operation JSON field names excluded
// from the bidirectional property check, keyed "METHOD /path" →
// field → reason. Keep this SHORT — every entry is live drift debt.
var schemaExceptions = map[string]map[string]string{
	// Health is shared by Healthz and Readyz; `checks` is populated only on /readyz (omitempty hides it on /healthz), and
	// the /healthz spec schema documents only the fields served on that route.
	"GET /healthz": {
		"checks": "shared Health type; checks populates only on /readyz",
		"warm":   "shared Health type; warm populates only on /readyz",
	},
}

const specPath = "../../openapi/stellar-index.v1.yaml"

func loadSpec(t *testing.T) map[string]any {
	t.Helper()
	raw, err := os.ReadFile(specPath)
	if err != nil {
		t.Fatalf("read spec: %v", err)
	}
	var doc map[string]any
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("parse spec: %v", err)
	}
	return doc
}

// specOperations returns the set of "METHOD /path" strings in the spec.
func specOperations(t *testing.T, doc map[string]any) map[string]bool {
	t.Helper()
	paths, _ := doc["paths"].(map[string]any)
	if paths == nil {
		t.Fatal("spec has no paths")
	}
	ops := map[string]bool{}
	for p, v := range paths {
		item, _ := v.(map[string]any)
		for m := range item {
			switch m {
			case "get", "post", "put", "delete", "patch":
				ops[strings.ToUpper(m)+" "+p] = true
			}
		}
	}
	return ops
}

// TestSDKCoversSpec — every spec operation is either SDK-covered or
// consciously allowlisted; no stale entries in either table.
func TestSDKCoversSpec(t *testing.T) {
	doc := loadSpec(t)
	ops := specOperations(t, doc)

	covered := map[string]bool{}
	for _, c := range coveredOperations {
		key := c.method + " " + c.path
		if !ops[key] {
			t.Errorf("SDK method %s targets %q which is NOT in the OpenAPI spec — path renamed or removed?", c.sdkMethod, key)
		}
		covered[key] = true
	}
	for key := range uncoveredOperations {
		if !ops[key] {
			t.Errorf("uncoveredOperations entry %q is stale — the operation is no longer in the spec", key)
		}
		if covered[key] {
			t.Errorf("uncoveredOperations entry %q is stale — the SDK covers it now; remove the allowlist entry", key)
		}
	}
	var missing []string
	for key := range ops {
		if !covered[key] && uncoveredOperations[key] == "" {
			missing = append(missing, key)
		}
	}
	sort.Strings(missing)
	for _, key := range missing {
		t.Errorf("spec operation %q has no SDK method and no uncoveredOperations entry — add one or the other (a conscious decision, not a default)", key)
	}
}

// ─── Schema reconciliation ──────────────────────────────────────────

// resolveRef follows "#/components/schemas/X".
func resolveRef(doc map[string]any, ref string) map[string]any {
	parts := strings.Split(strings.TrimPrefix(ref, "#/"), "/")
	cur := any(doc)
	for _, p := range parts {
		m, ok := cur.(map[string]any)
		if !ok {
			return nil
		}
		cur = m[p]
	}
	out, _ := cur.(map[string]any)
	return out
}

// mergeSchema flattens $ref + allOf into a single schema map with a
// combined "properties" set and the union of every part's "required".
func mergeSchema(doc map[string]any, schema map[string]any) map[string]any {
	if schema == nil {
		return nil
	}
	if ref, ok := schema["$ref"].(string); ok {
		return mergeSchema(doc, resolveRef(doc, ref))
	}
	out := map[string]any{}
	props := map[string]any{}
	var required []any
	seenReq := map[string]bool{}
	addRequired := func(s map[string]any) {
		req, _ := s["required"].([]any)
		for _, r := range req {
			if name, ok := r.(string); ok && !seenReq[name] {
				seenReq[name] = true
				required = append(required, name)
			}
		}
	}
	for k, v := range schema {
		out[k] = v
	}
	if all, ok := schema["allOf"].([]any); ok {
		for _, part := range all {
			pm, _ := part.(map[string]any)
			merged := mergeSchema(doc, pm)
			if merged == nil {
				continue
			}
			for k, v := range merged {
				if k == "properties" || k == "required" {
					continue
				}
				out[k] = v
			}
			addRequired(merged)
			if pp, ok := merged["properties"].(map[string]any); ok {
				for k, v := range pp {
					props[k] = v
				}
			}
		}
	}
	addRequired(schema)
	if pp, ok := schema["properties"].(map[string]any); ok {
		for k, v := range pp {
			props[k] = v
		}
	}
	if len(props) > 0 {
		out["properties"] = props
	}
	if len(required) > 0 {
		out["required"] = required
	}
	return out
}

// dataSchemaProps returns the property names of an operation's 200/201 `data` payload (element schema for arrays).
// envelopeRef overrides resolution for oneOf; the second return is false when there are no object properties to check.
func dataSchemaProps(t *testing.T, doc map[string]any, method, path, envelopeRef string) (map[string]bool, bool) {
	t.Helper()
	data := dataSchema(t, doc, method, path, envelopeRef)
	dp, _ := data["properties"].(map[string]any)
	if dp == nil {
		return nil, false // 204 / non-JSON / primitive / additionalProperties payload
	}
	out := map[string]bool{}
	for k := range dp {
		out[k] = true
	}
	return out, true
}

// dataSchema resolves an operation's 200/201-response `data` schema,
// merged, the element schema when data is an array. nil = 204 /
// non-JSON.
func dataSchema(t *testing.T, doc map[string]any, method, path, envelopeRef string) map[string]any {
	t.Helper()
	dig := func(m map[string]any, keys ...string) map[string]any {
		cur := m
		for _, k := range keys {
			next, _ := cur[k].(map[string]any)
			if next == nil {
				return nil
			}
			cur = next
		}
		return cur
	}
	var schema map[string]any
	if envelopeRef != "" {
		schema = map[string]any{"$ref": envelopeRef}
	} else {
		op := dig(doc, "paths", path, strings.ToLower(method))
		if op == nil {
			t.Errorf("%s %s: operation missing while resolving schema", method, path)
			return nil
		}
		for _, status := range []string{"200", "201"} {
			schema = dig(op, "responses", status, "content", "application/json", "schema")
			if schema != nil {
				break
			}
		}
	}
	if schema == nil {
		return nil // 204 / non-JSON
	}
	env := mergeSchema(doc, schema)
	props, _ := env["properties"].(map[string]any)
	dataRaw, _ := props["data"].(map[string]any)
	var data map[string]any
	if dataRaw == nil {
		// Not enveloped — treat the whole schema as the payload.
		data = env
	} else {
		data = mergeSchema(doc, dataRaw)
	}
	if data != nil && data["type"] == "array" {
		items, _ := data["items"].(map[string]any)
		data = mergeSchema(doc, items)
	}
	return data
}

// jsonTags returns the JSON field names of a struct type (embedded
// structs flattened, `json:"-"` skipped).
func jsonTags(typ reflect.Type) map[string]bool {
	out := map[string]bool{}
	var walk func(reflect.Type)
	walk = func(tt reflect.Type) {
		for i := 0; i < tt.NumField(); i++ {
			f := tt.Field(i)
			if f.Anonymous && f.Type.Kind() == reflect.Struct {
				walk(f.Type)
				continue
			}
			tag := f.Tag.Get("json")
			name := strings.Split(tag, ",")[0]
			if name == "-" {
				continue
			}
			if name == "" {
				name = f.Name
			}
			out[name] = true
		}
	}
	walk(typ)
	return out
}

// For each covered operation with a struct payload, the spec's data schema and the Go type must match at every depth.
// Same field names both ways, a Go kind that decodes the spec's type, no `omitempty` on required fields; exceptions are
// explicit.
func TestSDKSchemasMatchSpec(t *testing.T) {
	doc := loadSpec(t)
	seen := map[string]bool{}
	for _, c := range coveredOperations {
		if c.payload == nil {
			continue
		}
		key := c.method + " " + c.path
		// envelopeRef is part of the identity: two SDK methods over the
		// two branches of one oneOf response are two checks, not a dupe.
		if seen[key+"|"+c.envelopeRef] {
			continue
		}
		seen[key+"|"+c.envelopeRef] = true

		data := dataSchema(t, doc, c.method, c.path, c.envelopeRef)
		if _, ok := data["properties"].(map[string]any); !ok {
			t.Errorf("%s: could not resolve an object schema for the 200 response — if the payload is deliberately unstructured, set payload nil in coveredOperations", key)
			continue
		}
		w := &schemaWalker{doc: doc, exc: schemaExceptions[key], seen: map[string]bool{}}
		w.walk(data, reflect.TypeOf(c.payload), "")
		for _, d := range w.drift {
			t.Errorf("%s (%s, %T): %s", key, c.sdkMethod, c.payload, d)
		}
	}
}

// schemaWalker diffs a spec schema against the Go type, recursing through objects, array items and additionalProperties.
// A top-level-only comparison would miss nested fields and pass a money string->float64 regression.
type schemaWalker struct {
	doc   map[string]any
	exc   map[string]string // JSON path → reason, from schemaExceptions
	seen  map[string]bool
	drift []string
}

var (
	timeType        = reflect.TypeOf(time.Time{})
	unmarshalerType = reflect.TypeOf((*json.Unmarshaler)(nil)).Elem()
)

func joinJSONPath(parent, name string) string {
	if parent == "" {
		return name
	}
	return parent + "." + name
}

// specSchemaType returns a schema's non-null `type` ("" when absent);
// OpenAPI 3.1 spells a nullable field `type: [string, "null"]`.
func specSchemaType(s map[string]any) string {
	switch v := s["type"].(type) {
	case string:
		return v
	case []any:
		for _, e := range v {
			if str, ok := e.(string); ok && str != "null" {
				return str
			}
		}
	}
	return ""
}

// goDecodes reports whether encoding/json can decode a value of the
// given spec type into a Go value of typ without loss.
func goDecodes(specType string, typ reflect.Type) bool {
	if typ == timeType {
		return specType == "string"
	}
	switch k := typ.Kind(); specType {
	case "string":
		return k == reflect.String
	case "integer":
		return k >= reflect.Int && k <= reflect.Uint64
	case "number":
		return k == reflect.Float32 || k == reflect.Float64 || typ == reflect.TypeOf(json.Number(""))
	case "boolean":
		return k == reflect.Bool
	case "array":
		return k == reflect.Slice || k == reflect.Array
	case "object":
		return k == reflect.Struct || k == reflect.Map
	}
	return true
}

func (w *schemaWalker) walk(raw map[string]any, typ reflect.Type, path string) {
	for typ.Kind() == reflect.Pointer {
		typ = typ.Elem()
	}
	if raw == nil || typ.Kind() == reflect.Interface || w.exc[path] != "" {
		return
	}
	key := fmt.Sprintf("%v|%p", typ, raw)
	if w.seen[key] {
		return
	}
	w.seen[key] = true
	s := mergeSchema(w.doc, raw)
	if typ != timeType && reflect.PointerTo(typ).Implements(unmarshalerType) {
		return // custom decoder (json.RawMessage, unions) owns the wire shape
	}
	if alts, union := s["oneOf"].([]any); union {
		// A top-level response oneOf is split per call site via envelopeRef;
		// below that only the nullable `oneOf: [X, {type: null}]` is decidable.
		v, nonNull := nullableVariant(alts)
		if v != nil {
			w.walk(v, typ, path)
			return
		}
		w.drift = append(w.drift, fmt.Sprintf("%s: oneOf with %d non-null branches — the walker cannot pick one to check against SDK type %v; split it via envelopeRef, give the Go type an UnmarshalJSON, or add a schemaExceptions entry with a reason", path, nonNull, typ))
		return
	}
	if st := specSchemaType(s); !goDecodes(st, typ) {
		w.drift = append(w.drift, fmt.Sprintf("%s: spec type %q, SDK Go type %v cannot decode it", path, st, typ))
		return
	}
	switch typ.Kind() {
	case reflect.Slice, reflect.Array:
		items, _ := s["items"].(map[string]any)
		w.walk(items, typ.Elem(), path+"[]")
	case reflect.Map:
		ap, _ := s["additionalProperties"].(map[string]any)
		w.walk(ap, typ.Elem(), path+"{}")
	case reflect.Struct:
		w.walkStruct(s, typ, path)
	default:
		// scalar leaf: goDecodes above already checked it
	}
}

// nullableVariant returns X for `oneOf: [X, {type: null}]` (either
// order) and the non-null branch count; X is nil when that count is not 1.
func nullableVariant(alts []any) (map[string]any, int) {
	var only map[string]any
	nonNull := 0
	for _, a := range alts {
		am, _ := a.(map[string]any)
		if am == nil || am["type"] == "null" {
			continue
		}
		nonNull++
		only = am
	}
	if nonNull != 1 {
		return nil, nonNull
	}
	return only, 1
}

// goJSONFields maps a struct's JSON names to their fields (embedded
// structs flattened, `json:"-"` skipped) — the field-level twin of
// [jsonTags].
func goJSONFields(typ reflect.Type) map[string]reflect.StructField {
	out := map[string]reflect.StructField{}
	for i := 0; i < typ.NumField(); i++ {
		f := typ.Field(i)
		if f.Anonymous && f.Type.Kind() == reflect.Struct {
			for k, v := range goJSONFields(f.Type) {
				out[k] = v
			}
			continue
		}
		name := strings.Split(f.Tag.Get("json"), ",")[0]
		if name == "-" || !f.IsExported() {
			continue
		}
		if name == "" {
			name = f.Name
		}
		out[name] = f
	}
	return out
}

func (w *schemaWalker) walkStruct(s map[string]any, typ reflect.Type, path string) {
	props, _ := s["properties"].(map[string]any)
	if props == nil {
		return // free-form object; nothing to diff field-by-field
	}
	required := map[string]bool{}
	if req, ok := s["required"].([]any); ok {
		for _, r := range req {
			if name, ok := r.(string); ok {
				required[name] = true
			}
		}
	}
	fields := goJSONFields(typ)
	names := make([]string, 0, len(props))
	for name := range props {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		p := joinJSONPath(path, name)
		if w.exc[p] != "" {
			continue
		}
		f, ok := fields[name]
		if !ok {
			w.drift = append(w.drift, fmt.Sprintf("%s: spec documents it, SDK type %v does not carry it — the SDK silently drops it", p, typ))
			continue
		}
		if required[name] && strings.Contains(f.Tag.Get("json"), ",omitempty") {
			w.drift = append(w.drift, fmt.Sprintf("%s: spec marks it required, SDK tag has omitempty — a re-marshal drops a served zero value", p))
		}
		sub, _ := props[name].(map[string]any)
		w.walk(sub, f.Type, p)
	}
	for name := range fields {
		if _, ok := props[name]; !ok && w.exc[joinJSONPath(path, name)] == "" {
			w.drift = append(w.drift, fmt.Sprintf("%s: SDK type %v declares it, the spec does not document it", joinJSONPath(path, name), typ))
		}
	}
}

// TestCoveredOperationsBindToRealMethods: TestSDKCoversSpec misses a renamed or deleted Client method. Every table
// sdkMethod must resolve on *Client, and every exported *Client method must be in the table or the exemption set, so new
// methods force a spec decision.
func TestCoveredOperationsBindToRealMethods(t *testing.T) {
	t.Parallel()

	clientType := reflect.TypeOf(&Client{})

	// notSpecOperations are exported *Client methods that are
	// deliberately NOT spec operations. Add an entry only with the
	// reason it does not correspond to an HTTP operation.
	notSpecOperations := map[string]string{
		"Close": "releases the HTTP client's idle connections; no request",
	}

	// Direction 1: every tabled method must exist.
	for _, op := range coveredOperations {
		if op.sdkMethod == "" {
			t.Errorf("coveredOperations has an entry with an empty sdkMethod (%s %s)",
				op.method, op.path)
			continue
		}
		if _, ok := clientType.MethodByName(op.sdkMethod); !ok {
			t.Errorf("coveredOperations names Client.%s (%s %s), which does not exist — "+
				"the table has drifted from the code. TestSDKCoversSpec cannot catch "+
				"this: it reconciles the table against the SPEC, not against the SDK.",
				op.sdkMethod, op.method, op.path)
		}
	}

	// Direction 2: every exported method must be accounted for.
	tabled := make(map[string]bool, len(coveredOperations))
	for _, op := range coveredOperations {
		tabled[op.sdkMethod] = true
	}
	var unaccounted []string
	for i := 0; i < clientType.NumMethod(); i++ {
		name := clientType.Method(i).Name
		if tabled[name] {
			continue
		}
		if _, ok := notSpecOperations[name]; ok {
			continue
		}
		unaccounted = append(unaccounted, name)
	}
	sort.Strings(unaccounted)
	for _, name := range unaccounted {
		t.Errorf("Client.%s is exported but appears in neither coveredOperations nor "+
			"notSpecOperations. Add it to the table if it calls a spec operation, or "+
			"to notSpecOperations with the reason it does not — an unlisted method is "+
			"a spec operation nobody decided about.", name)
	}

	// A guard is worth only what it checks.
	if len(coveredOperations) == 0 {
		t.Fatal("coveredOperations is empty — this guard has gone vacuous")
	}
	if clientType.NumMethod() == 0 {
		t.Fatal("*Client has no exported methods — reflection found nothing, so " +
			"direction 2 checked nothing")
	}
}

// ─── Envelope + Flags reconciliation ────────────────────────────────

// envelopeMetaRef names the component every 2xx envelope composes through allOf; operations add `data` and `pagination`
// as siblings. Envelope[T] must carry EnvelopeMeta's properties plus the union of those siblings, as the SDK decodes
// every operation through it.
const envelopeMetaRef = "#/components/schemas/EnvelopeMeta"

// composesEnvelopeMeta reports whether schema is an allOf whose parts
// include a direct $ref to EnvelopeMeta.
func composesEnvelopeMeta(schema map[string]any) bool {
	all, _ := schema["allOf"].([]any)
	for _, part := range all {
		pm, _ := part.(map[string]any)
		if ref, _ := pm["$ref"].(string); ref == envelopeMetaRef {
			return true
		}
	}
	return false
}

// specEnvelopeProps walks every schema composing EnvelopeMeta (components, inline responses, oneOf branches) and returns
// the union of top-level property names with the sorted places declaring each; a member on one inline response changes
// the generic envelope too.
func specEnvelopeProps(t *testing.T, doc map[string]any) map[string][]string {
	t.Helper()
	meta := resolveRef(doc, envelopeMetaRef)
	if meta == nil {
		t.Fatalf("spec has no %s component — renamed? update envelopeMetaRef", envelopeMetaRef)
	}
	origins := map[string]map[string]bool{}
	note := func(prop, where string) {
		if origins[prop] == nil {
			origins[prop] = map[string]bool{}
		}
		origins[prop][where] = true
	}
	metaProps, _ := meta["properties"].(map[string]any)
	if len(metaProps) == 0 {
		t.Fatalf("%s declares no properties — the check would be vacuous", envelopeMetaRef)
	}
	for p := range metaProps {
		note(p, "EnvelopeMeta")
	}

	composers := 0
	visit := func(where string, schema map[string]any) {
		if schema == nil || !composesEnvelopeMeta(schema) {
			return
		}
		composers++
		merged := mergeSchema(doc, schema)
		props, _ := merged["properties"].(map[string]any)
		for p := range props {
			if _, fromMeta := metaProps[p]; !fromMeta {
				note(p, where)
			}
		}
	}

	schemas := resolveRef(doc, "#/components/schemas")
	for name, raw := range schemas {
		s, _ := raw.(map[string]any)
		visit(name, s)
	}
	paths, _ := doc["paths"].(map[string]any)
	for path, v := range paths {
		item, _ := v.(map[string]any)
		for method, opRaw := range item {
			op, _ := opRaw.(map[string]any)
			responses, _ := op["responses"].(map[string]any)
			for status, rRaw := range responses {
				r, _ := rRaw.(map[string]any)
				content, _ := r["content"].(map[string]any)
				mt, _ := content["application/json"].(map[string]any)
				schema, _ := mt["schema"].(map[string]any)
				if schema == nil {
					continue
				}
				where := strings.ToUpper(method) + " " + path + " " + status
				visit(where, schema)
				alts, _ := schema["oneOf"].([]any)
				for i, a := range alts {
					am, _ := a.(map[string]any)
					visit(fmt.Sprintf("%s oneOf[%d]", where, i), am)
				}
			}
		}
	}
	if composers == 0 {
		t.Fatalf("no schema in the spec composes %s — the walk found nothing to check", envelopeMetaRef)
	}

	out := make(map[string][]string, len(origins))
	for p, where := range origins {
		list := make([]string, 0, len(where))
		for w := range where {
			list = append(list, w)
		}
		sort.Strings(list)
		out[p] = list
	}
	return out
}

// specFlagsProps resolves the Flags object via EnvelopeMeta.properties.flags, whether a $ref or inline, and returns its
// property names.
func specFlagsProps(t *testing.T, doc map[string]any) map[string]bool {
	t.Helper()
	meta := resolveRef(doc, envelopeMetaRef)
	if meta == nil {
		t.Fatalf("spec has no %s component — renamed? update envelopeMetaRef", envelopeMetaRef)
	}
	props, _ := meta["properties"].(map[string]any)
	flagsRaw, _ := props["flags"].(map[string]any)
	if flagsRaw == nil {
		t.Fatalf("%s has no `flags` property — the Flags check has nothing to walk", envelopeMetaRef)
	}
	flags := mergeSchema(doc, flagsRaw)
	fp, _ := flags["properties"].(map[string]any)
	if len(fp) == 0 {
		t.Fatalf("the Flags schema behind %s.properties.flags declares no properties — the check would be vacuous", envelopeMetaRef)
	}
	out := make(map[string]bool, len(fp))
	for k := range fp {
		out[k] = true
	}
	return out
}

// describeOrigins renders where a property is declared, capped so a
// member every one of the spec's envelopes carries does not turn one
// failure line into a page.
func describeOrigins(where []string) string {
	const shown = 4
	if len(where) <= shown {
		return strings.Join(where, ", ")
	}
	return fmt.Sprintf("%s, +%d more", strings.Join(where[:shown], ", "), len(where)-shown)
}

// TestSDKEnvelopeMatchesSpec: Envelope[T] must carry exactly the top-level members the spec envelopes declare, both
// ways. A spec member with no SDK field is silently dropped for every operation; an undocumented SDK field is a wire
// shape never sent.
func TestSDKEnvelopeMatchesSpec(t *testing.T) {
	doc := loadSpec(t)
	specProps := specEnvelopeProps(t, doc)
	goProps := jsonTags(reflect.TypeOf(Envelope[json.RawMessage]{}))

	var missingInGo, missingInSpec []string
	for p, where := range specProps {
		if !goProps[p] {
			missingInGo = append(missingInGo, fmt.Sprintf("%s (declared by %s)", p, describeOrigins(where)))
		}
	}
	for p := range goProps {
		if specProps[p] == nil {
			missingInSpec = append(missingInSpec, p)
		}
	}
	sort.Strings(missingInGo)
	sort.Strings(missingInSpec)
	if len(missingInGo) > 0 {
		t.Errorf("spec envelopes declare top-level members the SDK Envelope[T] does not carry — the SDK silently drops them on every operation: %v", missingInGo)
	}
	if len(missingInSpec) > 0 {
		t.Errorf("SDK Envelope[T] declares top-level members no spec envelope documents: %v", missingInSpec)
	}
}

// TestSDKFlagsMatchSpec: the advisory Flags object must match the spec's Flags schema property-for-property, both ways.
// The decoder ignores unknown fields, so a missing SDK flag is a signal consumers can never read, not a runtime error.
func TestSDKFlagsMatchSpec(t *testing.T) {
	doc := loadSpec(t)
	specProps := specFlagsProps(t, doc)
	goProps := jsonTags(reflect.TypeOf(Flags{}))

	var missingInGo, missingInSpec []string
	for p := range specProps {
		if !goProps[p] {
			missingInGo = append(missingInGo, p)
		}
	}
	for p := range goProps {
		if !specProps[p] {
			missingInSpec = append(missingInSpec, p)
		}
	}
	sort.Strings(missingInGo)
	sort.Strings(missingInSpec)
	if len(missingInGo) > 0 {
		t.Errorf("spec Flags declares flags the SDK Flags type does not carry — the SDK silently drops them: %v", missingInGo)
	}
	if len(missingInSpec) > 0 {
		t.Errorf("SDK Flags declares flags the spec does not document: %v", missingInSpec)
	}
}

// Pins the envelope/flags walk to a synthetic document: against the real spec, a walk that skips inline responses,
// oneOf branches or inline Flags passes like a full one, since nothing drifts there today.
func TestSpecEnvelopeWalkSeesEveryComposer(t *testing.T) {
	str := map[string]any{"type": "string"}
	obj := func(props ...string) map[string]any {
		pm := map[string]any{}
		for _, p := range props {
			pm[p] = str
		}
		return map[string]any{"type": "object", "properties": pm}
	}
	composer := func(props ...string) map[string]any {
		return map[string]any{"allOf": []any{
			map[string]any{"$ref": envelopeMetaRef},
			obj(props...),
		}}
	}
	response := func(schema map[string]any) map[string]any {
		return map[string]any{"responses": map[string]any{"200": map[string]any{
			"content": map[string]any{"application/json": map[string]any{"schema": schema}},
		}}}
	}
	doc := map[string]any{
		"components": map[string]any{"schemas": map[string]any{
			"EnvelopeMeta": map[string]any{"type": "object", "properties": map[string]any{
				"as_of": str,
				"flags": obj("stale", "inline_flag"),
			}},
			"ListEnvelope": composer("data", "pagination"),
			"Unrelated":    obj("not_an_envelope_member"),
		}},
		"paths": map[string]any{
			"/inline": map[string]any{"get": response(composer("data", "inline_member"))},
			"/either": map[string]any{"get": response(map[string]any{"oneOf": []any{
				map[string]any{"$ref": "#/components/schemas/ListEnvelope"},
				composer("data", "branch_member"),
			}})},
		},
	}

	got := specEnvelopeProps(t, doc)
	want := map[string][]string{
		"as_of":         {"EnvelopeMeta"},
		"flags":         {"EnvelopeMeta"},
		"data":          {"GET /either 200 oneOf[1]", "GET /inline 200", "ListEnvelope"},
		"pagination":    {"ListEnvelope"},
		"inline_member": {"GET /inline 200"},
		"branch_member": {"GET /either 200 oneOf[1]"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("envelope walk\n got: %v\nwant: %v", got, want)
	}

	flags := specFlagsProps(t, doc)
	wantFlags := map[string]bool{"stale": true, "inline_flag": true}
	if !reflect.DeepEqual(flags, wantFlags) {
		t.Errorf("inline Flags walk\n got: %v\nwant: %v", flags, wantFlags)
	}
}

// TestProblemJSONMatchesSpec is the error-path twin of TestSDKSchemasMatchSpec; the `data` walk never reaches the
// `Problem` schema. Both ways: a spec member the SDK does not decode is unreadable; an SDK tag the spec omits is
// untrustworthy.
func TestProblemJSONMatchesSpec(t *testing.T) {
	doc := loadSpec(t)
	comps, _ := doc["components"].(map[string]any)
	schemas, _ := comps["schemas"].(map[string]any)
	problem, _ := schemas["Problem"].(map[string]any)
	if problem == nil {
		t.Fatal("spec has no components.schemas.Problem")
	}
	props, _ := problem["properties"].(map[string]any)
	if len(props) == 0 {
		t.Fatal("spec Problem schema has no properties")
	}
	specProps := map[string]bool{}
	for name := range props {
		specProps[name] = true
	}
	sdkTags := jsonTags(reflect.TypeOf(problemJSON{}))

	var missing, extra []string
	for name := range specProps {
		if !sdkTags[name] {
			missing = append(missing, name)
		}
	}
	for name := range sdkTags {
		if !specProps[name] {
			extra = append(extra, name)
		}
	}
	sort.Strings(missing)
	sort.Strings(extra)
	if len(missing) > 0 {
		t.Errorf("spec Problem members the SDK does not decode: %v", missing)
	}
	if len(extra) > 0 {
		t.Errorf("SDK problemJSON tags the spec Problem schema does not document: %v", extra)
	}
}

// ─── Request-side reconciliation ────────────────────────────────────

// sdkRequestHeaders maps "SDKMethod Header-Name" to the request field carrying it; every `in: header` parameter of a
// covered operation needs an entry, since a header the SDK cannot send is a server requirement no caller can meet
// (X-Reason on CreateKey 400'd).
// send makes the call with the header's value v, so the guard proves it reaches the wire; sentBy instead names the
// sibling method of the same operation that sends it, for a convenience method that deliberately does not.
var sdkRequestHeaders = map[string]struct {
	req    any
	field  string
	send   func(ctx context.Context, c *Client, v string) error
	sentBy string
}{
	"CreateKey Idempotency-Key": {req: CreateKeyRequest{}, field: "IdempotencyKey", send: func(ctx context.Context, c *Client, v string) error {
		_, err := c.CreateKey(ctx, CreateKeyRequest{Label: "l", IdempotencyKey: v})
		return err
	}},
	"CreateKey X-Reason": {req: CreateKeyRequest{}, field: "Reason", send: func(ctx context.Context, c *Client, v string) error {
		_, err := c.CreateKey(ctx, CreateKeyRequest{Label: "l", Reason: v})
		return err
	}},
	"AdminCreateKey X-Reason": {req: AdminCreateKeyRequest{}, field: "Reason", send: func(ctx context.Context, c *Client, v string) error {
		_, err := c.AdminCreateKey(ctx, AdminCreateKeyRequest{Identifier: "acct:x", Account: "x", Label: "l", Reason: v})
		return err
	}},
	"RevokeKeyWithReason X-Reason": {send: func(ctx context.Context, c *Client, v string) error {
		return c.RevokeKeyWithReason(ctx, "kid_00000000000000a1", v)
	}},
	"RevokeKey X-Reason": {sentBy: "RevokeKeyWithReason"},
}

// sentHeader runs send against a capturing server and returns the named request header and the request body.
func sentHeader(t *testing.T, send func(context.Context, *Client, string) error, header, value string) (string, string) {
	t.Helper()
	var got, body string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Get(header)
		b, _ := io.ReadAll(r.Body)
		body = string(b)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer ts.Close()
	_ = send(context.Background(), New(Options{BaseURL: ts.URL}), value) // the reply is not the subject here
	return got, body
}

// specHeaderParams returns the header parameter names of one operation,
// following components/parameters $refs.
func specHeaderParams(doc map[string]any, method, path string) []string {
	paths, _ := doc["paths"].(map[string]any)
	item, _ := paths[path].(map[string]any)
	op, _ := item[strings.ToLower(method)].(map[string]any)
	params, _ := op["parameters"].([]any)
	var out []string
	for _, raw := range params {
		p, _ := raw.(map[string]any)
		if ref, ok := p["$ref"].(string); ok {
			p = resolveRef(doc, ref)
		}
		if p["in"] == "header" {
			name, _ := p["name"].(string)
			out = append(out, name)
		}
	}
	return out
}

// TestSDKSendsEverySpecRequestHeader — every header parameter the spec
// declares on an SDK-covered operation has a request field that carries
// it (a string, kept out of the JSON body), and no table entry is stale.
func TestSDKSendsEverySpecRequestHeader(t *testing.T) {
	doc := loadSpec(t)
	used := map[string]bool{}
	for _, c := range coveredOperations {
		for _, header := range specHeaderParams(doc, c.method, c.path) {
			key := c.sdkMethod + " " + header
			used[key] = true
			entry, ok := sdkRequestHeaders[key]
			if !ok {
				t.Errorf("spec declares header %q on %s %s but Client.%s has no way to send it — "+
					"add a request field and an sdkRequestHeaders entry", header, c.method, c.path, c.sdkMethod)
				continue
			}
			if entry.sentBy != "" {
				if sib := sdkRequestHeaders[entry.sentBy+" "+header]; sib.send == nil {
					t.Errorf("%s: sentBy %s, which has no sending entry for %s", key, entry.sentBy, header)
				}
				continue
			}
			if entry.send == nil {
				t.Errorf("%s: no send func, so nothing proves the header reaches the wire", key)
				continue
			}
			const probe = "probe-value-7f3a"
			if got, body := sentHeader(t, entry.send, header, probe); got != probe || strings.Contains(body, probe) {
				t.Errorf("%s: sent %s = %q (body %q), want %q in the header only", key, header, got, body, probe)
			}
			if entry.req == nil {
				continue
			}
			f, ok := reflect.TypeOf(entry.req).FieldByName(entry.field)
			if !ok {
				t.Errorf("%s: %T has no field %s", key, entry.req, entry.field)
				continue
			}
			if f.Type.Kind() != reflect.String || f.Tag.Get("json") != "-" {
				t.Errorf("%s: %T.%s must be a string tagged json:\"-\" (header, not body); got %s %q",
					key, entry.req, entry.field, f.Type, f.Tag.Get("json"))
			}
		}
	}
	for key := range sdkRequestHeaders {
		if !used[key] {
			t.Errorf("sdkRequestHeaders entry %q matches no header parameter in the spec — stale", key)
		}
	}
	if len(used) == 0 {
		t.Fatal("no covered operation declares a header parameter — this guard has gone vacuous")
	}
}
