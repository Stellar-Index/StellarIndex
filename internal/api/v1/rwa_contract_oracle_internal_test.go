package v1

import (
	"log/slog"
	"math/big"
	"testing"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/canonical"
	"github.com/Stellar-Index/StellarIndex/internal/pricingguard"
	"github.com/Stellar-Index/StellarIndex/internal/storage/timescale"
)

const (
	contractOracleXAUm    = "CC2RBGYNCFBCVENIDL5BFBWPH4OUZM2UA3OD2K2N54GLMWCC4KWPVAGO"
	contractOracleDeJTRSY = "CBI7UCH5KGSVQRO5H4SUCZUTZABCITZLRHQQZTWL2TK4RZ72TAR6IHRV"
)

// contractOracleSnap is a snapshot carrying rwa:<feed> from redstone at the given 8-dp value, published at asOf.
func contractOracleSnap(t *testing.T, feed, raw string, asOf time.Time) rwaReferences {
	t.Helper()
	n, ok := new(big.Int).SetString(raw, 10)
	if !ok {
		t.Fatalf("bad raw value %q", raw)
	}
	return rwaReferenceSnapshotFrom([]canonical.OracleUpdate{{
		Source: "redstone", Asset: canonical.Asset{Type: canonical.AssetRWA, Code: feed}, Quote: fiatAsset(t, "USD"),
		Price: canonical.NewAmount(n), Decimals: 8, Timestamp: asOf,
	}})
}

// TestRWAContractOracle_LookAlikeContractGetsNoFeed: a contract that is not XAUm, calling itself XAUm beside a live
// rwa:XAUm row, is refused as unbound; only the exact address is valued on the feed, at supply × value with no float.
func TestRWAContractOracle_LookAlikeContractGetsNoFeed(t *testing.T) {
	now := time.Now()
	snap := contractOracleSnap(t, "XAUm", "411567000000", now.Add(-time.Hour))

	foreign := contractMember(issuerNAVForeignC, "XAUm")
	rwaApplyReference(foreign, snap, nil, listingAnswered(nil), now)
	if foreign.Reference != nil || foreign.ReferenceValuation.Status != RWAPremiumContractNotBound {
		t.Errorf("look-alike XAUm = %+v / %q, want %s", foreign.Reference, foreign.ReferenceValuation.Status, RWAPremiumContractNotBound)
	}

	bound := contractMember(contractOracleXAUm, "XAUm")
	rwaApplyReference(bound, snap, nil, listingAnswered(nil), now)
	if bound.Reference == nil || bound.Reference.Provenance != RWAReferenceOracleNAV || bound.Reference.Feed != "rwa:XAUm" {
		t.Fatalf("bound XAUm = %+v / %q", bound.Reference, bound.ReferenceValuation.Status)
	}
	// 1,000 tokens × 4115.67.
	if got := bound.ReferenceValuation.ValueUSD; got == nil || *got != "4115670.00" {
		t.Errorf("XAUm valuation = %+v, want 4115670.00", bound.ReferenceValuation)
	}
	if bound.Valuation.MarketCapUSD != nil || bound.Premium.Status != RWAPremiumNoMarketPrice {
		t.Errorf("market basis = %+v, premium = %+v; the reference must not become a market figure", bound.Valuation, bound.Premium)
	}
}

// TestRWAContractOracle_AgeOutageAndWithholding: the bound contract follows the oracle arm's rules. Past the 72h label the
// value is served stale; past the 7-day limit it is refused, not served as fresh; an oracle read that did not answer
// refuses the row rather than falling to the listing price; an excluded feed reaches no field of the row.
func TestRWAContractOracle_AgeOutageAndWithholding(t *testing.T) {
	now := time.Now()
	listed := map[string]timescale.ListingEntry{contractOracleDeJTRSY: {PriceUSD: "1.02", PricedAt: now.Add(-time.Hour), Source: "coingecko", ListingID: "dejtrsy"}}

	stale := contractMember(contractOracleDeJTRSY, "deJTRSY")
	rwaApplyReference(stale, contractOracleSnap(t, "deJTRSY", "103150000", now.Add(-4*24*time.Hour)), listed, listingAnswered(nil), now)
	if stale.Reference == nil || !stale.Reference.Stale || stale.Reference.Provenance != RWAReferenceOracleNAV {
		t.Errorf("4-day-old feed = %+v, want the oracle value labelled stale", stale.Reference)
	}

	expired := contractMember(contractOracleDeJTRSY, "deJTRSY")
	rwaApplyReference(expired, contractOracleSnap(t, "deJTRSY", "103150000", now.Add(-8*24*time.Hour)), listed, listingAnswered(nil), now)
	if expired.Reference != nil || expired.ReferenceValuation.Status != RWAPremiumReferenceExpired {
		t.Errorf("8-day-old feed = %+v / %q, want %s", expired.Reference, expired.ReferenceValuation.Status, RWAPremiumReferenceExpired)
	}

	down := contractMember(contractOracleDeJTRSY, "deJTRSY")
	rwaApplyReference(down, rwaReferences{}, listed, listingAnswered(nil), now)
	if down.Reference != nil || down.ReferenceValuation.Status != RWAPremiumReferenceUnavailable {
		t.Errorf("oracle down = %+v / %q, want %s and no listing fallback", down.Reference, down.ReferenceValuation.Status, RWAPremiumReferenceUnavailable)
	}

	snap := contractOracleSnap(t, "deJTRSY", "103150000", now.Add(-time.Hour))
	snap.withheldFeed = map[string]rwaWithheldRef{"deJTRSY": {w: pricingguard.WithheldSourceExcluded, source: "redstone"}}
	held := contractMember(contractOracleDeJTRSY, "deJTRSY")
	rwaApplyReference(held, snap, listed, listingAnswered(nil), now)
	if held.Reference != nil || held.ReferenceValuation.ValueUSD != nil || held.ReferenceValuation.Status != RWAPremiumReferenceSourceExcluded {
		t.Errorf("excluded feed = %+v / %+v, want nothing served", held.Reference, held.ReferenceValuation)
	}
}

// TestRWAContractOracle_ListingBoundsTheFeed: a feed outside the served guard's band of the address's own listing price
// is a unit slip (an ounce value on a gram token), refused; inside it, the oracle value outranks the listing price.
func TestRWAContractOracle_ListingBoundsTheFeed(t *testing.T) {
	now := time.Now()
	snap := contractOracleSnap(t, "XAUm", "411567000000", now.Add(-time.Hour))
	listing := func(price string) map[string]timescale.ListingEntry {
		return map[string]timescale.ListingEntry{contractOracleXAUm: {PriceUSD: price, PricedAt: now.Add(-time.Hour), Source: "coingecko", ListingID: "xaum"}}
	}
	slip := contractMember(contractOracleXAUm, "XAUm")
	rwaApplyReference(slip, snap, listing("132.31"), listingAnswered(nil), now)
	if slip.Reference != nil || slip.ReferenceValuation.Status != RWAPremiumReferenceOutsideListingBound {
		t.Errorf("feed 31x the listing = %+v / %q, want %s", slip.Reference, slip.ReferenceValuation.Status, RWAPremiumReferenceOutsideListingBound)
	}
	ok := contractMember(contractOracleXAUm, "XAUm")
	rwaApplyReference(ok, snap, listing("3653.79"), listingAnswered(nil), now)
	if ok.Reference == nil || ok.Reference.Provenance != RWAReferenceOracleNAV {
		t.Errorf("feed within the band = %+v, want the oracle value", ok.Reference)
	}
}

// TestRWAHistoryCandidates_ContractBindsOnTheAddress: a contract member enters the value series only on its exact
// address's feed; a symbol-alike contract is tallied contract_not_bound and a scam-tagged one issuer_flagged.
func TestRWAHistoryCandidates_ContractBindsOnTheAddress(t *testing.T) {
	excluded := map[string]int{}
	got := rwaHistoryCandidates(rwaMembership{contracts: []rwaContractMember{
		{contractID: contractOracleDeJTRSY, symbol: "deJTRSY"},
		{contractID: issuerNAVForeignC, symbol: "deJTRSY"},
		{contractID: contractOracleXAUm, symbol: "XAUm", dirTags: []string{"scam"}},
	}}, excluded)
	if len(got) != 1 || got[0].sac != contractOracleDeJTRSY || got[0].feed != "deJTRSY" || got[0].decimals != rwaHistoryDecimalsUnread {
		t.Fatalf("candidates = %+v, want only deJTRSY on its own address with its scale unread", got)
	}
	if excluded[RWAHistoryExcludedContract] != 1 || excluded[RWAHistoryExcludedIssuerFlagged] != 1 {
		t.Errorf("excluded = %v, want one contract_not_bound and one issuer_flagged", excluded)
	}
}

// TestRWAHistoryContractScales_UnknownScaleIsRefused: a contract whose decimals nothing can read is tallied
// decimals_unavailable, never defaulted to 7.
func TestRWAHistoryContractScales_UnknownScaleIsRefused(t *testing.T) {
	s := &Server{logger: slog.New(slog.DiscardHandler)}
	excluded := map[string]int{}
	got, ok := s.rwaHistoryContractScales(t.Context(), []rwaHistoryCandidate{{sac: contractOracleDeJTRSY, decimals: rwaHistoryDecimalsUnread}}, excluded)
	if !ok || len(got) != 0 || excluded[RWAHistoryExcludedDecimalsUnknown] != 1 {
		t.Errorf("got %+v ok=%v excluded=%v, want the member refused as decimals_unavailable", got, ok, excluded)
	}
}
