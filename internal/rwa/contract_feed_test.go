package rwa

import (
	"strings"
	"testing"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/canonical"
)

// TestContractInstrumentFeed_BindsTheAddressNotTheSymbol: each oracle-bound contract resolves to its feed on the exact
// address only. A foreign address, a case variant of a bound one, and the feed's own code used as an id resolve to nothing.
func TestContractInstrumentFeed_BindsTheAddressNotTheSymbol(t *testing.T) {
	want := map[string]string{matrixdockXAUM: "XAUm", centrifugeDeJTRSY: "deJTRSY", centrifugeDeJAAA: "deJAAA"}
	for id, feed := range want {
		if got, ok := ContractInstrumentFeed(id); !ok || got.Feed != feed || got.Source != FeedSourceRedStone {
			t.Errorf("%s = %+v/%v, want %s from %s", id, got, ok, feed, FeedSourceRedStone)
		}
		if _, ok := ContractInstrumentFeed(strings.ToLower(id)); ok {
			t.Errorf("a lower-cased %s resolved to a feed", id)
		}
		if _, ok := ContractInstrumentFeed(feed); ok {
			t.Errorf("the feed code %s resolved as a contract", feed)
		}
	}
	for _, id := range []string{"CAAQEAYEAUDAOCAJBIFQYDIOB4IBCEQTCQKRMFYYDENBWHA5DYPSBFLM", spikoEurSAFO, ""} {
		if b, ok := ContractInstrumentFeed(id); ok {
			t.Errorf("%q resolved to %+v; only the three oracle-bound contracts carry a feed", id, b)
		}
	}
}

// TestFeedSource_PinsEveryBoundFeedToOneSource: every feed a classic or contract binding names is read from exactly one
// source, RedStone today (the only publisher of these codes in the source registries except Chainlink's XAUm); an unbound
// code is not pinned.
func TestFeedSource_PinsEveryBoundFeedToOneSource(t *testing.T) {
	feeds := []string{}
	for _, b := range instrumentBindings {
		feeds = append(feeds, b.Feed)
	}
	for _, b := range contractInstruments {
		if b.Feed != "" {
			feeds = append(feeds, b.Feed)
		}
	}
	for _, f := range feeds {
		if src, ok := FeedSource(f); !ok || src != FeedSourceRedStone {
			t.Errorf("feed %s pinned to %q/%v, want %s", f, src, ok, FeedSourceRedStone)
		}
	}
	if _, ok := FeedSource("iBENJI"); ok {
		t.Error("an unbound code is pinned")
	}
	if b, _ := ContractInstrumentFeed(matrixdockXAUM); !b.ListingCorroborated {
		t.Error("XAUm's only check is the listing bound; it must say so")
	}
	if b, _ := ContractInstrumentFeed(centrifugeDeJTRSY); b.ListingCorroborated {
		t.Error("deJTRSY is market-corroborated, not listing-only")
	}
}

// TestContractFeedBindings_AreEvidencedAndAllowListed: a contract feed is an ADR-0028 code (else no stored row can match),
// prices one token rather than an off-chain unit, carries an https evidence URL and a UTC read date, and no contract is
// bound both to a feed and to an issuer NAV series, which would leave the arm order to decide between two primary claims.
func TestContractFeedBindings_AreEvidencedAndAllowListed(t *testing.T) {
	known := map[string]bool{}
	for _, c := range canonical.KnownRWACodes() {
		known[c] = true
	}
	bound := 0
	for _, b := range contractInstruments {
		if b.Feed == "" {
			if b.FeedEvidence != "" || b.FeedVerifiedOn != "" {
				t.Errorf("%s carries feed evidence without a feed", b.ContractID)
			}
			continue
		}
		bound++
		if !known[b.Feed] || OffChainReferenceCode(b.Feed) {
			t.Errorf("%s binds %q, not an allow-listed per-token feed", b.ContractID, b.Feed)
		}
		if !strings.HasPrefix(b.FeedEvidence, "https://") {
			t.Errorf("%s feed evidence %q is not an https URL", b.ContractID, b.FeedEvidence)
		}
		if _, err := time.Parse(time.DateOnly, b.FeedVerifiedOn); err != nil {
			t.Errorf("%s feed read date %q: %v", b.ContractID, b.FeedVerifiedOn, err)
		}
		if _, dual := IssuerNAVFor(b.ContractID, "", ""); dual {
			t.Errorf("%s is bound to both a feed and an issuer NAV series", b.ContractID)
		}
	}
	if bound != 3 {
		t.Errorf("%d oracle-bound contracts, want 3", bound)
	}
}
