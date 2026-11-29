package v1

import (
	"math/big"
	"testing"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/canonical"
	"github.com/Stellar-Index/StellarIndex/internal/sources/external"
	"github.com/Stellar-Index/StellarIndex/internal/storage/timescale"
)

const (
	issuerNAVEtherfuse = "GCRYUGD5NVARGXT56XEZI5CIFCQETYHAPQQTHO2O3IQZTHDH4LATMYWC"
	issuerNAVEurSAFO   = "CBOOCGZSVRSZFRE4U2NWR2B4RXYVJWRCBTGOUD2JPI2TDJPWMTJX7FZP"
	issuerNAVForeignC  = "CAAQEAYEAUDAOCAJBIFQYDIOB4IBCEQTCQKRMFYYDENBWHA5DYPSBFLM"
)

// A Sunday evening, two days after issuerNAVFriday.
var issuerNAVNow = time.Date(2026, 11, 29, 22, 0, 0, 0, time.UTC)

func issuerNAVRow(t *testing.T, source, symbol, ccy string, scaled int64, at time.Time) canonical.OracleUpdate {
	t.Helper()
	asset, err := canonical.NewOracleRawAsset(symbol)
	if err != nil {
		t.Fatal(err)
	}
	return canonical.OracleUpdate{Source: source, Asset: asset, Quote: fiatAsset(t, ccy), Price: canonical.NewAmount(big.NewInt(scaled)), Decimals: 8, Timestamp: at}
}

// issuerNAVSnap is a judged snapshot with EUR at 1.10 dated the day before now.
func issuerNAVSnap(rows ...canonical.OracleUpdate) rwaReferences {
	snap := rwaReferenceSnapshotFrom(rows)
	snap.fxUSD = map[string]rwaFXRate{"EUR": {rate: big.NewRat(11, 10), wire: "1.10", asOf: issuerNAVNow.Add(-24 * time.Hour)}}
	return snap
}

func contractMember(id, code string) *RWAAsset {
	supply := "100000000" // 1,000 tokens at 5 dp
	return &RWAAsset{AssetID: id, ContractID: id, Code: code, CirculatingSupply: &supply, Decimals: intPtr(5)}
}

// A Friday NAV day, the weekday the staleness table counts from.
var issuerNAVFriday = time.Date(2026, 11, 27, 0, 0, 0, 0, time.UTC)

// TestRWAIssuerNAV_IdentityBound: the series binds to the exact contract or (code, issuer). A contract naming itself eurSAFO
// and an EUROB from another issuer, each beside the real series, get no issuer NAV; the bound identities do.
func TestRWAIssuerNAV_IdentityBound(t *testing.T) {
	snap := issuerNAVSnap(
		issuerNAVRow(t, "spiko", "eurSAFO", "EUR", 101843200, issuerNAVFriday),
		issuerNAVRow(t, "etherfuse", "EUROB", "EUR", 103380600, issuerNAVNow.Add(-time.Hour)),
	)
	foreign := contractMember(issuerNAVForeignC, "eurSAFO")
	rwaApplyReference(foreign, snap, nil, listingAnswered(nil), issuerNAVNow)
	if foreign.Reference != nil || foreign.ReferenceValuation.Status != RWAPremiumContractNotBound {
		t.Errorf("foreign eurSAFO contract = %+v / %q, want %s", foreign.Reference, foreign.ReferenceValuation.Status, RWAPremiumContractNotBound)
	}
	fake := fundNAVAsset("EUROB", wttsIssuer)
	rwaApplyReference(fake, snap, nil, listingAnswered(nil), issuerNAVNow)
	if fake.Reference != nil || fake.ReferenceValuation.Status != RWAPremiumNotBound {
		t.Errorf("EUROB from another issuer = %+v / %q, want %s", fake.Reference, fake.ReferenceValuation.Status, RWAPremiumNotBound)
	}

	bound := contractMember(issuerNAVEurSAFO, "eurSAFO")
	rwaApplyReference(bound, snap, nil, listingAnswered(nil), issuerNAVNow)
	if bound.Reference == nil || bound.Reference.Provenance != RWAReferenceIssuerNAV || bound.Reference.PriceUSD != "1.1202752" {
		t.Errorf("bound eurSAFO = %+v", bound.Reference)
	}
	eurob := fundNAVAsset("EUROB", issuerNAVEtherfuse)
	rwaApplyReference(eurob, snap, nil, listingAnswered(nil), issuerNAVNow)
	if eurob.Reference == nil || eurob.Reference.Provenance != RWAReferenceIssuerNAV || eurob.Reference.Source != "etherfuse" ||
		eurob.Reference.IssuerNAV == nil || eurob.Reference.IssuerNAV.Value != "1.033806" {
		t.Errorf("bound EUROB = %+v", eurob.Reference)
	}
	// 1,000 tokens × 1.033806 EUR × 1.10.
	if got := eurob.ReferenceValuation.ValueUSD; got == nil || *got != "1137.19" {
		t.Errorf("EUROB valuation = %+v", eurob.ReferenceValuation)
	}
}

// TestRWAIssuerNAV_ArmOrder: the issuer NAV outranks the listing price on a contract row, the oracle outranks the issuer NAV
// on a classic row (the issuer NAV then raises nav_disagreement past 0.5%), and with no issuer row the listing arm answers
// under its own provenance.
func TestRWAIssuerNAV_ArmOrder(t *testing.T) {
	snap := issuerNAVSnap(issuerNAVRow(t, "spiko", "eurSAFO", "EUR", 101843200, issuerNAVFriday))
	listed := map[string]timescale.ListingEntry{issuerNAVEurSAFO: {PriceUSD: "1.11", PricedAt: issuerNAVNow.Add(-time.Hour), Source: "coingecko", ListingID: "spiko-eursafo"}}

	a := contractMember(issuerNAVEurSAFO, "eurSAFO")
	rwaApplyReference(a, snap, listed, listingAnswered(nil), issuerNAVNow)
	if a.Reference == nil || a.Reference.Provenance != RWAReferenceIssuerNAV {
		t.Errorf("eurSAFO with a listing price = %+v, want the issuer NAV", a.Reference)
	}
	b := contractMember(issuerNAVEurSAFO, "eurSAFO")
	rwaApplyReference(b, issuerNAVSnap(), listed, listingAnswered(nil), issuerNAVNow)
	if b.Reference == nil || b.Reference.Provenance != RWAReferenceListingPrice {
		t.Errorf("eurSAFO with no issuer row = %+v, want the listing price under its own provenance", b.Reference)
	}

	for _, tc := range []struct {
		name   string
		mxn    int64 // CETES NAV in MXN at 8 dp
		differ bool
	}{{"agrees", 119422600, false}, {"differs", 125000000, true}} {
		t.Run(tc.name, func(t *testing.T) {
			s := issuerNAVSnap(issuerNAVRow(t, "etherfuse", "CETES", "MXN", tc.mxn, issuerNAVNow.Add(-time.Hour)))
			s.fxUSD["MXN"] = rwaFXRate{rate: big.NewRat(50885, 1000000), wire: "0.050885", asOf: issuerNAVNow.Add(-24 * time.Hour)}
			s.byFeed["CETES"] = rwaReference{priceUSD: big.NewRat(60765, 1000000), wire: "0.060765", source: "redstone", feed: "rwa:CETES", asOf: issuerNAVNow.Add(-time.Hour)}
			c := fundNAVAsset("CETES", issuerNAVEtherfuse)
			rwaApplyReference(c, s, nil, listingAnswered(nil), issuerNAVNow)
			if c.Reference == nil || c.Reference.Provenance != RWAReferenceOracleNAV || c.Reference.NAVDisagreement != tc.differ {
				t.Errorf("CETES = %+v, want the oracle served with nav_disagreement=%v", c.Reference, tc.differ)
			}
		})
	}
}

// TestRWAIssuerNAV_StalenessAndExpiry: a Friday NAV is current through Monday and one holiday more, labelled stale after,
// refused past five days; a binding past its review date is labelled.
func TestRWAIssuerNAV_StalenessAndExpiry(t *testing.T) {
	for _, tc := range []struct {
		now   time.Time
		stale bool
	}{
		{time.Date(2026, 11, 29, 23, 0, 0, 0, time.UTC), false}, // Sunday
		{time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC), false},  // Monday, before Monday's NAV
		{time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC), false},   // Tuesday: Monday missed, one holiday
		{time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC), true},    // Wednesday: two business days missed
	} {
		if got := rwaIssuerNAVStale(issuerNAVFriday, tc.now); got != tc.stale {
			t.Errorf("Friday NAV at %s: stale = %v, want %v", tc.now.Weekday(), got, tc.stale)
		}
	}

	snap := issuerNAVSnap(issuerNAVRow(t, "spiko", "eurSAFO", "EUR", 101843200, issuerNAVFriday))
	expired := contractMember(issuerNAVEurSAFO, "eurSAFO")
	rwaApplyReference(expired, snap, nil, listingAnswered(nil), issuerNAVFriday.Add(rwaIssuerNAVMaxAge+time.Hour))
	if expired.Reference != nil || expired.ReferenceValuation.Status != RWAPremiumReferenceExpired {
		t.Errorf("a NAV past five days = %+v / %q, want %s", expired.Reference, expired.ReferenceValuation.Status, RWAPremiumReferenceExpired)
	}

	late := time.Date(2027, 3, 1, 12, 0, 0, 0, time.UTC)
	fresh := issuerNAVSnap(issuerNAVRow(t, "spiko", "eurSAFO", "EUR", 101843200, late.Truncate(24*time.Hour)))
	fresh.fxUSD["EUR"] = rwaFXRate{rate: big.NewRat(11, 10), wire: "1.10", asOf: late.Add(-time.Hour)}
	due := contractMember(issuerNAVEurSAFO, "eurSAFO")
	rwaApplyReference(due, fresh, nil, listingAnswered(nil), late)
	if due.Reference == nil || !due.Reference.Stale {
		t.Errorf("binding past its review date = %+v, want served and stale", due.Reference)
	}
}

// TestRWAIssuerNAV_SnapshotKeepsItApart: an issuer row lands only in issuerNAV, as exact decimal text, never among the
// instrument feeds a premium is measured against, and its source can never feed VWAP.
func TestRWAIssuerNAV_SnapshotKeepsItApart(t *testing.T) {
	snap := rwaReferenceSnapshotFrom([]canonical.OracleUpdate{issuerNAVRow(t, "spiko", "eurSAFO", "EUR", 101843200, issuerNAVFriday)})
	if len(snap.byFeed) != 0 || len(snap.fundNAV) != 0 || len(snap.globalUSD) != 0 {
		t.Errorf("issuer row leaked into another arm: %+v", snap)
	}
	got, ok := snap.issuerNAV["spiko/eurSAFO"]
	if !ok || got.wire != "1.018432" || got.currency != "EUR" || got.nav.Cmp(big.NewRat(1018432, 1000000)) != 0 {
		t.Errorf("issuerNAV = %+v", snap.issuerNAV)
	}
	for _, src := range []string{"spiko", "etherfuse"} {
		if external.IncludeInVWAP(src) || external.Lookup(src).DefaultWeight != 0 || external.RedistributionBarred(src) || external.Credit(src) == "" {
			t.Errorf("registry row for %s = %+v, want servable, credited, weight 0 and never VWAP", src, external.Lookup(src))
		}
	}
}
