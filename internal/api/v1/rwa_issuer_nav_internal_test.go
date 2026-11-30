package v1

import (
	"context"
	"errors"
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

// TestRWAIssuerNAV_ArmOrder: the issuer NAV outranks the listing price on a contract row; a bound series with no row in
// the stream refuses the row rather than handing it to the listing price; only an oracle read that did not answer leaves
// it to the listing arm.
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
	if b.Reference != nil || b.ReferenceValuation.Status != RWAPremiumNoReference {
		t.Errorf("eurSAFO with no issuer row = %+v / %q, want %s", b.Reference, b.ReferenceValuation.Status, RWAPremiumNoReference)
	}
	down := issuerNAVSnap()
	down.available = false
	c := contractMember(issuerNAVEurSAFO, "eurSAFO")
	rwaApplyReference(c, down, listed, listingAnswered(nil), issuerNAVNow)
	if c.Reference == nil || c.Reference.Provenance != RWAReferenceListingPrice {
		t.Errorf("eurSAFO with the oracle read down = %+v, want the listing price", c.Reference)
	}
}

// TestRWAIssuerNAV_DisagreementNeedsAContemporaryFXRate: on the oracle-bound CETES the oracle figure is served; the issuer
// NAV raises nav_disagreement past 0.5% only when its MXN rate is dated within a day of the oracle push. Through a rate
// three days older a week's peso move would read as disagreement, so no comparison is made and the flag stays absent.
func TestRWAIssuerNAV_DisagreementNeedsAContemporaryFXRate(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mxn    int64 // CETES NAV in MXN at 8 dp
		fxAge  time.Duration
		differ bool
	}{
		{"agrees, fresh rate", 119422600, 2 * time.Hour, false},
		{"differs, fresh rate", 125000000, 2 * time.Hour, true},
		{"differs, rate three days old", 125000000, 72 * time.Hour, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := issuerNAVSnap(issuerNAVRow(t, "etherfuse", "CETES", "MXN", tc.mxn, issuerNAVNow.Add(-time.Hour)))
			s.fxUSD["MXN"] = rwaFXRate{rate: big.NewRat(50885, 1000000), wire: "0.050885", asOf: issuerNAVNow.Add(-tc.fxAge)}
			s.byFeed["CETES"] = rwaReference{priceUSD: big.NewRat(60765, 1000000), wire: "0.060765", source: "redstone", feed: "rwa:CETES", asOf: issuerNAVNow.Add(-time.Hour)}
			c := fundNAVAsset("CETES", issuerNAVEtherfuse)
			rwaApplyReference(c, s, nil, listingAnswered(nil), issuerNAVNow)
			if c.Reference == nil || c.Reference.Provenance != RWAReferenceOracleNAV || c.Reference.NAVDisagreement != tc.differ {
				t.Errorf("CETES = %+v, want the oracle served with nav_disagreement=%v", c.Reference, tc.differ)
			}
		})
	}
}

// TestRWAIssuerNAV_FutureRowNeverServed: a row dated after the snapshot's build cannot become the series' newest and mask
// the real one, nor read as fresh.
func TestRWAIssuerNAV_FutureRowNeverServed(t *testing.T) {
	past := time.Now().Add(-time.Hour).Truncate(time.Second)
	snap := rwaReferenceSnapshotFrom([]canonical.OracleUpdate{
		issuerNAVRow(t, "etherfuse", "EUROB", "EUR", 103380600, past),
		issuerNAVRow(t, "etherfuse", "EUROB", "EUR", 999900000, time.Now().Add(48*time.Hour)),
	})
	got, ok := snap.issuerNAV["etherfuse/EUROB"]
	if !ok || got.wire != "1.033806" || !got.asOf.Equal(past) {
		t.Errorf("EUROB = %+v, want the past row at %v", got, past)
	}
}

// TestRWAIssuerNAV_ListingBound: an issuer NAV more than 3x away from a usable listing price (the served guard's band) is
// refused, catching a slipped decimal on a series' first observation, when the poller has no previous NAV to bound it by;
// one inside the band is served, and with no listing price the NAV is served unbounded.
func TestRWAIssuerNAV_ListingBound(t *testing.T) {
	listedAt := func(price string) map[string]timescale.ListingEntry {
		return map[string]timescale.ListingEntry{issuerNAVEurSAFO: {PriceUSD: price, PricedAt: issuerNAVNow.Add(-time.Hour), Source: "coingecko", ListingID: "spiko-eursafo"}}
	}
	for _, tc := range []struct {
		name    string
		scaled  int64 // eurSAFO NAV in EUR at 8 dp
		listing map[string]timescale.ListingEntry
		status  string
	}{
		{"100x slip against a listing", 10184320000, listedAt("1.11"), RWAPremiumReferenceOutsideListingBound},
		{"inside the band", 101843200, listedAt("1.11"), ""},
		{"no listing price", 10184320000, nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			snap := issuerNAVSnap(issuerNAVRow(t, "spiko", "eurSAFO", "EUR", tc.scaled, issuerNAVFriday))
			a := contractMember(issuerNAVEurSAFO, "eurSAFO")
			rwaApplyReference(a, snap, tc.listing, listingAnswered(nil), issuerNAVNow)
			if tc.status != "" {
				if a.Reference != nil || a.ReferenceValuation.Status != tc.status {
					t.Errorf("reference = %+v / %q, want %s", a.Reference, a.ReferenceValuation.Status, tc.status)
				}
				return
			}
			if a.Reference == nil || a.Reference.Provenance != RWAReferenceIssuerNAV {
				t.Errorf("reference = %+v / %q, want the issuer NAV", a.Reference, a.ReferenceValuation.Status)
			}
		})
	}
}

// TestRWAIssuerNAV_StalenessAndExpiry: a Friday NAV is current through Monday and one holiday more, labelled stale after,
// refused past three missed business days; a binding past its review date is labelled.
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

	// Expiry counts missed business days too: served, labelled stale, through three missed; refused past them, with a listing
	// price on offer. The served reference keeps the NAV's own as_of.
	wednesday := time.Date(2026, 11, 25, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name    string
		nav, at time.Time
		expired bool
	}{
		{"Wednesday NAV, Monday after a Thursday+Friday closure (5.2 days)", wednesday, time.Date(2026, 11, 30, 5, 0, 0, 0, time.UTC), false},
		{"Wednesday NAV, Tuesday: three missed", wednesday, time.Date(2026, 12, 1, 23, 0, 0, 0, time.UTC), false},
		{"Wednesday NAV, Wednesday: four missed", wednesday, time.Date(2026, 12, 2, 1, 0, 0, 0, time.UTC), true},
		{"Friday NAV, next Thursday (6.9 days)", issuerNAVFriday, time.Date(2026, 12, 3, 23, 0, 0, 0, time.UTC), false},
		{"Friday NAV, next Friday (7 days)", issuerNAVFriday, time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC), true},
		{"Friday NAV, eight days", issuerNAVFriday, issuerNAVFriday.Add(8 * 24 * time.Hour), true},
	} {
		snap := rwaReferenceSnapshotFrom([]canonical.OracleUpdate{issuerNAVRow(t, "spiko", "eurSAFO", "EUR", 101843200, tc.nav)})
		snap.fxUSD = map[string]rwaFXRate{"EUR": {rate: big.NewRat(11, 10), wire: "1.10", asOf: tc.at.Add(-time.Hour)}}
		listed := timescale.ListingEntry{PriceUSD: "1.11", Source: "coingecko", ListingID: "spiko-eursafo", PricedAt: tc.at.Add(-time.Hour)}
		a := contractMember(issuerNAVEurSAFO, "eurSAFO")
		rwaApplyReference(a, snap, map[string]timescale.ListingEntry{issuerNAVEurSAFO: listed}, listingAnswered(nil), tc.at)
		if tc.expired {
			if a.Reference != nil || a.ReferenceValuation.Status != RWAPremiumReferenceExpired {
				t.Errorf("%s: %+v / %q, want %s", tc.name, a.Reference, a.ReferenceValuation.Status, RWAPremiumReferenceExpired)
			}
			continue
		}
		if a.Reference == nil || a.Reference.Provenance != RWAReferenceIssuerNAV || !a.Reference.Stale || a.Reference.AsOf != WireTime(tc.nav) {
			t.Errorf("%s: %+v / %q, want served labelled stale at the NAV's own as_of", tc.name, a.Reference, a.ReferenceValuation.Status)
		}
	}

	late := time.Date(2027, 3, 1, 12, 0, 0, 0, time.UTC)
	fresh := issuerNAVSnap()
	rwaAddIssuerNAV(fresh.issuerNAV, issuerNAVRow(t, "spiko", "eurSAFO", "EUR", 101843200, late.Truncate(24*time.Hour)), late)
	fresh.fxUSD["EUR"] = rwaFXRate{rate: big.NewRat(11, 10), wire: "1.10", asOf: late.Add(-time.Hour)}
	due := contractMember(issuerNAVEurSAFO, "eurSAFO")
	rwaApplyReference(due, fresh, nil, listingAnswered(nil), late)
	if due.Reference == nil || !due.Reference.Stale {
		t.Errorf("binding past its review date = %+v, want served and stale", due.Reference)
	}
}

// The production OracleHistory is the store; it must carry the series read, or a frozen figure would age from its re-stamp.
var _ interface {
	RWAOracleHistoryReader
	RWAIssuerNAVSeriesReader
} = (*timescale.Store)(nil)

// fakeIssuerNAVSeries serves stored series rows, as OracleSeriesWindow does: only the named streams, none after now.
type fakeIssuerNAVSeries struct {
	rows []canonical.OracleUpdate
	err  error
}

func (f fakeIssuerNAVSeries) OracleSeriesWindow(_ context.Context, keys []timescale.OracleStreamKey) ([]canonical.OracleUpdate, error) {
	want := map[timescale.OracleStreamKey]bool{}
	for _, k := range keys {
		want[timescale.OracleStreamKey{Source: k.Source, Asset: k.Asset, Quote: k.Quote}] = true
	}
	var out []canonical.OracleUpdate
	for _, u := range f.rows {
		if want[timescale.OracleStreamKey{Source: u.Source, Asset: u.Asset.String(), Quote: u.Quote.String()}] {
			out = append(out, u)
		}
	}
	return out, f.err
}

// hourlyEUROB is an Etherfuse series re-stamped every hour from start to end, its figure changing each hour when moving.
func hourlyEUROB(t *testing.T, start, end time.Time, moving bool) []canonical.OracleUpdate {
	t.Helper()
	var rows []canonical.OracleUpdate
	price := int64(103380600)
	for at := start; !at.After(end); at = at.Add(time.Hour) {
		rows = append(rows, issuerNAVRow(t, "etherfuse", "EUROB", "EUR", price, at))
		if moving {
			price++
		}
	}
	return rows
}

// servedEUROB builds the snapshot the way the fill does, from the newest row per stream then the stored series, at now.
func servedEUROB(t *testing.T, rows []canonical.OracleUpdate, now time.Time) *RWAAsset {
	t.Helper()
	snap := rwaReferenceSnapshotFrom([]canonical.OracleUpdate{rows[len(rows)-1]})
	if err := snap.ageIssuerNAV(context.Background(), fakeIssuerNAVSeries{rows: rows}, now); err != nil {
		t.Fatal(err)
	}
	snap.fxUSD = map[string]rwaFXRate{"EUR": {rate: big.NewRat(11, 10), wire: "1.10", asOf: now.Add(-time.Hour)}}
	a := fundNAVAsset("EUROB", issuerNAVEtherfuse)
	rwaApplyReference(a, snap, nil, listingAnswered(nil), now)
	return a
}

// TestRWAIssuerNAV_FrozenRestampedFigureAges: Etherfuse re-stamps an unchanged figure with a fresh calculatedAt every hour;
// the NAV ages from when that figure first appeared, on the valuation-day schedule, while as_of stays the newest stamp. A
// moving figure stays fresh. The origin comes from the stored rows, so a restarted API (or poller) reads the same age.
func TestRWAIssuerNAV_FrozenRestampedFigureAges(t *testing.T) {
	// Two weeks before issuerNAVFriday, so no row is dated after the wall clock the snapshot builder drops future rows by.
	friday := issuerNAVFriday.AddDate(0, 0, -14).Add(10 * time.Hour)
	day := func(n int) time.Time { return friday.Truncate(24*time.Hour).AddDate(0, 0, n).Add(12 * time.Hour) }
	for _, tc := range []struct {
		name           string
		now            time.Time
		moving         bool
		stale, expired bool
	}{
		{"frozen since Friday, Tuesday", day(4), false, false, false},
		{"frozen since Friday, Wednesday", day(5), false, true, false},
		{"frozen since Friday, next Friday", day(7), false, false, true},
		{"moving since Friday, next Thursday", day(6), true, false, false},
	} {
		rows := hourlyEUROB(t, friday, tc.now.Add(-30*time.Minute), tc.moving)
		a := servedEUROB(t, rows, tc.now)
		if tc.expired {
			if a.Reference != nil || a.ReferenceValuation.Status != RWAPremiumReferenceExpired {
				t.Errorf("%s: %+v / %q, want %s", tc.name, a.Reference, a.ReferenceValuation.Status, RWAPremiumReferenceExpired)
			}
			continue
		}
		newest := rows[len(rows)-1].Timestamp
		if a.Reference == nil || a.Reference.Stale != tc.stale || a.Reference.AsOf != WireTime(newest) {
			t.Errorf("%s: %+v / %q, want served, stale=%v, as_of the newest stamp %s", tc.name, a.Reference, a.ReferenceValuation.Status, tc.stale, newest)
		}
	}

	// A valuation-day series publishing the same value on Monday, Tuesday and Wednesday ages from Wednesday: served fresh on
	// Thursday, not stale.
	monday := issuerNAVFriday.AddDate(0, 0, -11)
	var daily []canonical.OracleUpdate
	for d := 0; d < 3; d++ {
		daily = append(daily, issuerNAVRow(t, "spiko", "eurSAFO", "EUR", 100041200, monday.AddDate(0, 0, d)))
	}
	thursday := monday.AddDate(0, 0, 3).Add(12 * time.Hour)
	dsnap := rwaReferenceSnapshotFrom([]canonical.OracleUpdate{daily[2]})
	if err := dsnap.ageIssuerNAV(context.Background(), fakeIssuerNAVSeries{rows: daily}, thursday); err != nil {
		t.Fatal(err)
	}
	dsnap.fxUSD = map[string]rwaFXRate{"EUR": {rate: big.NewRat(11, 10), wire: "1.10", asOf: thursday.Add(-time.Hour)}}
	d := contractMember(issuerNAVEurSAFO, "eurSAFO")
	rwaApplyReference(d, dsnap, nil, listingAnswered(nil), thursday)
	if d.Reference == nil || d.Reference.Stale {
		t.Errorf("repeated valuation-day NAV on Thursday = %+v / %q, want served fresh", d.Reference, d.ReferenceValuation.Status)
	}

	// A series read that fails leaves the snapshot unbuilt rather than aged from the re-stamp.
	snap := rwaReferenceSnapshotFrom([]canonical.OracleUpdate{issuerNAVRow(t, "etherfuse", "EUROB", "EUR", 103380600, issuerNAVNow)})
	if err := snap.ageIssuerNAV(context.Background(), fakeIssuerNAVSeries{err: errors.New("down")}, issuerNAVNow); err == nil {
		t.Error("a failed series read was not reported")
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
