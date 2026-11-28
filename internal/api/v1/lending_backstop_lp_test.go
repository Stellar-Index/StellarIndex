package v1_test

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/stellar/go-stellar-sdk/xdr"

	v1 "github.com/Stellar-Index/StellarIndex/internal/api/v1"
	"github.com/Stellar-Index/StellarIndex/internal/cometlp"
	"github.com/Stellar-Index/StellarIndex/internal/sources/blend"
	"github.com/Stellar-Index/StellarIndex/internal/sources/blnt"
	"github.com/Stellar-Index/StellarIndex/internal/sources/comet"
	"github.com/Stellar-Index/StellarIndex/internal/storage/clickhouse"
	"github.com/Stellar-Index/StellarIndex/internal/storage/timescale"
)

// stubCometBackstopExplorer adds the lending state coverage and a Comet pool state read to a backstop explorer.
type stubCometBackstopExplorer struct {
	*stubBackstopExplorer
	through time.Time
	read    func(ctx context.Context, pool string, hour time.Time) (clickhouse.CometPoolHour, error)
}

func (e *stubCometBackstopExplorer) LendingHistoryCoverage(context.Context) (clickhouse.LendingHistoryCoverage, error) {
	return clickhouse.LendingHistoryCoverage{ThroughLedger: 65_716_200, ThroughTime: e.through}, nil
}

func (e *stubCometBackstopExplorer) CometPoolStateAt(ctx context.Context, pool string, hour time.Time) (clickhouse.CometPoolHour, error) {
	return e.read(ctx, pool, hour)
}

// cometFixture is pool's real state at the lake tip and holder's LP balance (test/fixtures/comet_storage).
func cometFixture(t *testing.T, pool, holder string) (cometlp.PoolState, *big.Int) {
	t.Helper()
	raw, err := os.ReadFile("../../../test/fixtures/comet_storage/pool_entries.json")
	if err != nil {
		t.Fatal(err)
	}
	var entries []struct {
		Pool, Kind, Holder string
		EntryXDR           string `json:"entry_xdr"`
	}
	if err := json.Unmarshal(raw, &entries); err != nil {
		t.Fatal(err)
	}
	val := func(kind, h string) xdr.ScVal {
		for _, e := range entries {
			if e.Pool == pool && e.Kind == kind && e.Holder == h {
				var le xdr.LedgerEntry
				if err := xdr.SafeUnmarshalBase64(e.EntryXDR, &le); err != nil {
					t.Fatal(err)
				}
				return le.Data.MustContractData().Val
			}
		}
		t.Fatalf("no fixture %s %s", kind, h)
		return xdr.ScVal{}
	}
	st, err := cometlp.NewPoolState(pool, val("AllRecordData", ""), val("TotalShares", ""), val("Instance", ""))
	if err != nil {
		t.Fatal(err)
	}
	b, err := cometlp.DecodeTotalShares(val("Balance", holder))
	if err != nil {
		t.Fatal(err)
	}
	return st, b
}

const blntBackstopContract = "CAHCUKBPTW5DR5RNXOHCTJD5U76A6EEZXYZAQFRQEEQRXQ3CRUZ6Z3MO"

// blntLPServer serves the BLNT backstop's XLM tier (1 XLM) and BLNT/XLM LP tier (the backstop's whole real holding), with the
// Comet pool state read by read and XLM at 0.3. The lending state history has closed through 10:30, so 09:00 is valued.
func blntLPServer(t *testing.T, read func(context.Context, string, time.Time) (clickhouse.CometPoolHour, error), auctions []timescale.LendingAuction) (*v1.Server, *big.Int) {
	t.Helper()
	_, holding := cometFixture(t, comet.MainnetBLNTXLMPool, blntBackstopContract)
	unknown := blend.PoolVersionUnknown
	ex := &stubCometBackstopExplorer{
		stubBackstopExplorer: &stubBackstopExplorer{stubExplorerReader: &stubExplorerReader{}, state: clickhouse.LendingBackstopState{
			Instance: &clickhouse.PoolInstance{Backstop: blnt.MainnetBackstop},
			Tiers: []clickhouse.BackstopTierState{
				{Tier: "FirstLoss", Asset: "Xlm", Token: cometlp.XLMSAC, Balance: &clickhouse.BackstopBalance{Shares: big.NewInt(1e7), Tokens: big.NewInt(1e7), Q4W: big.NewInt(0)}},
				{Tier: "SecondLoss", Asset: "BlntXlm", Token: comet.MainnetBLNTXLMPool, Balance: &clickhouse.BackstopBalance{Shares: holding, Tokens: holding, Q4W: big.NewInt(0)}},
			},
		}},
		through: time.Date(2026, 11, 28, 10, 30, 0, 0, time.UTC),
		read:    read,
	}
	lr := &stubBLNTAuctionReader{
		stubBLNTLendingReader: stubBLNTLendingReader{stubLendingReader: stubLendingReader{version: &unknown}, blntAssets: []string{mkCStrkey(t, 3)}},
		auctions:              auctions,
	}
	return v1.New(v1.Options{Explorer: ex, Lending: lr, Prices: &assetKeyedPriceReader{usd: map[string]string{"native": "0.3"}}}), holding
}

func fixtureRead(t *testing.T) func(context.Context, string, time.Time) (clickhouse.CometPoolHour, error) {
	st, _ := cometFixture(t, comet.MainnetBLNTXLMPool, blntBackstopContract)
	return func(_ context.Context, pool string, hour time.Time) (clickhouse.CometPoolHour, error) {
		if pool != comet.MainnetBLNTXLMPool || !hour.Equal(time.Date(2026, 11, 28, 9, 0, 0, 0, time.UTC)) {
			return clickhouse.CometPoolHour{}, fmt.Errorf("unexpected read %s %s", pool, hour)
		}
		return clickhouse.CometPoolHour{Hour: hour, Ledger: 65_714_572, State: &st}, nil
	}
}

// TestLendingPoolBackstop_CometLPTierValued values the BLNT/XLM LP tier at its implied value (no independent BLNT price),
// with the floor and the price-free XLM amounts beside it; the total is approximate, not a lower bound.
func TestLendingPoolBackstop_CometLPTierValued(t *testing.T) {
	srv, _ := blntLPServer(t, fixtureRead(t), nil)
	got := getBackstop(t, srv, blnt.MainnetFixedPool)
	lp := got.Tiers[1]
	if strOrNil(lp.TokensUSD) != "78711.08" || lp.USDReason != nil || lp.LPValue == nil {
		t.Fatalf("LP tier = %+v", lp)
	}
	v := lp.LPValue
	if strOrNil(v.Floor) != "15742.2161107" || strOrNil(v.Implied) != "78711.0805536" || v.Marked != nil ||
		strOrNil(v.FloorQuote) != "52474.0537024" || strOrNil(v.Method) != "implied" || !v.Approximate ||
		strOrNil(v.Reason) != "no_independent_price" || v.Hour == nil || !time.Time(*v.Hour).Equal(time.Date(2026, 11, 28, 9, 0, 0, 0, time.UTC)) {
		t.Errorf("lp_value = %+v", v)
	}
	if strOrNil(got.TotalUSD) != "78711.38" || got.LowerBound || !got.Approximate {
		t.Errorf("total %s lower %v approximate %v, want 78711.38 approximate", strOrNil(got.TotalUSD), got.LowerBound, got.Approximate)
	}
}

// TestLendingPoolBackstop_CometLPNotWalked serves a pool the history was never walked for as null with its reason, never 0;
// the total is a lower bound of the plain tier.
func TestLendingPoolBackstop_CometLPNotWalked(t *testing.T) {
	srv, _ := blntLPServer(t, func(context.Context, string, time.Time) (clickhouse.CometPoolHour, error) {
		return clickhouse.CometPoolHour{}, fmt.Errorf("%w: test", clickhouse.ErrCometPoolNotWalked)
	}, nil)
	got := getBackstop(t, srv, blnt.MainnetFixedPool)
	lp := got.Tiers[1]
	if lp.TokensUSD != nil || strOrNil(lp.USDReason) != "lp_history_not_walked" || lp.LPValue == nil ||
		lp.LPValue.Floor != nil || lp.LPValue.FloorQuote != nil || strOrNil(lp.LPValue.Reason) != "lp_history_not_walked" {
		t.Errorf("LP tier = %+v lp_value %+v", lp, lp.LPValue)
	}
	if strOrNil(got.TotalUSD) != "0.30" || !got.LowerBound || got.Approximate {
		t.Errorf("total %s lower %v approximate %v", strOrNil(got.TotalUSD), got.LowerBound, got.Approximate)
	}
}

// TestLendingPoolBackstop_SlowCometLakeDegradesOnlyTheLPValue: a pool state read past its budget leaves every other field
// served, and the response degraded (not cached).
func TestLendingPoolBackstop_SlowCometLakeDegradesOnlyTheLPValue(t *testing.T) {
	defer v1.SetLendingLPReadBudgetForTest(50 * time.Millisecond)()
	srv, holding := blntLPServer(t, func(ctx context.Context, _ string, _ time.Time) (clickhouse.CometPoolHour, error) {
		<-ctx.Done()
		return clickhouse.CometPoolHour{}, ctx.Err()
	}, nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/lending/pools/"+blnt.MainnetFixedPool+"/backstop", nil))
	var body struct{ Data v1.LendingBackstopView }
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &body) != nil {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	got := body.Data
	if rec.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store on a degraded response", rec.Header().Get("Cache-Control"))
	}
	lp := got.Tiers[1]
	if strOrNil(lp.Tokens) != holding.String() || lp.TokensUSD != nil || strOrNil(lp.USDReason) != "lp_history_timed_out" {
		t.Errorf("LP tier = %+v", lp)
	}
	if strOrNil(got.Tiers[0].TokensUSD) != "0.30" || !got.Available || strOrNil(got.Backstop) != blnt.MainnetBackstop {
		t.Errorf("other fields = %+v", got)
	}
}

// TestLendingPoolAuctions_CometLPLegParity values an auction bid in the BLNT/XLM LP exactly as /backstop values the same
// amount of the tier, flagged approximate.
func TestLendingPoolAuctions_CometLPLegParity(t *testing.T) {
	_, holding := cometFixture(t, comet.MainnetBLNTXLMPool, blntBackstopContract)
	srv, _ := blntLPServer(t, fixtureRead(t), []timescale.LendingAuction{{
		LendingEventPos: timescale.LendingEventPos{Ts: time.Unix(1_700_000_000, 0).UTC(), Ledger: 10, TxHash: "aa"}, AuctionType: 2,
		User: mkCStrkey(t, 6), Bid: map[string]string{comet.MainnetBLNTXLMPool: holding.String()}, Lot: map[string]string{},
	}})
	tier := getBackstop(t, srv, blnt.MainnetFixedPool).Tiers[1]
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/lending/pools/"+blnt.MainnetFixedPool+"/auctions", nil))
	var body struct{ Data v1.LendingAuctionsView }
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &body) != nil || len(body.Data.Auctions) != 1 {
		t.Fatalf("status %d body %s", rec.Code, rec.Body)
	}
	a := body.Data.Auctions[0]
	if strOrNil(a.BidUSD) != strOrNil(tier.TokensUSD) || strOrNil(a.BidUSD) != "78711.08" || !a.BidUSDApproximate || a.BidUSDLowerBound {
		t.Errorf("bid_usd %s approximate %v lower %v, want the tier's %s", strOrNil(a.BidUSD), a.BidUSDApproximate, a.BidUSDLowerBound, strOrNil(tier.TokensUSD))
	}
}
