package v1

import (
	"context"
	"errors"
	"log/slog"
	"math/big"
	"slices"
	"testing"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/canonical"
	"github.com/Stellar-Index/StellarIndex/internal/pricingguard"
	"github.com/Stellar-Index/StellarIndex/internal/storage/clickhouse"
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
	rwaApplyReference(bound, snap, xaumListed("3653.79", now), listingAnswered(nil), now)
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

func xaumListed(price string, now time.Time) map[string]timescale.ListingEntry {
	return map[string]timescale.ListingEntry{contractOracleXAUm: {PriceUSD: price, PricedAt: now.Add(-time.Hour), Source: "coingecko", ListingID: "xaum"}}
}

// TestRWAContractOracle_ListingOnlyFeedNeedsAListingPrice: XAUm's only check is its listing price, so with no listing row,
// or one past the age limit, its feed value is refused as reference_uncorroborated rather than served unchecked. deJTRSY,
// corroborated by its own market, is served from its feed with no listing row at all.
func TestRWAContractOracle_ListingOnlyFeedNeedsAListingPrice(t *testing.T) {
	now := time.Now()
	snap := contractOracleSnap(t, "XAUm", "411567000000", now.Add(-time.Hour))
	expired := map[string]timescale.ListingEntry{contractOracleXAUm: {PriceUSD: "3653.79", PricedAt: now.Add(-8 * 24 * time.Hour), Source: "coingecko", ListingID: "xaum"}}
	for name, listings := range map[string]map[string]timescale.ListingEntry{"no listing row": nil, "expired listing row": expired} {
		a := contractMember(contractOracleXAUm, "XAUm")
		rwaApplyReference(a, snap, listings, listingAnswered(nil), now)
		if a.Reference != nil || a.ReferenceValuation.ValueUSD != nil || a.ReferenceValuation.Status != RWAPremiumReferenceUncorroborated {
			t.Errorf("%s: XAUm = %+v / %+v, want %s and nothing served", name, a.Reference, a.ReferenceValuation, RWAPremiumReferenceUncorroborated)
		}
	}
	j := contractMember(contractOracleDeJTRSY, "deJTRSY")
	rwaApplyReference(j, contractOracleSnap(t, "deJTRSY", "103150000", now.Add(-time.Hour)), nil, listingAnswered(nil), now)
	if j.Reference == nil || j.Reference.Provenance != RWAReferenceOracleNAV {
		t.Errorf("deJTRSY with no listing row = %+v / %q, want its feed value", j.Reference, j.ReferenceValuation.Status)
	}
}

// TestRWAContractOracle_ServesOnlyThePinnedSource: Chainlink also publishes rwa:XAUm. A newer Chainlink row, alone or beside
// RedStone's, never becomes the served value on /v1/rwa/assets, nor the history series' source; a bound classic feed is
// pinned the same way.
func TestRWAContractOracle_ServesOnlyThePinnedSource(t *testing.T) {
	now := time.Now()
	row := func(source, asset, raw string, at time.Time) canonical.OracleUpdate {
		n, _ := new(big.Int).SetString(raw, 10)
		return canonical.OracleUpdate{
			Source: source, Asset: canonical.Asset{Type: canonical.AssetRWA, Code: asset}, Quote: fiatAsset(t, "USD"),
			Price: canonical.NewAmount(n), Decimals: 8, Timestamp: at,
		}
	}
	snap := rwaReferenceSnapshotFrom([]canonical.OracleUpdate{
		row("redstone", "XAUm", "411567000000", now.Add(-2*time.Hour)),
		row("chainlink-stellar", "XAUm", "500000000000", now.Add(-time.Minute)),
		row("chainlink-stellar", "USTRY", "200000000", now.Add(-time.Minute)),
	})
	a := contractMember(contractOracleXAUm, "XAUm")
	rwaApplyReference(a, snap, xaumListed("3653.79", now), listingAnswered(nil), now)
	if a.Reference == nil || a.Reference.Source != "redstone" || a.Reference.PriceUSD != "4115.67000000" {
		t.Errorf("XAUm reference = %+v, want RedStone's 4115.67", a.Reference)
	}
	if _, ok := snap.byFeed["USTRY"]; ok {
		t.Error("a Chainlink rwa:USTRY row entered the snapshot; USTRY is pinned to redstone")
	}
	only := rwaReferenceSnapshotFrom([]canonical.OracleUpdate{row("chainlink-stellar", "XAUm", "411567000000", now.Add(-time.Minute))})
	b := contractMember(contractOracleXAUm, "XAUm")
	rwaApplyReference(b, only, xaumListed("3653.79", now), listingAnswered(nil), now)
	if b.Reference != nil || b.ReferenceValuation.Status != RWAPremiumNoReference {
		t.Errorf("Chainlink-only XAUm = %+v / %q, want %s", b.Reference, b.ReferenceValuation.Status, RWAPremiumNoReference)
	}

	series := rwaReduceFeedSeries([]timescale.OracleDayPoint{
		oracleDay("redstone", "XAUm", 1, 411567000000, 8),
		oracleDay("chainlink-stellar", "XAUm", 1, 500000000000, 8),
		oracleDay("chainlink-stellar", "XAUm", 2, 500000000000, 8),
	})
	if s := series["XAUm"]; s == nil || s.source != "redstone" || len(s.days) != 1 {
		t.Errorf("history XAUm series = %+v, want RedStone's one day", s)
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

type histDecimalsStub map[string]error

func (s histDecimalsStub) TokenDecimals(_ context.Context, id string) (uint32, bool, error) {
	if err, failed := s[id]; failed {
		return 0, false, err
	}
	return 18, true, nil
}

type histNonstandardStub []timescale.NonstandardDecimalsAsset

func (s histNonstandardStub) LoadNonstandardDecimalsAssets(context.Context) ([]timescale.NonstandardDecimalsAsset, error) {
	return s, nil
}

// TestRWAHistoryContractScales_OneFailedReadCostsOneMember: with no reader a contract's scale is unknown and it is tallied
// decimals_unavailable, never defaulted to 7. One contract's failed read tallies that member the same way and marks the set
// incomplete; the other members are kept, and a projection-confirmed scale answers for a failed lake read.
func TestRWAHistoryContractScales_OneFailedReadCostsOneMember(t *testing.T) {
	unread := func() rwaHistoryCandidate {
		return rwaHistoryCandidate{sac: contractOracleDeJTRSY, decimals: rwaHistoryDecimalsUnread, contract: true}
	}
	s := &Server{logger: slog.New(slog.DiscardHandler)}
	excluded := map[string]int{}
	got, cut := s.rwaHistoryContractScales(t.Context(), []rwaHistoryCandidate{unread()}, excluded)
	if cut || len(got) != 0 || excluded[RWAHistoryExcludedDecimalsUnknown] != 1 {
		t.Errorf("unwired: got %+v cut=%v excluded=%v, want decimals_unavailable and no cut", got, cut, excluded)
	}

	s.TokenDecimals = histDecimalsStub{contractOracleDeJTRSY: errors.New("lake down")}
	excluded = map[string]int{}
	classic := rwaHistoryCandidate{sac: "CSAC", decimals: 7}
	xaum := rwaHistoryCandidate{sac: contractOracleXAUm, decimals: rwaHistoryDecimalsUnread, contract: true}
	got, cut = s.rwaHistoryContractScales(t.Context(), []rwaHistoryCandidate{unread(), classic, xaum}, excluded)
	if !cut || len(got) != 2 || got[0].sac != "CSAC" || got[1].decimals != 18 || excluded[RWAHistoryExcludedDecimalsUnknown] != 1 {
		t.Errorf("one failed read: got %+v cut=%v excluded=%v, want deJTRSY tallied, the set cut, the rest kept", got, cut, excluded)
	}

	s.NonstandardDecimals = NewNonstandardDecimalsCache(histNonstandardStub{{Asset: contractOracleDeJTRSY, Decimals: 18, Source: "aquarius"}}, nil)
	if err := s.NonstandardDecimals.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	excluded = map[string]int{}
	got, cut = s.rwaHistoryContractScales(t.Context(), []rwaHistoryCandidate{unread()}, excluded)
	if cut || len(got) != 1 || got[0].decimals != 18 || len(excluded) != 0 {
		t.Errorf("confirmed fallback: got %+v cut=%v excluded=%v, want the projection-confirmed 18", got, cut, excluded)
	}
}

type histSupplyStub struct {
	sup clickhouse.TokenSupply
	err error
}

func (s histSupplyStub) TokenSupply(context.Context, string) (clickhouse.TokenSupply, error) {
	return s.sup, s.err
}
func (histSupplyStub) NativeTotalCoins(context.Context) (int64, uint32, error) { return 0, 0, nil }

type histStorageStub struct{ total int64 }

func (s histStorageStub) ContractStorageSupply(_ context.Context, id string) (clickhouse.ContractStorageSupply, error) {
	return clickhouse.ContractStorageSupply{ContractID: id, Total: big.NewInt(s.total), BalanceEntries: 3}, nil
}

// TestRWAHistoryContractSupply_HeldBalancesAboveTheNetRefuseTheSeries: where held balances exceed the flow-log net, the
// point-in-time surface serves the balances and the log is short, so the history tallies the member supply_incomplete
// rather than plot a silent floor. Balances at or below the net keep it; a failed read tallies it and cuts the set.
func TestRWAHistoryContractSupply_HeldBalancesAboveTheNetRefuseTheSeries(t *testing.T) {
	cand := []rwaHistoryCandidate{{sac: contractOracleDeJTRSY, contract: true, decimals: 18}, {sac: "CSAC", decimals: 7}}
	net := clickhouse.TokenSupply{ContractID: contractOracleDeJTRSY, Total: big.NewInt(1000), FlowCount: 4}
	for name, tc := range map[string]struct {
		storage int64
		err     error
		kept    int
		cut     bool
	}{
		"balances above the net": {storage: 1500, kept: 1},
		"balances equal the net": {storage: 1000, kept: 2},
		"supply read failed":     {storage: 1000, err: errors.New("lake down"), kept: 1, cut: true},
	} {
		s := &Server{logger: slog.New(slog.DiscardHandler), TokenSupply: histSupplyStub{sup: net, err: tc.err}, ContractStorageSupply: histStorageStub{tc.storage}}
		excluded := map[string]int{}
		got, cut := s.rwaHistoryContractSupply(t.Context(), slices.Clone(cand), excluded)
		wantTally := len(cand) - tc.kept
		if len(got) != tc.kept || cut != tc.cut || excluded[RWAHistoryExcludedSupplyIncomplete] != wantTally {
			t.Errorf("%s: kept %d cut=%v excluded=%v, want %d kept, cut=%v, %d supply_incomplete", name, len(got), cut, excluded, tc.kept, tc.cut, wantTally)
		}
	}
}

// TestRWAHistoryCandidates_ReReadTagsWithholdAContract: the series re-reads the directory for contract addresses as it does
// for classic issuers, so a scam tag added after the membership was built withholds the contract, as does the curated list.
func TestRWAHistoryCandidates_ReReadTagsWithholdAContract(t *testing.T) {
	s := &Server{logger: slog.New(slog.DiscardHandler), Directory: scamTaggedDirectory{}}
	m, ok := s.rwaSeriesMembers(t.Context(), rwaMembership{contracts: []rwaContractMember{{contractID: contractOracleDeJTRSY, symbol: "deJTRSY"}}})
	if !ok {
		t.Fatal("directory read reported failed")
	}
	excluded := map[string]int{}
	if got := rwaHistoryCandidates(m, excluded); len(got) != 0 || excluded[RWAHistoryExcludedIssuerFlagged] != 1 {
		t.Errorf("candidates = %+v, excluded = %v, want the newly tagged contract withheld as issuer_flagged", got, excluded)
	}
}
