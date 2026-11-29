package v1

import (
	"encoding/json"
	"math/big"
	"os"
	"testing"
	"time"

	"github.com/stellar/go-stellar-sdk/xdr"

	"github.com/Stellar-Index/StellarIndex/internal/cometlp"
	"github.com/Stellar-Index/StellarIndex/internal/sources/blend"
	"github.com/Stellar-Index/StellarIndex/internal/sources/comet"
)

const (
	lpTestBlendBackstopV2 = "CAQQR5SWBXKIGZKPBZDH3KM5GQ5GUTPKB7JAFCINLZBC5WXPJKRG3IM7"
	lpTestBLNTBackstop    = "CAHCUKBPTW5DR5RNXOHCTJD5U76A6EEZXYZAQFRQEEQRXQ3CRUZ6Z3MO"
)

// lpFixtureVal is the value of pool's kind entry (holder for a Balance) in the real lake entries.
func lpFixtureVal(t *testing.T, pool, kind, holder string) xdr.ScVal {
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
	for _, e := range entries {
		if e.Pool == pool && e.Kind == kind && e.Holder == holder {
			var le xdr.LedgerEntry
			if err := xdr.SafeUnmarshalBase64(e.EntryXDR, &le); err != nil {
				t.Fatal(err)
			}
			return le.Data.MustContractData().Val
		}
	}
	t.Fatalf("no fixture %s %s %s", pool, kind, holder)
	return xdr.ScVal{}
}

// lpFixtureRead is pool's real state at the lake tip as the reader returns it, and holder's LP balance.
func lpFixtureRead(t *testing.T, pool, holder string) (lpStateRead, *big.Int) {
	t.Helper()
	st, err := cometlp.NewPoolState(pool, lpFixtureVal(t, pool, "AllRecordData", ""), lpFixtureVal(t, pool, "TotalShares", ""), lpFixtureVal(t, pool, "Instance", ""))
	if err != nil {
		t.Fatal(err)
	}
	b, err := cometlp.DecodeTotalShares(lpFixtureVal(t, pool, "Balance", holder))
	if err != nil {
		t.Fatal(err)
	}
	return lpStateRead{hour: time.Date(2026, 11, 28, 9, 0, 0, 0, time.UTC), state: &st, ledger: 65_716_140}, b
}

func lpQuote(price string) lpQuotePrice {
	p, _ := new(big.Rat).SetString(price)
	return lpQuotePrice{price: p, display: price}
}

func str(p *string) string {
	if p == nil {
		return "<nil>"
	}
	return *p
}

// The BLNT/USDC backstop's floor is the contract's exit payout of its quote leg, 3,884.9047281 USDC, valued at min(1, P):
// a USDC price above 1 is not used, and one below 1 is. Marked is never served without an independent price.
func TestLPValueView_BLNTUSDCGolden(t *testing.T) {
	rd, b := lpFixtureRead(t, comet.MainnetBLNTUSDCPool, lpTestBLNTBackstop)
	for _, tc := range []struct{ price, floor, implied, served, cents string }{
		{"1", "3884.9047281", "19424.5236408", "1", "3884.90"},
		{"1.02", "3884.9047281", "19424.5236408", "1", "3884.90"},
		// 38849047281 x 0.98 = 38072066335.38 and 194245236408 x 0.98 = 190360331679.84, rounded down.
		{"0.98", "3807.2066335", "19036.0331679", "0.98", "3807.20"},
	} {
		qp := lpQuote(tc.price)
		v, usd := lpValueView(comet.MainnetBLNTUSDCPool, rd, b, qp, lpPrices(qp, true))
		if str(v.FloorQuote) != "3884.9047281" || str(v.ImpliedQuote) != "19424.5236408" {
			t.Errorf("P=%s quote amounts %s / %s", tc.price, str(v.FloorQuote), str(v.ImpliedQuote))
		}
		if str(v.Floor) != tc.floor || str(v.Implied) != tc.implied || str(v.QuotePriceUSD) != tc.served || !v.QuotePriceLowerBound {
			t.Errorf("P=%s floor %s implied %s price %s lb %v, want %s %s %s", tc.price, str(v.Floor), str(v.Implied),
				str(v.QuotePriceUSD), v.QuotePriceLowerBound, tc.floor, tc.implied, tc.served)
		}
		if v.Marked != nil || str(v.MarkedReason) != cometlp.ReasonNoIndependentPrice || str(v.ImpliedReason) != cometlp.ReasonNoIndependentPrice ||
			str(v.Method) != "floor" || !v.LowerBound || v.Reason != nil {
			t.Errorf("P=%s headline %+v, want the floor as a lower bound", tc.price, v)
		}
		// The headline is the floor truncated to cents, never implied.
		if usd == nil || usd.FloatString(7) != tc.cents+"00000" {
			t.Errorf("P=%s headline usd %v, want %s", tc.price, usd, tc.cents)
		}
		if v.PoolDepleted || str(v.PoolQuoteBalance) != "3891.9029596" {
			t.Errorf("P=%s pool facts %+v", tc.price, v)
		}
	}
}

// The Blend v2.1 backstop's LP tier (8,955.2686249 of CASYAKK3's LP) takes the same floor headline: its USDC exit payout,
// 7,338.4185711, at min(1, P), a lower bound; the headline is that floor truncated to cents.
func TestLPValueView_BlendV21BackstopGolden(t *testing.T) {
	rd, b := lpFixtureRead(t, comet.MainnetBlendV21Pool, blend.MainnetBackstopV21)
	if b.String() != "89552686249" {
		t.Fatalf("v2.1 backstop LP = %s", b)
	}
	qp := lpQuote("1")
	v, usd := lpValueView(comet.MainnetBlendV21Pool, rd, b, qp, lpPrices(qp, true))
	if str(v.FloorQuote) != "7338.4185711" || str(v.Floor) != "7338.4185711" || v.QuoteToken != cometlp.USDCSAC || !v.QuotePriceLowerBound {
		t.Errorf("v2.1 floor = %+v", v)
	}
	if str(v.Method) != "floor" || !v.LowerBound || v.Marked != nil || v.PoolDepleted {
		t.Errorf("headline = %+v, want the floor as a lower bound", v)
	}
	if usd == nil || usd.FloatString(7) != "7338.4100000" {
		t.Errorf("headline = %v, want 7338.41", usd)
	}
}

// The BLNT/XLM floor is in XLM, then USD at the XLM market price: a floor at that price, not a lower bound.
func TestLPValueView_BLNTXLMGolden(t *testing.T) {
	rd, b := lpFixtureRead(t, comet.MainnetBLNTXLMPool, lpTestBLNTBackstop)
	qp := lpQuote("0.3")
	v, usd := lpValueView(comet.MainnetBLNTXLMPool, rd, b, qp, lpPrices(qp, false))
	// 524740537024 x 0.3 = 157422161107.2 and 2623702685120 x 0.3 = 787110805536.
	if str(v.FloorQuote) != "52474.0537024" || str(v.ImpliedQuote) != "262370.2685120" ||
		str(v.Floor) != "15742.2161107" || str(v.Implied) != "78711.0805536" || v.QuotePriceLowerBound || v.QuoteToken != cometlp.XLMSAC {
		t.Errorf("BLNT/XLM = %+v", v)
	}
	if str(v.Method) != "floor" || v.LowerBound || str(v.Reason) != lpReasonFloorAtMarket {
		t.Errorf("headline = %s lower %v reason %s, want floor at the XLM price", str(v.Method), v.LowerBound, str(v.Reason))
	}
	if usd == nil || usd.FloatString(7) != "15742.2100000" {
		t.Errorf("headline = %v, want the floor truncated to cents", usd)
	}
}

// The drained Blend pool's backstop holding rounds down to 0 at 1e-7 USD: served as "0" with lp_value_below_precision and
// the pool's own quote balance and supply under pool_depleted.
func TestLPValueView_DrainedPoolIsZeroBelowPrecisionAndDepleted(t *testing.T) {
	rd, b := lpFixtureRead(t, comet.MainnetBackstopPool, lpTestBlendBackstopV2)
	qp := lpQuote("1")
	v, usd := lpValueView(comet.MainnetBackstopPool, rd, b, qp, lpPrices(qp, true))
	if str(v.Floor) != "0" || str(v.FloorReason) != cometlp.ReasonBelowPrecision || str(v.FloorQuote) != "0" {
		t.Errorf("floor = %s (%s)", str(v.Floor), str(v.FloorReason))
	}
	if usd == nil || usd.Sign() != 0 || str(v.Reason) != cometlp.ReasonBelowPrecision {
		t.Errorf("headline = %v (%s), want 0 below precision", usd, str(v.Reason))
	}
	if !v.PoolDepleted || str(v.PoolQuoteBalance) != "0.4351707" || str(v.PoolTotalShares) != "186208326131163363413.5993981" {
		t.Errorf("pool facts = %v %s %s", v.PoolDepleted, str(v.PoolQuoteBalance), str(v.PoolTotalShares))
	}
	if got := lpHeadlineReason(&v, usd); got != cometlp.ReasonBelowPrecision {
		t.Errorf("usd_reason = %q", got)
	}
}

// A pool whose quote leg holds exactly 0 against a positive LP supply is depleted and worth exactly "0" (no below-precision
// reason: nothing rounded), not an invalid state.
func TestLPValueView_ZeroQuoteBalanceIsDepleted(t *testing.T) {
	rd, b := lpFixtureRead(t, comet.MainnetBackstopPool, lpTestBlendBackstopV2)
	st := *rd.state
	st.Records = append([]cometlp.Record(nil), st.Records...)
	for i := range st.Records {
		if st.Records[i].Token == cometlp.USDCSAC {
			st.Records[i].Balance = new(big.Int)
		}
	}
	rd.state = &st
	qp := lpQuote("1")
	v, usd := lpValueView(comet.MainnetBackstopPool, rd, b, qp, lpPrices(qp, true))
	if usd == nil || usd.Sign() != 0 || str(v.Floor) != "0" || v.Reason != nil || v.FloorReason != nil || !v.LowerBound {
		t.Errorf("headline = %v floor %s (%s / %s), want exactly 0 with no reason", usd, str(v.Floor), str(v.Reason), str(v.FloorReason))
	}
	if !v.PoolDepleted || str(v.PoolQuoteBalance) != "0" {
		t.Errorf("pool facts = %v %s, want depleted with quote balance 0", v.PoolDepleted, str(v.PoolQuoteBalance))
	}
}

// A sum that can be a lower bound floors to cents when it is one, so 0.305 plus an LP floor never rounds up past the sum;
// an exact sum rounds as before.
func TestUSDCents_LowerBoundFloors(t *testing.T) {
	half := big.NewRat(305, 1000)
	floor := lpTruncCents(big.NewInt(38_849_047_281)) // 3884.90
	if got, lb := reservesTVLUSD([]*big.Rat{half, floor, nil}); got == nil || *got != "3885.20" || !lb {
		t.Errorf("lower-bound total = %v %v, want 3885.20", str(got), lb)
	}
	if got, lb := reservesTVLUSD([]*big.Rat{half, floor}); got == nil || *got != "3885.21" || lb {
		t.Errorf("exact total = %v %v, want 3885.21", str(got), lb)
	}
	if got := usdCents(new(big.Rat).Add(half, floor), true); got != "3885.20" {
		t.Errorf("usdCents lower bound = %s", got)
	}
}

// A refused or absent state serves no amount at all, never a zero.
func TestLPValueView_NoStateIsNullWithReason(t *testing.T) {
	for _, reason := range []string{lpReasonNotWalked, lpReasonNotCovered, lpReasonTimedOut, lpReasonNoState} {
		v, usd := lpValueView(comet.MainnetBLNTUSDCPool, lpStateRead{reason: reason}, big.NewInt(1e7), lpQuote("1"), lpPrices(lpQuote("1"), true))
		if usd != nil || v.Floor != nil || v.FloorQuote != nil || v.Implied != nil || v.Marked != nil || str(v.Reason) != reason {
			t.Errorf("%s: %+v, usd %v", reason, v, usd)
		}
		if got := lpHeadlineReason(&v, usd); got != reason {
			t.Errorf("%s: usd_reason %q", reason, got)
		}
	}
}

// A frozen pool serves only its floor, as a lower bound.
func TestLPValueView_FrozenServesFloorOnly(t *testing.T) {
	rd, b := lpFixtureRead(t, comet.MainnetBLNTUSDCPool, lpTestBLNTBackstop)
	frozen := *rd.state
	frozen.Instance.Freeze = true
	rd.state = &frozen
	qp := lpQuote("1")
	v, usd := lpValueView(comet.MainnetBLNTUSDCPool, rd, b, qp, lpPrices(qp, true))
	if str(v.Floor) != "3884.9047281" || v.Implied != nil || v.ImpliedQuote != nil || v.Marked != nil ||
		str(v.ImpliedReason) != cometlp.ReasonPoolFrozen || str(v.Method) != "floor" || !v.LowerBound {
		t.Errorf("frozen = %+v", v)
	}
	if usd == nil || usd.FloatString(2) != "3884.90" {
		t.Errorf("headline = %v", usd)
	}
}

// Even with an independent price, in the 2% band or outside it, the headline stays the floor; marked is served beside it.
func TestLPValueView_HeadlineIsAlwaysTheFloor(t *testing.T) {
	rd, b := lpFixtureRead(t, comet.MainnetBLNTUSDCPool, lpTestBLNTBackstop)
	spot, err := cometlp.PoolSpot(*rd.state, cometlp.USDCSAC)
	if err != nil {
		t.Fatal(err)
	}
	qp := lpQuote("1")
	for _, other := range []*big.Rat{spot, new(big.Rat).Mul(spot, big.NewRat(103, 100))} {
		pr := lpPrices(qp, true)
		pr.Other = other
		v, usd := lpValueView(comet.MainnetBLNTUSDCPool, rd, b, qp, pr)
		if str(v.Method) != "floor" || !v.LowerBound || v.Marked == nil || usd == nil || usd.FloatString(2) != "3884.90" {
			t.Errorf("other %s: method %s lower %v marked %s usd %v", other.FloatString(9), str(v.Method), v.LowerBound, str(v.Marked), usd)
		}
	}
}

// A state outside the formulas' layout serves no pool facts: they would be read from a record the formulas refused.
func TestLPValueView_InvalidStateServesNoFacts(t *testing.T) {
	rd, b := lpFixtureRead(t, comet.MainnetBackstopPool, lpTestBlendBackstopV2)
	bad := *rd.state
	bad.Records = append([]cometlp.Record(nil), bad.Records...)
	bad.Records[1].Scalar = big.NewInt(1)
	rd.state = &bad
	v, usd := lpValueView(comet.MainnetBackstopPool, rd, b, lpQuote("1"), lpPrices(lpQuote("1"), true))
	if usd != nil || str(v.Reason) != cometlp.ReasonLPStateInvalid || v.PoolDepleted || v.PoolQuoteBalance != nil || v.PoolTotalShares != nil {
		t.Errorf("invalid state = %+v", v)
	}
}

// A withheld (thin or gated) quote price values nothing in USD; the price-free quote amounts still serve.
func TestLPValueView_WithheldQuotePrice(t *testing.T) {
	rd, b := lpFixtureRead(t, comet.MainnetBLNTXLMPool, lpTestBLNTBackstop)
	qp := lpQuotePrice{reason: backstopUSDWithheld}
	v, usd := lpValueView(comet.MainnetBLNTXLMPool, rd, b, qp, lpPrices(qp, false))
	if usd != nil || v.Floor != nil || v.Implied != nil || str(v.Reason) != backstopUSDWithheld || str(v.FloorQuote) != "52474.0537024" {
		t.Errorf("withheld = %+v", v)
	}
}

// The production prices never carry an independent price for the other leg: none excluding these pools' trades exists.
func TestLPPrices_NoIndependentOtherPrice(t *testing.T) {
	if pr := lpPrices(lpQuote("1"), true); pr.Other != nil || pr.QuoteLowerBound == nil || pr.Quote.Cmp(big.NewRat(1, 1)) != 0 {
		t.Errorf("prices = %+v", pr)
	}
}
