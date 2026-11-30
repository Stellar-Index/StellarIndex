package orchestrator

import (
	"context"
	"math/big"
	"testing"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/cachekeys"
	"github.com/Stellar-Index/StellarIndex/internal/canonical"
	"github.com/Stellar-Index/StellarIndex/internal/config"
	"github.com/Stellar-Index/StellarIndex/internal/storage/timescale"
)

// TestFXSnapRejection_DailyPrimarySourcesStayOut: fx_quotes rows a history backfill labelled frankfurter-historical exist today;
// until the switch a snap from them, alone or joined to a peg, is refused by the source-class rule.
func TestFXSnapRejection_DailyPrimarySourcesStayOut(t *testing.T) {
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	for _, src := range []string{"frankfurter-historical", "frankfurter", "fx-peg", "frankfurter-historical+fx-peg", "massive+fx-peg"} {
		if got := fxSnapRejection(now, now.Add(-time.Hour), src, 76*time.Hour, false); got == "" {
			t.Errorf("fxSnapRejection(%q) admitted the snap before the switch", src)
		}
	}
	if got := fxSnapRejection(now, now.Add(-time.Hour), "massive", 76*time.Hour, false); got != "" {
		t.Errorf("massive snap refused: %s", got)
	}
}

// TestFXSnapRejection_DailyPrimarySourcesAdmitted: once the switch is in force the daily primary's labels are FX sources, alone
// or joined to a peg or an anchor; a label outside the class still is not.
func TestFXSnapRejection_DailyPrimarySourcesAdmitted(t *testing.T) {
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	for _, src := range []string{"frankfurter-historical", "frankfurter", "fx-peg", "frankfurter-historical+fx-peg", "frankfurter+fx-peg", "massive"} {
		if got := fxSnapRejection(now, now.Add(-time.Hour), src, 76*time.Hour, true); got != "" {
			t.Errorf("fxSnapRejection(%q) = %q, want admitted", src, got)
		}
	}
	for _, src := range []string{"binance", "frankfurter+binance", ""} {
		if got := fxSnapRejection(now, now.Add(-time.Hour), src, 76*time.Hour, true); got == "" {
			t.Errorf("fxSnapRejection(%q) admitted a non-FX source", src)
		}
	}
}

// TestFXSnapRejection_EasterGap: over Easter the newest daily fix is Thursday's, 95 h old on Monday afternoon. A daily primary row
// is not stale until 124 h; an hourly row still is at 76 h.
func TestFXSnapRejection_EasterGap(t *testing.T) {
	thu := time.Date(2026, 4, 2, 16, 0, 0, 0, time.UTC)
	mon := time.Date(2026, 4, 6, 15, 0, 0, 0, time.UTC)
	for _, src := range []string{"frankfurter", "frankfurter+fx-peg"} {
		if got := fxSnapRejection(mon, thu, src, 76*time.Hour, true); got == "fx_stale" {
			t.Errorf("%s: Thursday's fix refused as stale on Easter Monday", src)
		}
		if got := fxSnapRejection(thu.Add(125*time.Hour), thu, src, 76*time.Hour, true); got != "fx_stale" {
			t.Errorf("%s at 125 h = %q, want fx_stale", src, got)
		}
	}
	for _, src := range []string{"massive", "ecb", "massive+fx-peg"} {
		if got := fxSnapRejection(mon, thu, src, 76*time.Hour, true); got != "fx_stale" {
			t.Errorf("%s at 95 h = %q, want fx_stale (the 76 h limit is unchanged)", src, got)
		}
	}
}

// policyFXStore answers snaps like fakeFXStore and reports the read policy of a real store configured for the daily primary.
type policyFXStore struct {
	*fakeFXStore
	policy *timescale.Store
}

func (p policyFXStore) FXReadPolicy() timescale.FXReadPolicy { return p.policy.FXReadPolicy() }

// TestTick_DailySnapPricesOnlyFromTheSwitch: the store holds a frankfurter-historical EUR row. With forex.primary = frankfurter
// and switch_at ahead, the XLM/EUR composite is not published from it, as before the daily sources existed; from switch_at it is.
func TestTick_DailySnapPricesOnlyFromTheSwitch(t *testing.T) {
	xlmUSD := mkPair(t, "crypto", "XLM", "fiat", "USD")
	usdEUR := mkPair(t, "fiat", "USD", "fiat", "EUR")
	xlmEUR := mkPair(t, "crypto", "XLM", "fiat", "EUR")
	window := 5 * time.Minute
	switchAt := time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC)

	for _, tc := range []struct {
		name      string
		now       time.Time
		publishes bool
	}{
		{"a minute before switch_at", switchAt.Add(-time.Minute), false},
		{"at switch_at", switchAt, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			policy := &timescale.Store{}
			policy.UseForexPrimary(config.ForexPrimaryFrankfurter, switchAt)
			policy.SetFXClock(func() time.Time { return tc.now })
			cache, mr := newTestRedis(t)
			if err := mr.Set(cachekeys.VWAP(xlmUSD.Base, xlmUSD.Quote, window).String(), "0.080000000000"); err != nil {
				t.Fatal(err)
			}
			o := New(nil, cache, Config{
				Windows:        []time.Duration{window},
				Triangulations: []TriangulationChain{{Target: xlmEUR, Legs: []canonical.Pair{xlmUSD, usdEUR}}},
				FXStore: policyFXStore{
					fakeFXStore: &fakeFXStore{quote: big.NewRat(90, 100), observedAt: tc.now.Add(-time.Hour), source: "frankfurter-historical"},
					policy:      policy,
				},
			})
			o.clock = func() time.Time { return tc.now }
			if err := o.Tick(context.Background()); err != nil {
				t.Fatalf("Tick: %v", err)
			}
			got, err := mr.Get(cachekeys.VWAP(xlmEUR.Base, xlmEUR.Quote, window).String())
			if tc.publishes && (err != nil || got != "0.072000000000") {
				t.Errorf("composite = %q (err %v), want 0.072000000000 from the daily row", got, err)
			}
			if !tc.publishes && err == nil {
				t.Errorf("composite %q published from a daily row before switch_at", got)
			}
		})
	}
}
