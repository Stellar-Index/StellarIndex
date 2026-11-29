// Copyright (c) 2026 Stellar Index contributors.
// SPDX-License-Identifier: Apache-2.0

package protocolincidents

import (
	"encoding/json"
	"math/big"
	"os"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/Stellar-Index/StellarIndex/internal/canonical"
)

func mustAll(t *testing.T) []Incident {
	t.Helper()
	all, err := All()
	if err != nil {
		t.Fatalf("embedded records: %v", err)
	}
	return all
}

func TestEmbeddedRecords_LoadNewestFirst(t *testing.T) {
	all := mustAll(t)
	got := make([]string, len(all))
	for i, inc := range all {
		got[i] = inc.ID
	}
	want := []string{"2026-08-25-comet-pool-exploit", "2026-02-22-yieldblox-pool-oracle-exploit"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("ids = %v, want %v", got, want)
	}
}

// Every figure a reader sees as a number keeps its identity and basis; an estimate never stands in
// for a token amount or a total.
func TestEmbeddedRecords_FigureInvariants(t *testing.T) {
	for _, inc := range mustAll(t) {
		keys := map[string]Figure{}
		for _, f := range inc.Figures {
			keys[f.Key] = f
		}
		headlines := 0
		for _, f := range inc.Figures {
			switch f.Basis {
			case BasisProvedOnchain:
				if f.Asset == nil || (f.Asset.Asset == "" && f.Asset.Contract == "") {
					t.Errorf("%s/%s: proved figure without asset identity", inc.ID, f.Key)
				}
			case BasisEstimate:
				if f.Currency != "USD" || f.PriceBasis == "" || f.Headline {
					t.Errorf("%s/%s: estimate must be USD, name its price basis and never headline", inc.ID, f.Key)
				}
			default:
				t.Errorf("%s/%s: basis %q", inc.ID, f.Key, f.Basis)
			}
			for _, p := range f.Parts {
				if keys[p].Basis != BasisProvedOnchain {
					t.Errorf("%s/%s: total includes non-proved part %s", inc.ID, f.Key, p)
				}
			}
			if f.Headline {
				headlines++
			}
		}
		if headlines == 0 {
			t.Errorf("%s: no headline figure", inc.ID)
		}
	}
}

func TestEmbeddedRecords_TimelineAndReferences(t *testing.T) {
	allowed := referenceAllowlist(t)
	for _, inc := range mustAll(t) {
		for i, e := range inc.Timeline {
			if !txHashRE.MatchString(e.TxHash) {
				t.Errorf("%s timeline[%d]: tx hash %q", inc.ID, i, e.TxHash)
			}
			if i > 0 && e.Ledger < inc.Timeline[i-1].Ledger {
				t.Errorf("%s timeline[%d]: ledger %d before %d", inc.ID, i, e.Ledger, inc.Timeline[i-1].Ledger)
			}
		}
		for _, r := range inc.References {
			if !strings.HasPrefix(r.URL, "https://") {
				t.Errorf("%s: reference %q is not https", inc.ID, r.URL)
			}
			if !allowed[r.URL] {
				t.Errorf("%s: reference %s is not in data/reference-allowlist.txt", inc.ID, r.URL)
			}
		}
	}
}

// The EURC reserve and BLND are identified by deriving each asset's mainnet SAC, not by their code.
func TestEmbeddedRecords_DerivedAssetIdentities(t *testing.T) {
	want := map[string]string{
		"EURC-GDHU6WRG4IEQXM5NZ4BMPKOXHW76MZM4Y2IEMFDVXBSDP6SJY4ITNPP2": "CDTKPWPLOURQA2SGTKTUQOWRCBZEORB4BWBOMJ3D3ZTQQSGE5F6JBQLV",
		"BLND-GDJEHTBE6ZHUXSWFI642DCGLUOECLHPF3KSXHPXTSTJ7E3JF6MQ5EZYY": "CD25MNVTZDL4Y3XBCPCJXGXATV5WUHHOWMYFF4YBEGU5FCPGMYTVG5JY",
	}
	for id, contract := range want {
		a, err := canonical.ParseAsset(id)
		if err != nil {
			t.Fatal(err)
		}
		if sac, err := a.SacContractID(); err != nil || sac != contract {
			t.Errorf("SAC of %s = %s (%v), want %s", id, sac, err, contract)
		}
	}
	found := map[string]bool{}
	for _, inc := range mustAll(t) {
		for _, f := range inc.Figures {
			if f.Asset != nil && want[f.Asset.Asset] != "" {
				found[f.Asset.Asset] = f.Asset.Contract == want[f.Asset.Asset]
			}
		}
	}
	for id := range want {
		if !found[id] {
			t.Errorf("no figure carries %s with its SAC", id)
		}
	}
}

// referenceAllowlist reads data/reference-allowlist.txt: a reference is added only by listing it there too.
func referenceAllowlist(t *testing.T) map[string]bool {
	t.Helper()
	raw, err := os.ReadFile("data/reference-allowlist.txt")
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]bool{}
	for _, line := range strings.Split(string(raw), "\n") {
		if line = strings.TrimSpace(line); line != "" && !strings.HasPrefix(line, "#") {
			out[line] = true
		}
	}
	return out
}

// derivedEstimate restates an estimate's inputs; every number here must also appear in its price_basis.
type derivedEstimate struct {
	prices  map[string]string // valued figure key -> unit price in USD
	addends []string          // USD values summed as given
	scale   int64             // multiplier applied before rounding (1 when none)
	roundTo string            // half-up rounding unit
}

var derivedEstimates = map[string]derivedEstimate{
	"borrowed_value_at_oracle": {prices: map[string]string{"borrowed_xlm": "0.1609348", "borrowed_usdc": "1"}, roundTo: "0.01"},
	"supplier_loss_value":      {addends: []string{"9570288.99", "982381.38", "15743.65"}, roundTo: "0.01"},
	"backstop_lp_drawn_value":  {prices: map[string]string{"backstop_lp_drawn": "0.3696"}, roundTo: "0.01"},
	"collateral_market_value":  {prices: map[string]string{"collateral_ustry": "1.0574237"}, roundTo: "0.01"},
	"collateral_pool_value":    {prices: map[string]string{"collateral_ustry": "106.737283"}, roundTo: "0.01"},
	"pool_value_start":         {prices: map[string]string{"pool_usdc_start": "1"}, scale: 5, roundTo: "100000"},
}

// Every estimate is recomputed from its stated inputs and rounding rule.
func TestEmbeddedRecords_EstimatesRecomputeFromInputs(t *testing.T) {
	rat := func(s string) *big.Rat {
		r, ok := new(big.Rat).SetString(s)
		if !ok {
			t.Fatalf("bad decimal %q", s)
		}
		return r
	}
	seen := 0
	for _, inc := range mustAll(t) {
		amounts := map[string]string{}
		for _, f := range inc.Figures {
			amounts[f.Key] = f.Amount
		}
		for _, f := range inc.Figures {
			if f.Basis != BasisEstimate {
				continue
			}
			d, ok := derivedEstimates[f.Key]
			if !ok {
				t.Errorf("%s/%s: estimate has no recomputation in derivedEstimates", inc.ID, f.Key)
				continue
			}
			seen++
			sum := new(big.Rat)
			for k, p := range d.prices {
				if !strings.Contains(f.PriceBasis, p) || !slices.Contains(f.Values, k) {
					t.Errorf("%s/%s: price %s for %s is not stated in price_basis or values", inc.ID, f.Key, p, k)
				}
				sum.Add(sum, new(big.Rat).Mul(rat(amounts[k]), rat(p)))
			}
			for _, a := range d.addends {
				if !strings.Contains(f.PriceBasis, a) {
					t.Errorf("%s/%s: addend %s is not stated in price_basis", inc.ID, f.Key, a)
				}
				sum.Add(sum, rat(a))
			}
			if d.scale > 0 {
				sum.Mul(sum, new(big.Rat).SetInt64(d.scale))
			}
			unit := rat(d.roundTo)
			q := new(big.Rat).Quo(sum, unit)
			q.Add(q, big.NewRat(1, 2))
			n := new(big.Int).Quo(q.Num(), q.Denom()) // floor; values are positive
			got := new(big.Rat).Mul(new(big.Rat).SetInt(n), unit)
			if got.Cmp(rat(f.Amount)) != 0 {
				t.Errorf("%s/%s: amount %s, recomputed %s", inc.ID, f.Key, f.Amount, got.FloatString(2))
			}
		}
	}
	if seen != len(derivedEstimates) {
		t.Errorf("checked %d estimates, derivedEstimates lists %d", seen, len(derivedEstimates))
	}
}

// Links appear only in references: serialise everything else and look for one.
func TestEmbeddedRecords_NoLinkOutsideReferences(t *testing.T) {
	for _, inc := range mustAll(t) {
		inc.References = nil
		raw, err := json.Marshal(inc)
		if err != nil {
			t.Fatal(err)
		}
		if linkRE.Match(raw) {
			t.Errorf("%s carries a link outside references", inc.ID)
		}
	}
}

func TestEmbeddedRecords_FiguresSerialiseAsStrings(t *testing.T) {
	for _, inc := range mustAll(t) {
		raw, err := json.Marshal(inc)
		if err != nil {
			t.Fatal(err)
		}
		var generic struct {
			Figures []map[string]any `json:"figures"`
		}
		if err := json.Unmarshal(raw, &generic); err != nil {
			t.Fatal(err)
		}
		for _, f := range generic.Figures {
			if _, ok := f["amount"].(string); !ok {
				t.Errorf("%s/%v: amount is %T, want string", inc.ID, f["key"], f["amount"])
			}
		}
	}
}

func TestFilter(t *testing.T) {
	all := mustAll(t)
	if got := Filter(all, "comet", ""); len(got) != 1 || got[0].ID != "2026-08-25-comet-pool-exploit" {
		t.Errorf("protocol=comet: %v", got)
	}
	if got := Filter(all, "blend", ""); len(got) != 2 {
		t.Errorf("protocol=blend: %d records, want 2", len(got))
	}
	if got := Filter(all, "", "CCCCIQSDILITHMM7PBSLVDT5MISSY7R26MNZXCX4H7J5JQ5FPIYOGYFS"); len(got) != 1 {
		t.Errorf("contract=YieldBlox pool: %d records, want 1", len(got))
	}
	if got := Filter(all, "soroswap", ""); got == nil || len(got) != 0 {
		t.Errorf("protocol=soroswap: %v, want an empty non-nil list", got)
	}
}

// validRecord is the smallest record Validate accepts; each case below breaks one rule.
func validRecord() Incident {
	usdc := &AssetRef{
		Asset:    "USDC-GA5ZSEJYB37JRC5AVCIA5MOP4RHTM335X2KGX3IHOJAPP5RE34K4KZVN",
		Contract: "CCW67TSZV3SSS2HXMBQ5JFGCKJNXKZM7UQUWUZPUTHXSTZLEO7SJMI75",
		Code:     "USDC",
	}
	// A fresh decode, so a case's mutation never reaches the cached records.
	raw, _ := dataFS.ReadFile("data/2026-02-22-yieldblox-pool-oracle-exploit.json")
	var inc Incident
	_ = json.Unmarshal(raw, &inc)
	inc.Figures = []Figure{
		{Key: "a", Label: "a", Asset: usdc, Amount: "1.5", Basis: BasisProvedOnchain, Headline: true},
		{Key: "b", Label: "b", Asset: usdc, Amount: "2", Basis: BasisProvedOnchain},
		{Key: "total", Label: "total", Asset: usdc, Amount: "3.5", Basis: BasisProvedOnchain, Parts: []string{"a", "b"}},
		{Key: "a_usd", Label: "a in USD", Currency: "USD", Amount: "1.5", Basis: BasisEstimate, PriceBasis: "USDC at 1", Values: []string{"a"}},
	}
	return inc
}

func TestValidate_RejectsBrokenRecords(t *testing.T) {
	if err := Validate(validRecord()); err != nil {
		t.Fatalf("baseline record rejected: %v", err)
	}
	cases := map[string]func(*Incident){
		"code alone": func(i *Incident) { i.Figures[0].Asset = &AssetRef{Code: "USDC"} },
		"contract is not the SAC": func(i *Incident) {
			i.Figures[0].Asset = &AssetRef{Asset: "USDC-GA5ZSEJYB37JRC5AVCIA5MOP4RHTM335X2KGX3IHOJAPP5RE34K4KZVN", Contract: "CAS3J7GYLGXMF6TDJBBYYSE3HQ6BBSMLNUQ34T6TZMYMW2EVH34XOWMA", Code: "USDC"}
		},
		"float amount":           func(i *Incident) { i.Figures[0].Amount = "1e6" },
		"negative amount":        func(i *Incident) { i.Figures[0].Amount = "-1" },
		"estimate in a total":    func(i *Incident) { i.Figures[2].Parts = []string{"a", "a_usd"} },
		"parts do not sum":       func(i *Incident) { i.Figures[2].Amount = "3.4" },
		"estimate as headline":   func(i *Incident) { i.Figures[3].Headline = true },
		"estimate without basis": func(i *Incident) { i.Figures[3].PriceBasis = "" },
		"estimate values an estimate": func(i *Incident) {
			i.Figures = append(i.Figures, Figure{Key: "c", Label: "c", Currency: "USD", Amount: "1", Basis: BasisEstimate, PriceBasis: "x", Values: []string{"a_usd"}})
		},
		"estimate with a token":       func(i *Incident) { i.Figures[3].Asset = i.Figures[0].Asset },
		"lower bound without exclude": func(i *Incident) { i.Figures[0].LowerBound = true },
		"short tx hash":               func(i *Incident) { i.Timeline[0].TxHash = "abc" },
		"uppercase tx hash":           func(i *Incident) { i.Timeline[0].TxHash = strings.ToUpper(i.Timeline[0].TxHash) },
		"ledgers out of order": func(i *Incident) {
			i.Timeline[0], i.Timeline[1] = i.Timeline[1], i.Timeline[0]
		},
		"window not the timeline span": func(i *Incident) { i.Window.LastLedger++ },
		"link in text":                 func(i *Incident) { i.Timeline[0].Text = "see https://example.com" },
		"address in text": func(i *Incident) {
			i.Timeline[0].Text = "sent to GA5ZSEJYB37JRC5AVCIA5MOP4RHTM335X2KGX3IHOJAPP5RE34K4KZVN"
		},
		"http reference":         func(i *Incident) { i.References[0].URL = "http://example.com" },
		"two-sentence mechanism": func(i *Incident) { i.Mechanism = "One. Two." },
		"unknown role":           func(i *Incident) { i.Affected[0].Role = "victim" },
		"statement without reference": func(i *Incident) {
			i.Followups = []Followup{{Date: i.Date, Source: SourcePublicStatement, Text: "said so"}}
		},
	}
	for name, breakIt := range cases {
		t.Run(name, func(t *testing.T) {
			inc := validRecord()
			breakIt(&inc)
			if err := Validate(inc); err == nil {
				t.Fatal("Validate accepted a broken record")
			}
		})
	}
}

func TestParse_RejectsUnknownFieldsAndMisnamedFiles(t *testing.T) {
	good, err := dataFS.ReadFile("data/2026-08-25-comet-pool-exploit.json")
	if err != nil {
		t.Fatal(err)
	}
	unknown := strings.Replace(string(good), `"revision": 1,`, `"revision": 1, "total_usd": "1",`, 1)
	if _, err := parse(fstest.MapFS{"data/2026-08-25-comet-pool-exploit.json": {Data: []byte(unknown)}}); err == nil {
		t.Error("unknown field accepted")
	}
	if _, err := parse(fstest.MapFS{"data/other.json": {Data: good}}); err == nil {
		t.Error("file not named after its id accepted")
	}
}
