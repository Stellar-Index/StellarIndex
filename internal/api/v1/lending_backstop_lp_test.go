package v1_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stellar/go-stellar-sdk/xdr"

	v1 "github.com/Stellar-Index/StellarIndex/internal/api/v1"
	"github.com/Stellar-Index/StellarIndex/internal/cometlp"
	"github.com/Stellar-Index/StellarIndex/internal/obs"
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
		through: lpTestThrough,
		read:    read,
	}
	lr := &stubBLNTAuctionReader{
		stubBLNTLendingReader: stubBLNTLendingReader{stubLendingReader: stubLendingReader{version: &unknown}, blntAssets: []string{mkCStrkey(t, 3)}},
		auctions:              auctions,
	}
	return v1.New(v1.Options{Explorer: ex, Lending: lr, Prices: &assetKeyedPriceReader{usd: map[string]string{"native": "0.3"}}}), holding
}

// lpTestThrough is where the stub's lending state history ends: 30 minutes ago, within the history lag.
var lpTestThrough = time.Now().UTC().Add(-30 * time.Minute)

func fixtureRead(t *testing.T) func(context.Context, string, time.Time) (clickhouse.CometPoolHour, error) {
	st, _ := cometFixture(t, comet.MainnetBLNTXLMPool, blntBackstopContract)
	return func(_ context.Context, pool string, hour time.Time) (clickhouse.CometPoolHour, error) {
		if pool != comet.MainnetBLNTXLMPool {
			return clickhouse.CometPoolHour{}, fmt.Errorf("unexpected read %s %s", pool, hour)
		}
		return clickhouse.CometPoolHour{Hour: hour, Ledger: 65_714_572, State: &st}, nil
	}
}

type backstopEnvelope struct {
	Data  v1.LendingBackstopView
	Flags struct{ Stale bool }
}

func getBackstopEnvelope(t *testing.T, srv *v1.Server) backstopEnvelope {
	t.Helper()
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/lending/pools/"+blnt.MainnetFixedPool+"/backstop", nil))
	var body backstopEnvelope
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &body) != nil {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	return body
}

// TestLendingPoolBackstop_CometLPTierValued values the BLNT/XLM LP tier at its floor, the XLM leg at the XLM market price,
// truncated to cents; implied stays beside it and feeds no total; the total is a lower bound naming the excluded BLNT leg.
func TestLendingPoolBackstop_CometLPTierValued(t *testing.T) {
	srv, _ := blntLPServer(t, fixtureRead(t), nil)
	body := getBackstopEnvelope(t, srv)
	got := body.Data
	lp := got.Tiers[1]
	if strOrNil(lp.TokensUSD) != "15742.21" || lp.USDReason != nil || lp.LPValue == nil {
		t.Fatalf("LP tier = %+v", lp)
	}
	v := lp.LPValue
	wantHour := lpTestThrough.Truncate(time.Hour).Add(-time.Hour)
	if strOrNil(v.Floor) != "15742.2161107" || strOrNil(v.Implied) != "78711.0805536" || v.Marked != nil ||
		strOrNil(v.FloorQuote) != "52474.0537024" || strOrNil(v.Method) != "floor" || v.LowerBound ||
		strOrNil(v.Reason) != "floor_at_quote_market_price" || v.Hour == nil || !time.Time(*v.Hour).Equal(wantHour) {
		t.Errorf("lp_value = %+v", v)
	}
	if strOrNil(got.TotalUSD) != "15742.51" || !got.LowerBound || len(got.Excluded) != 1 ||
		got.Excluded[0].Part != "lp_non_quote_leg" || got.Excluded[0].Reason != "floor_counts_quote_leg_only" {
		t.Errorf("total %s lower %v excluded %+v, want 15742.51 as a lower bound naming the BLNT leg", strOrNil(got.TotalUSD), got.LowerBound, got.Excluded)
	}
	if body.Flags.Stale {
		t.Error("stale with the history within its lag")
	}
}

// TestLendingPoolBackstop_CometLPStaleWhenHistoryBehind: current tier tokens valued at a pool state from a history that ends
// past the lag are served stale.
func TestLendingPoolBackstop_CometLPStaleWhenHistoryBehind(t *testing.T) {
	prev := lpTestThrough
	lpTestThrough = time.Now().UTC().Add(-5 * time.Hour)
	defer func() { lpTestThrough = prev }()
	srv, _ := blntLPServer(t, fixtureRead(t), nil)
	if body := getBackstopEnvelope(t, srv); !body.Flags.Stale || body.Data.Tiers[1].TokensUSD == nil {
		t.Errorf("stale = %v tokens_usd = %v, want a stale valued tier", body.Flags.Stale, strOrNil(body.Data.Tiers[1].TokensUSD))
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
	if strOrNil(got.TotalUSD) != "0.30" || !got.LowerBound || len(got.Excluded) != 1 || got.Excluded[0].Reason != "lp_history_not_walked" {
		t.Errorf("total %s lower %v excluded %+v", strOrNil(got.TotalUSD), got.LowerBound, got.Excluded)
	}
}

// TestLendingPoolBackstop_FailedLPRefreshKeepsLastGood: a refresh of an expired pool state that fails keeps serving the
// last good state, flagged degraded, rather than replacing it with the failure's null.
func TestLendingPoolBackstop_FailedLPRefreshKeepsLastGood(t *testing.T) {
	var failing atomic.Bool
	good := fixtureRead(t)
	srv, _ := blntLPServer(t, func(ctx context.Context, pool string, hour time.Time) (clickhouse.CometPoolHour, error) {
		if failing.Load() {
			return clickhouse.CometPoolHour{}, errors.New("lake unreachable")
		}
		return good(ctx, pool, hour)
	}, nil)
	var skew atomic.Int64
	srv.SetLendingLPStateNowForTest(func() time.Time { return time.Now().Add(time.Duration(skew.Load())) })
	if got := getBackstopEnvelope(t, srv); strOrNil(got.Data.Tiers[1].TokensUSD) != "15742.21" {
		t.Fatalf("first read = %+v", got.Data.Tiers[1])
	}
	failing.Store(true)
	grown := backstopReasons(t)
	// Past the state's 10-minute TTL but within its refresh grace: the next read serves the value clean and starts a refresh.
	skew.Store(int64(10*time.Minute + 5*time.Second))
	for deadline := time.Now().Add(5 * time.Second); ; {
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/lending/pools/"+blnt.MainnetFixedPool+"/backstop", nil))
		var got backstopEnvelope
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &got) != nil {
			t.Fatalf("status %d: %s", rec.Code, rec.Body)
		}
		lp := got.Data.Tiers[1]
		if strOrNil(lp.TokensUSD) != "15742.21" || lp.LPValue == nil || strOrNil(lp.LPValue.Floor) != "15742.2161107" {
			t.Fatalf("after a failed refresh LP tier = %+v lp_value %+v, want the last good value", lp, lp.LPValue)
		}
		// Degraded is never on the wire: it is the no-store header.
		if rec.Header().Get("Cache-Control") == "no-store" {
			// A last-good state is the failed refresh's cause, not a partial body.
			if got := grown(); !maps.Equal(got, map[string]float64{obs.DegradedRefreshFailed: 1}) {
				t.Errorf("degraded responses by reason = %v, want one refresh_failed", got)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the failed refresh never flagged the response degraded")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestLendingPoolBackstop_FailedColdLPReadIsHeld: a cold read that fails is held for the short retry TTL, so the next
// request inside it serves the same reason without reading the lake again.
func TestLendingPoolBackstop_FailedColdLPReadIsHeld(t *testing.T) {
	var reads atomic.Int32
	srv, _ := blntLPServer(t, func(context.Context, string, time.Time) (clickhouse.CometPoolHour, error) {
		reads.Add(1)
		return clickhouse.CometPoolHour{}, errors.New("lake unreachable")
	}, nil)
	for i := range 2 {
		if lp := getBackstop(t, srv, blnt.MainnetFixedPool).Tiers[1]; lp.LPValue == nil || strOrNil(lp.LPValue.Reason) != "lp_history_read_failed" {
			t.Fatalf("request %d: LP tier = %+v", i, lp)
		}
	}
	if n := reads.Load(); n != 1 {
		t.Errorf("lake reads = %d, want 1: the failed cold read is held for the retry TTL", n)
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
	if strOrNil(a.BidUSD) != strOrNil(tier.TokensUSD) || strOrNil(a.BidUSD) != "15742.21" || !a.BidUSDLowerBound ||
		len(a.BidPartial) != 1 || a.BidPartial[0].Reason != "floor_counts_quote_leg_only" {
		t.Errorf("bid_usd %s lower %v partial %+v, want the tier's %s", strOrNil(a.BidUSD), a.BidUSDLowerBound, a.BidPartial, strOrNil(tier.TokensUSD))
	}
}
