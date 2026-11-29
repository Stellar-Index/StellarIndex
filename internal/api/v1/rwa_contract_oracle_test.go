package v1_test

import (
	"testing"

	v1 "github.com/Stellar-Index/StellarIndex/internal/api/v1"
	"github.com/Stellar-Index/StellarIndex/internal/storage/clickhouse"
	"github.com/Stellar-Index/StellarIndex/internal/storage/timescale"
)

// rwaDeRWAServer is the deRWA listing-arm server of TestRWADeRWA_AdmittedByContractNeverByCode with an oracle stream and the
// two history legs wired: both deRWA contracts are listed, and the impostor calls itself deJTRSY on chain.
func rwaDeRWAServer(t *testing.T, oracle *rwaOracleStub, supply v1.TokenSupplyReader, history v1.RWAOracleHistoryReader) *v1.Server {
	t.Helper()
	ids := []string{rwaDeJTRSY, rwaDeJAAA, rwaDeJTRSYImpostor}
	rows := map[string]timescale.AssetRow{}
	decimals := map[string]uint32{}
	for _, id := range ids {
		rows[id] = rwaContractRow(id, nil)
		decimals[id] = 18
	}
	return v1.New(v1.Options{
		Sep1Cache: &stubSep1BoundReader{},
		Directory: &stubDirectoryReader{entries: map[string]timescale.DirectoryEntry{}},
		AssetsReader: &rwaListStub{
			stubAssetsReaderExt: &stubAssetsReaderExt{},
			byIssuer:            map[string][]timescale.AssetRow{},
		},
		RWAContracts: &stubRWAContractReader{accounts: 18000},
		RWAListings: &stubRWAListings{rows: []timescale.ListingEntry{
			listed(rwaDeJTRSY, "dejtrsy", "dejtrsy", "1.02"),
			listed(rwaDeJAAA, "dejaaa", "dejaaa", "1.05"),
			listed(rwaDeJTRSYImpostor, "dejtrsy-x", "dejtrsy", "1.02"),
		}},
		ContractCatalogue: &stubContractCatalogue{rows: rows},
		TokenSymbol: &stubTokenSymbols{byID: map[string]string{
			rwaDeJTRSY: "deJTRSY", rwaDeJAAA: "deJAAA", rwaDeJTRSYImpostor: "deJTRSY",
		}},
		TokenSupply:           supply,
		TokenDecimals:         &stubTokenDecimalsRdr{byID: decimals},
		NonstandardDecimals:   confirmedNonstandardDecimals(t, decimals),
		Oracle:                oracle,
		OracleHistory:         history,
		MinMarketCapVolumeUSD: 1000,
	})
}

// TestRWAContractOracle_ValuesTheBoundAddressOnItsFeed: on /v1/rwa/assets the deJTRSY contract is reference-valued on
// rwa:deJTRSY as an oracle NAV, exactly (8,763,619.9747… tokens × 1.0315), and the market cap is not that figure. The
// impostor wearing the deJTRSY symbol, with the same feed in the stream, is never handed it.
func TestRWAContractOracle_ValuesTheBoundAddressOnItsFeed(t *testing.T) {
	oracle := rwaOracle(t, rwaOracleRow(t, "redstone", "rwa:deJTRSY", "fiat:USD", "103150000", 8))
	srv := rwaDeRWAServer(t, oracle, &stubTokenSupplies{byID: map[string]string{
		rwaDeJTRSY: rwaDeJTRSYSupply, rwaDeJAAA: rwaDeJTRSYSupply, rwaDeJTRSYImpostor: rwaDeJTRSYSupply,
	}}, nil)
	view := getRWA(t, srv)

	a, ok := assetByContract(view, rwaDeJTRSY)
	if !ok {
		t.Fatalf("deJTRSY not served; refused %+v", view.Refused)
	}
	if a.Reference == nil || a.Reference.Provenance != v1.RWAReferenceOracleNAV || a.Reference.Feed != "rwa:deJTRSY" || a.Reference.PriceUSD != "1.03150000" {
		t.Fatalf("deJTRSY reference = %+v, want the rwa:deJTRSY oracle NAV", a.Reference)
	}
	if got := a.ReferenceValuation.ValueUSD; got == nil || *got != "9039674.00" {
		t.Errorf("deJTRSY reference valuation = %+v, want 9039674.00 (8763619.97… × 1.0315, exact)", a.ReferenceValuation)
	}
	if a.Valuation.MarketCapUSD != nil && *a.Valuation.MarketCapUSD == "9039674.00" {
		t.Error("the oracle reference reached the market cap")
	}
	if _, served := assetByContract(view, rwaDeJTRSYImpostor); served {
		t.Error("the deJTRSY impostor was admitted")
	}
	// deJAAA is bound, but the stream carries no rwa:deJAAA row: refused, not handed to the listing price.
	if b, ok := assetByContract(view, rwaDeJAAA); ok && (b.Reference != nil || b.ReferenceValuation.Status != v1.RWAPremiumNoReference) {
		t.Errorf("deJAAA without its feed = %+v / %q, want %s", b.Reference, b.ReferenceValuation.Status, v1.RWAPremiumNoReference)
	}
	feeds := map[string]string{}
	for _, b := range view.Definition.BoundContractInstruments {
		feeds[b.ContractID] = b.Feed
	}
	if feeds[rwaDeJTRSY] != "rwa:deJTRSY" || feeds[rwaDeJAAA] != "rwa:deJAAA" {
		t.Errorf("bound_contract_instruments feeds = %v, want each deRWA address with its feed", feeds)
	}
}

// TestRWAHistory_ContractMemberValuedOnItsBoundFeed: /v1/rwa/history values the deJTRSY contract from its own flow log
// (keyed on the contract address, scaled by its 18 on-chain decimals) times the rwa:deJTRSY day close. A contract bound
// to no feed is not silently dropped: here deJAAA has a feed but no day buckets, so it is counted as such.
func TestRWAHistory_ContractMemberValuedOnItsBoundFeed(t *testing.T) {
	supply := &stubFlowSupply{days: []clickhouse.SupplyFlowDay{
		histFlow(rwaDeJTRSY, 1, "2000000000000000000000"), // 2,000 tokens at 18 dp
		histFlow(rwaDeJAAA, 1, "1000000000000000000000"),
	}}
	history := &stubOracleHistory{rows: []timescale.OracleDayPoint{
		histOracle("redstone", "deJTRSY", 1, 103000000),
		histOracle("redstone", "deJTRSY", 2, 103150000),
	}}
	srv := rwaDeRWAServer(t, rwaOracle(t), supply, history)
	v := getRWAHistory(t, srv, "?timeframe=all&group_by=issuer")
	if len(v.Points) != 2 || v.Points[0].ValueUSD != "2060.00" || v.Points[1].ValueUSD != "2063.00" {
		t.Fatalf("points = %+v, want 2060.00 then 2063.00 (2,000 × 1.03, × 1.0315)", v.Points)
	}
	if !v.Points[0].LowerBound || v.Members != 1 {
		t.Errorf("members = %d, lower_bound = %v; want 1 member and a lower bound (deJAAA unvalued)", v.Members, v.Points[0].LowerBound)
	}
	if !hasExclusion(v, "no_reference_history", 1) || hasExclusion(v, "contract_not_bound", 1) {
		t.Errorf("excluded = %+v, want deJAAA as no_reference_history and no contract_not_bound", v.Excluded)
	}
	if len(v.Groups) != 1 || v.Groups[0].Key != rwaDeJTRSY || v.Groups[0].Issuer != "" {
		t.Errorf("issuer groups = %+v, want one keyed on the deJTRSY address", v.Groups)
	}
}
