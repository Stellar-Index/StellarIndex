package v1_test

import (
	"math/big"
	"net/http"
	"strings"
	"testing"
	"time"

	v1 "github.com/Stellar-Index/StellarIndex/internal/api/v1"
	"github.com/Stellar-Index/StellarIndex/internal/canonical"
	"github.com/Stellar-Index/StellarIndex/internal/storage/timescale"
)

// spikoEurSAFOContract is the address internal/rwa binds to Spiko's eurSAFO series.
const spikoEurSAFOContract = "CBOOCGZSVRSZFRE4U2NWR2B4RXYVJWRCBTGOUD2JPI2TDJPWMTJX7FZP"

// issuerNAVRow is a stored issuer-NAV row at 8 dp, dated its valuation instant.
func issuerNAVRow(t *testing.T, source, symbol, ccy string, scaled int64, at time.Time) canonical.OracleUpdate {
	t.Helper()
	asset, err := canonical.NewOracleRawAsset(symbol)
	if err != nil {
		t.Fatal(err)
	}
	quote, err := canonical.NewFiatAsset(ccy)
	if err != nil {
		t.Fatal(err)
	}
	return canonical.OracleUpdate{Source: source, Timestamp: at, Asset: asset, Quote: quote, Price: canonical.NewAmount(big.NewInt(scaled)), Decimals: 8}
}

func eurFX(at time.Time) v1.FXHistoryReader {
	return &tickerFXHistoryReader{byTicker: map[string][]v1.FXQuotePoint{
		"EUR": {{Bucket: at, RateUSDText: "0.909090909", InverseUSDText: "1.10", Source: "ecb"}},
	}}
}

// rwaSpikoServer serves Spiko's admitted eurSAFO contract, 1,000 tokens at 5 dp with an observed market price of 1.074.
func rwaSpikoServer(t *testing.T, contract string, oracle *rwaOracleStub, fx v1.FXHistoryReader) *v1.Server {
	t.Helper()
	return v1.New(v1.Options{
		Listings:  rwaNothingListed,
		Sep1Cache: &stubSep1BoundReader{},
		Directory: &stubDirectoryReader{entries: map[string]timescale.DirectoryEntry{contract: recognisedContract(contract, "Spiko")}},
		AssetsReader: &rwaListStub{
			stubAssetsReaderExt: &stubAssetsReaderExt{},
			byIssuer:            map[string][]timescale.AssetRow{},
		},
		RWAContracts:          &stubRWAContractReader{contracts: []timescale.DirectoryEntry{recognisedContract(contract, "Spiko")}, accounts: 18000},
		ContractCatalogue:     &stubContractCatalogue{rows: map[string]timescale.AssetRow{contract: rwaContractRow(contract, sptr("1.0740000000"))}},
		TokenSymbol:           &stubTokenSymbols{byID: map[string]string{contract: "eurSAFO"}},
		TokenSupply:           &stubTokenSupplies{byID: map[string]string{contract: "100000000"}},
		TokenDecimals:         &stubTokenDecimalsRdr{byID: map[string]uint32{contract: 5}},
		NonstandardDecimals:   confirmedNonstandardDecimals(t, map[string]uint32{contract: 5}),
		Oracle:                oracle,
		FXHistory:             fx,
		MinMarketCapVolumeUSD: 1000,
	})
}

// rwaEUROBServer serves Etherfuse's EUROB (classic, bound in internal/rwa) with no market price, beside the oracle stream and FX.
func rwaEUROBServer(t *testing.T, oracle *rwaOracleStub, fx v1.FXHistoryReader) *v1.Server {
	t.Helper()
	rows := map[string][]timescale.AssetRow{rwaGoodIssuer: {rwaRow("EUROB", rwaGoodIssuer, nil, 412)}}
	return v1.New(v1.Options{
		Listings:  rwaNothingListed,
		Sep1Cache: &stubSep1BoundReader{bound: []timescale.Sep1BoundCurrency{rwaBound("EUROB", rwaGoodIssuer, "etherfuse.com", "bond")}},
		Directory: &stubDirectoryReader{entries: map[string]timescale.DirectoryEntry{rwaGoodIssuer: recognisedIssuer(rwaGoodIssuer, "Etherfuse")}},
		Oracle:    oracle,
		FXHistory: fx,
		AssetsReader: &rwaListStub{
			stubAssetsReaderExt: &stubAssetsReaderExt{},
			byIssuer:            rows,
			supply:              rwaSupplyFor(rows),
		},
	})
}

// TestRWAAssets_IssuerNAVValuesTheBoundClassic is the served contract of the issuer NAV arm: EUROB is valued at
// supply × NAV × FX in exact arithmetic, dated the NAV's own instant, named as an issuer NAV with its source, endpoint and FX
// rate, carries no premium, and leaves every market-basis field exactly as it is without the NAV.
func TestRWAAssets_IssuerNAVValuesTheBoundClassic(t *testing.T) {
	at := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	fxDay := time.Now().UTC().Truncate(24 * time.Hour).Add(-24 * time.Hour)
	with := getRWA(t, rwaEUROBServer(t, rwaOracle(t, issuerNAVRow(t, "etherfuse", "EUROB", "EUR", 103380600, at)), eurFX(fxDay)))
	without := getRWA(t, rwaEUROBServer(t, rwaOracle(t), eurFX(fxDay)))
	a, ok := rwaByCode(t, with)["EUROB"]
	if !ok || len(without.Assets) != 1 {
		t.Fatalf("assets = %v / %v, want EUROB", rwaAssetIDs(with), rwaAssetIDs(without))
	}
	r := a.Reference
	if r == nil || r.Provenance != v1.RWAReferenceIssuerNAV {
		t.Fatalf("reference = %+v (status %q), want %s", r, a.ReferenceValuation.Status, v1.RWAReferenceIssuerNAV)
	}
	if r.Source != "etherfuse" || r.Credit != "Etherfuse" || r.Feed != "raw:EUROB" || r.Quote != "fiat:USD" || r.PriceUSD != "1.1371866" || r.Stale {
		t.Errorf("reference = %+v", r)
	}
	if !time.Time(r.AsOf).Equal(at) {
		t.Errorf("as_of = %v, want the NAV's own instant %v", time.Time(r.AsOf), at)
	}
	n := r.IssuerNAV
	if n == nil || n.Value != "1.033806" || n.Currency != "EUR" || n.SourceURL != "https://api.etherfuse.com/lookup/stablebonds" ||
		n.FXRateUSD == nil || *n.FXRateUSD != "1.10" || n.FXAsOf == nil || !time.Time(*n.FXAsOf).Equal(fxDay) {
		t.Errorf("issuer_nav = %+v", n)
	}
	// 1,233,621.8 tokens × 1.033806 × 1.10, rounded once.
	want := new(big.Rat).Mul(big.NewRat(12336218, 10), big.NewRat(1033806, 1000000))
	want.Mul(want, big.NewRat(11, 10))
	if got := optString(a.ReferenceValuation.ValueUSD); got != want.FloatString(2) {
		t.Errorf("reference value = %s, want %s", got, want.FloatString(2))
	}
	if a.Premium.Status != v1.RWAPremiumReferenceNotOracleIssuerNAV {
		t.Errorf("premium = %+v, want %s", a.Premium, v1.RWAPremiumReferenceNotOracleIssuerNAV)
	}
	if got, w := renderValuation(a.Valuation), renderValuation(without.Assets[0].Valuation); got != w {
		t.Errorf("market basis moved with the issuer NAV: %s, without it %s", got, w)
	}
	if got, w := optString(with.Summary.MarketCapUSD), optString(without.Summary.MarketCapUSD); got != w {
		t.Errorf("summary market_cap_usd = %s with the issuer NAV, %s without", got, w)
	}
}

// TestRWAAssets_IssuerNAVNeverConvertedAtAStaleRate: a EUR NAV whose newest EUR rate is past the FX path's six-day bound is
// refused, not converted at the old rate, and no FX rate at all refuses it the same way.
func TestRWAAssets_IssuerNAVNeverConvertedAtAStaleRate(t *testing.T) {
	at := time.Now().UTC().Add(-time.Hour)
	for name, fx := range map[string]v1.FXHistoryReader{
		"stale": eurFX(time.Now().Add(-6*24*time.Hour - time.Hour)),
		"none":  &tickerFXHistoryReader{},
	} {
		t.Run(name, func(t *testing.T) {
			v := getRWA(t, rwaEUROBServer(t, rwaOracle(t, issuerNAVRow(t, "etherfuse", "EUROB", "EUR", 103380600, at)), fx))
			a, ok := rwaByCode(t, v)["EUROB"]
			if !ok {
				t.Fatalf("assets = %v", rwaAssetIDs(v))
			}
			assertNoReferenceValue(t, v, a, v1.RWAPremiumReferenceNotUSD, "a EUR NAV with no current EUR rate")
		})
	}
}

// TestRWAAssets_SpikoNAVServedWithSourceAndOwner: wherever Spiko's NAV is served, the reference names Spiko as source and
// owner (credit and source) and carries the issuer's endpoint.
func TestRWAAssets_SpikoNAVServedWithSourceAndOwner(t *testing.T) {
	navDay := time.Now().UTC().Truncate(24 * time.Hour)
	v := getRWA(t, rwaSpikoServer(t, spikoEurSAFOContract, rwaOracle(t, issuerNAVRow(t, "spiko", "eurSAFO", "EUR", 101843200, navDay)), eurFX(navDay)))
	if len(v.Assets) != 1 || v.Assets[0].Reference == nil {
		t.Fatalf("assets = %+v, want eurSAFO with a reference", v.Assets)
	}
	r := v.Assets[0].Reference
	if r.Provenance != v1.RWAReferenceIssuerNAV || r.Source != "spiko" || r.Credit != "Spiko" || r.PriceUSD != "1.1202752" ||
		r.IssuerNAV == nil || r.IssuerNAV.Value != "1.018432" || r.IssuerNAV.SourceURL != "https://public-api.spiko.io/v0/net-asset-values/eurSAFO" {
		t.Errorf("reference = %+v / issuer_nav %+v, want Spiko's NAV credited to Spiko with its endpoint", r, r.IssuerNAV)
	}
	if got := optString(v.Assets[0].ReferenceValuation.ValueUSD); got != "1120.28" {
		t.Errorf("reference value = %s, want 1120.28", got)
	}
}

// rwaUSTRYServer serves Etherfuse's oracle-bound USTRY with RedStone's push beside the oracle stream's other rows.
func rwaUSTRYServer(t *testing.T, rows ...canonical.OracleUpdate) *v1.Server {
	t.Helper()
	list := map[string][]timescale.AssetRow{rwaGoodIssuer: {rwaRow("USTRY", rwaGoodIssuer, sptr("1.07"), 346312)}}
	rows = append(rows, rwaOracleRow(t, "redstone", "rwa:USTRY", "fiat:USD", "107403800", 8))
	return v1.New(v1.Options{
		Listings:     rwaNothingListed,
		Sep1Cache:    &stubSep1BoundReader{bound: []timescale.Sep1BoundCurrency{rwaBound("USTRY", rwaGoodIssuer, "etherfuse.com", "bond")}},
		Directory:    &stubDirectoryReader{entries: map[string]timescale.DirectoryEntry{rwaGoodIssuer: recognisedIssuer(rwaGoodIssuer, "Etherfuse")}},
		Oracle:       rwaOracle(t, rows...),
		AssetsReader: &rwaListStub{stubAssetsReaderExt: &stubAssetsReaderExt{}, byIssuer: list, supply: rwaSupplyFor(list)},
	})
}

// TestRWAAssets_BarredIssuerNAVLeavesNoComparison: on the oracle-bound USTRY an Etherfuse NAV 2.5% from RedStone's push raises
// nav_disagreement; with etherfuse withheld the oracle figure is still served, the flag is absent, and no Etherfuse value,
// endpoint or source name reaches the body.
func TestRWAAssets_BarredIssuerNAVLeavesNoComparison(t *testing.T) {
	nav := issuerNAVRow(t, "etherfuse", "USTRY", "USD", 110100000, time.Now().Add(-time.Hour))
	body := func() string {
		resp := mustGet(t, httpTestServer(t, rwaUSTRYServer(t, nav)).URL+"/v1/rwa/assets")
		b, err := readAll(resp)
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("status %d err %v", resp.StatusCode, err)
		}
		return b
	}
	if b := body(); !strings.Contains(b, `"nav_disagreement":true`) {
		t.Fatalf("servable etherfuse: no nav_disagreement in %s", b)
	}
	v1.BarIssuerNAVSourceForTest(t, "etherfuse")
	b := body()
	if !strings.Contains(b, `"provenance":"oracle_instrument_nav"`) {
		t.Errorf("barred etherfuse: the oracle reference is gone: %s", b)
	}
	for _, leak := range []string{"nav_disagreement", "1.101", "110100000", "api.etherfuse.com", `"source":"etherfuse"`, "issuer_nav\""} {
		if strings.Contains(b, leak) {
			t.Errorf("barred etherfuse: body carries %q", leak)
		}
	}
}

// TestRWAAssets_BarredIssuerNAVNeverServed: with the registry's withhold switch on for a source, its row in the stream and a
// current FX rate, no byte of its NAV reaches /v1/rwa/assets: not as a reference, a valuation, a comparison, a source name
// or its endpoint URL; the row answers as if no issuer NAV existed.
func TestRWAAssets_BarredIssuerNAVNeverServed(t *testing.T) {
	v1.BarIssuerNAVSourceForTest(t, "spiko")
	navDay := time.Now().UTC().Truncate(24 * time.Hour)
	srv := rwaSpikoServer(t, spikoEurSAFOContract, rwaOracle(t, issuerNAVRow(t, "spiko", "eurSAFO", "EUR", 101843200, navDay)), eurFX(navDay))
	resp := mustGet(t, httpTestServer(t, srv).URL+"/v1/rwa/assets")
	body, err := readAll(resp)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d err %v", resp.StatusCode, err)
	}
	for _, leak := range []string{"\"spiko\"", "public-api.spiko.io", "1.018432", "101843200", "issuer_nav", "1.1202752", "1120.28"} {
		if strings.Contains(body, leak) {
			t.Errorf("/v1/rwa/assets carries %q from the barred NAV", leak)
		}
	}
	v := getRWA(t, srv)
	if len(v.Assets) != 1 || v.Assets[0].ReferenceValuation.Status != v1.RWAPremiumContractNotBound {
		t.Errorf("eurSAFO = %+v, want the lower arm's refusal", v.Assets)
	}
}
