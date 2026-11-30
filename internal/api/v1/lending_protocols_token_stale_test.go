package v1_test

import (
	"encoding/json"
	"math/big"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/storage/clickhouse"
)

// protocolsTokensRaw reads /v1/lending/protocols' token objects as raw JSON, keyed by protocol, with flags.stale.
func protocolsTokensRaw(t *testing.T, base string) (map[string]map[string]json.RawMessage, bool) {
	t.Helper()
	resp := mustGet(t, base+"/v1/lending/protocols")
	var body struct {
		Data []struct {
			Protocol string                     `json:"protocol"`
			Token    map[string]json.RawMessage `json:"token"`
		} `json:"data"`
		Flags struct {
			Stale bool `json:"stale"`
		} `json:"flags"`
	}
	mustDecode(t, resp, &body)
	out := map[string]map[string]json.RawMessage{}
	for _, d := range body.Data {
		out[d.Protocol] = d.Token
	}
	return out, body.Flags.Stale
}

// A stale protocol token price is marked on the token, beside the market cap it values, and leaves the envelope fresh: the
// pools and their totals do not rest on it.
func TestLendingProtocols_StaleTokenPriceIsMarkedNotEnvelopeStale(t *testing.T) {
	f := newProtocolsServer(t, protocolsCase{clean: true, staleAssets: map[string]bool{blndAssetID: true, blntAssetID: true}})
	base := httpTestServer(t, f.srv).URL
	tokens, stale := protocolsTokensRaw(t, base)
	if stale {
		t.Error("flags.stale = true for stale token prices over fresh pools")
	}
	for _, p := range []string{"blend", "blnt"} {
		if got := string(tokens[p]["price_stale"]); got != "true" {
			t.Errorf("%s token price_stale = %q, want true", p, got)
		}
		if tokens[p]["price_usd"] == nil || string(tokens[p]["price_usd"]) == "null" {
			t.Errorf("%s token price_usd withheld; a stale price is served marked", p)
		}
	}
	stats, _ := getProtocolsAt(t, base)
	for _, st := range stats {
		if st.LowerBound || st.TotalSuppliedUSD == nil || len(st.Excluded) != 0 {
			t.Errorf("%s totals = %+v, want complete: no total uses the token price", st.Protocol, st)
		}
	}
}

// With no stale price the token object carries no price_stale key, so a fresh body is byte-for-byte what it was.
func TestLendingProtocols_FreshTokenHasNoPriceStaleKey(t *testing.T) {
	f := newProtocolsServer(t, protocolsCase{clean: true})
	tokens, stale := protocolsTokensRaw(t, httpTestServer(t, f.srv).URL)
	if stale {
		t.Error("flags.stale = true with every price fresh")
	}
	want := []string{
		"asset_id", "circulating_supply", "code", "decimals", "issuer", "market_cap_usd", "price_usd", "total_supply",
	}
	for p, tok := range tokens {
		var keys []string
		for k := range tok {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		if !slices.Equal(keys, want) {
			t.Errorf("%s token keys = %v, want %v", p, keys, want)
		}
	}
}

// A stale-priced backstop token keeps its estimate marked price_stale, is left out of backstop_total_usd (a lower bound naming
// it price_stale), and the envelope stays fresh.
func TestLendingProtocols_StaleBackstopPriceIsExcludedNotEnvelopeStale(t *testing.T) {
	f := newProtocolsServer(t, protocolsCase{clean: true, staleAssets: map[string]bool{"native": true}})
	bal := func() *clickhouse.BackstopBalance {
		return &clickhouse.BackstopBalance{Shares: big.NewInt(1e9), Tokens: big.NewInt(1e9), Q4W: big.NewInt(0)}
	}
	f.explorer.blntTiers = []clickhouse.BackstopTierState{
		{Tier: "FirstLoss", Asset: "Xlm", Token: f.xlmSAC, Balance: bal()},
		{Tier: "SecondLoss", Asset: "Usdc", Token: f.usdc, Balance: bal()},
	}
	stats, flags := protocolsEnvelope(t, httpTestServer(t, f.srv).URL)
	if flags.Stale {
		t.Error("flags.stale = true for one stale backstop price")
	}
	b := stats[1]
	var usdcUSD string
	sawStale := false
	for _, e := range b.Backstop {
		switch e.BackstopToken {
		case f.xlmSAC:
			sawStale = e.PriceStale && e.TokensUSD != nil
		case f.usdc:
			usdcUSD = strOrNil(e.TokensUSD)
		}
	}
	if !sawStale || usdcUSD == "" {
		t.Fatalf("blnt backstop = %+v, want the XLM entry valued and marked stale, the USDC entry valued", b.Backstop)
	}
	if strOrNil(b.BackstopTotalUSD) != usdcUSD || !b.BackstopUSDLowerBound {
		t.Errorf("backstop_total_usd = %s lower_bound = %v, want %s (USDC only) as a lower bound", strOrNil(b.BackstopTotalUSD), b.BackstopUSDLowerBound, usdcUSD)
	}
	if !hasProtocolExclusion(b.Excluded, "backstop", "", f.xlmSAC, "price_stale") || b.BackstopLowerBound {
		t.Errorf("excluded = %+v backstop_lower_bound = %v, want the XLM entry named price_stale and the token sums whole", b.Excluded, b.BackstopLowerBound)
	}
}

// One pool valued wholly at stale prices (the BLNT pool's one USDC reserve) is that pool's disclosure: its own /reserves is
// stale, while the protocols, rates and pool-list envelopes, over other fresh prices, are not.
func TestLending_WhollyStalePricedPoolIsNotEnvelopeStale(t *testing.T) {
	usdc := newRatesFixture(t).usdc
	f := newProtocolsServer(t, protocolsCase{clean: true, staleAssets: map[string]bool{usdc: true}})
	base := httpTestServer(t, f.srv).URL
	if _, flags := protocolsEnvelope(t, base); flags.Stale {
		t.Error("protocols flags.stale = true for one wholly stale-priced pool")
	}
	if rates, _ := getRates(t, base, ""); rates.Flags.Stale {
		t.Error("rates flags.stale = true for one wholly stale-priced pool")
	}
	if l := pollPoolsList(t, base, noPending); l.flags.Stale {
		t.Error("pool list flags.stale = true for one wholly stale-priced pool")
	}
	resp := mustGet(t, base+"/v1/lending/pools/"+f.blntPool+"/reserves")
	var body struct {
		Flags struct {
			Stale bool `json:"stale"`
		} `json:"flags"`
	}
	mustDecode(t, resp, &body)
	if !body.Flags.Stale {
		t.Error("the wholly stale-priced pool's own /reserves is not stale")
	}
}

// A stale cache entry is served flagged stale whatever its prices.
func TestLendingProtocols_StaleCacheEntryIsStale(t *testing.T) {
	f := newProtocolsServer(t, protocolsCase{clean: true})
	var now atomic.Int64
	now.Store(time.Now().UnixNano())
	f.srv.SetLendingClockForTest(func() time.Time { return time.Unix(0, now.Load()) })
	base := httpTestServer(t, f.srv).URL
	if getProtocolsStale(t, base) {
		t.Fatal("fresh fill served stale")
	}
	now.Add(int64(100 * time.Second)) // past TTL plus the fill budget: served while it refreshes, flagged stale
	if !getProtocolsStale(t, base) {
		t.Error("an entry past its TTL and fill budget served without flags.stale")
	}
}
