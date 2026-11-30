//go:build integration

package wiring

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/config"
	"github.com/Stellar-Index/StellarIndex/internal/sources/external/forex"
	"github.com/Stellar-Index/StellarIndex/internal/storage/timescale"
)

// itFeed is an upstream that publishes rates now; it stands in for the network, not for any of the worker's own code.
type itFeed struct {
	name  string
	rates map[string]float64
	bars  []forex.FXBar // daily fixing candidates, offered for their ticker
}

func (f itFeed) Name() string { return f.name }
func (f itFeed) LatestUSDRates(context.Context) (map[string]float64, time.Time, error) {
	return f.rates, time.Now().UTC(), nil
}

// HistoricalUSDRates publishes no dated history, so the only rows behind each held rate are the ones the test names.
func (itFeed) HistoricalUSDRates(context.Context, string) (map[string]float64, time.Time, error) {
	return nil, time.Time{}, errors.New("no history")
}

func (f itFeed) CurrencyNames(context.Context) (map[string]string, error) {
	return map[string]string{"eur": "Euro", "gbp": "British Pound", "jmd": "Jamaican Dollar"}, nil
}

func (f itFeed) FixingCandidates(_ context.Context, ticker string, _ time.Time) (accepted, refused []forex.FXBar, err error) {
	for _, b := range f.bars {
		if b.Ticker == ticker {
			accepted = append(accepted, b)
		}
	}
	return accepted, nil, nil
}

// served is the cache's rate and source per ticker.
func served(c *forex.Cache) map[string]forex.Currency {
	out := map[string]forex.Currency{}
	if s := c.Latest(); s != nil {
		for _, cur := range s.Currencies {
			out[strings.ToUpper(cur.Ticker)] = cur
		}
	}
	return out
}

// TestForexSwitch_InProcessEqualsRestart: the API process switches primary in place at switch_at, with the production reader
// and writer on a real fx_quotes table. After the switch it serves what a process started then would: JMD, which only the old
// feed published and the daily policy withholds, is not carried forward, and no rate the old feed wrote is served.
func TestForexSwitch_InProcessEqualsRestart(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	store := itStore(t, ctx)
	switchAt := time.Now().Add(6 * time.Second)
	store.UseForexPrimary(config.ForexPrimaryFrankfurter, switchAt)
	day := time.Now().UTC().Truncate(24 * time.Hour)
	if err := store.InsertFXQuoteBatch(ctx, []timescale.FXQuote{
		{Bucket: day.AddDate(0, 0, -1), Ticker: "GBP", RateUSD: 0.79, RateUSDText: "0.79", Source: forex.FrankfurterSource},
	}); err != nil {
		t.Fatal(err)
	}

	cache := forex.NewCache()
	rw := &ForexQuoteWriter{Store: store}
	w := forex.NewWorker(forex.NewClient(""), cache, slog.New(slog.NewTextHandler(io.Discard, nil)), time.Hour).
		WithPrimary(itFeed{name: "massive", rates: map[string]float64{"EUR": 0.95, "GBP": 0.8, "JMD": 155}}).
		WithWriter(rw).WithReader(rw).WithFixingWriter(rw)
	// The daily ECB row as the provider writes it before the switch: binding from switch_at less the fixing lag.
	staged := forex.FXBar{
		Ticker: "EUR", Grain: forex.GrainDay, BarStart: day.AddDate(0, 0, -1), BarEnd: day.AddDate(0, 0, -1).Add(16 * time.Hour),
		CloseText: "0.91", Source: forex.FrankfurterSource, BindsAt: switchAt.Add(-forex.FixingBindLag), Provider: "ECB",
	}
	w.SwitchPrimaryAt(itFeed{name: forex.FrankfurterSource, rates: map[string]float64{"EUR": 0.91}, bars: []forex.FXBar{staged}}, switchAt)

	var wg sync.WaitGroup
	wg.Add(1)
	runCtx, stop := context.WithCancel(ctx)
	go func() { defer wg.Done(); _ = w.Run(runCtx) }()
	defer func() { stop(); wg.Wait() }()

	waitFor := func(what string, ok func(map[string]forex.Currency) bool) map[string]forex.Currency {
		t.Helper()
		deadline := time.Now().Add(time.Minute)
		for time.Now().Before(deadline) {
			if got := served(cache); ok(got) {
				return got
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for %s; served %+v", what, served(cache))
		return nil
	}
	before := waitFor("the old feed's first refresh", func(m map[string]forex.Currency) bool { return m["JMD"].Source == "massive" })
	if time.Now().After(switchAt) {
		t.Skip("first refresh ran past switch_at; the pre-switch view was not observed")
	}
	if before["JMD"].RateUSD != 155 || before["EUR"].RateUSD != 0.95 {
		t.Fatalf("before switch_at: %+v, want the old feed's rates", before)
	}
	// Staged before the switch: the bucket ending at switch_at already binds the daily row under the daily policy, and no
	// bucket before it does.
	daily := timescale.FXReadPolicyFor(config.ForexPrimaryFrankfurter)
	var atSwitch map[string]timescale.FXFixingBinding
	for time.Now().Before(switchAt.Add(-500 * time.Millisecond)) {
		time.Sleep(50 * time.Millisecond)
		var err error
		if atSwitch, err = store.FXFixingAtOrBeforeUnder(ctx, daily, []string{"EUR"}, switchAt, 124*time.Hour); err != nil {
			t.Fatal(err)
		}
		if atSwitch["EUR"].Source == forex.FrankfurterSource {
			break
		}
	}
	if b := atSwitch["EUR"]; b.Source != forex.FrankfurterSource || b.RateUSD != "0.91" || b.Provider != "ECB" {
		t.Fatalf("before switch_at, the bucket ending at switch_at binds %+v, want the staged ECB row", b)
	}
	if early, err := store.FXFixingAtOrBeforeUnder(ctx, daily, []string{"EUR"}, switchAt.Add(-time.Minute), 124*time.Hour); err != nil || early["EUR"].Source == forex.FrankfurterSource {
		t.Errorf("a bucket ending before switch_at binds %+v (err %v), want no staged row", early["EUR"], err)
	}
	// Buckets minutes and 3h after the switch bind the staged row; a ticker with no daily row binds nothing (withheld), never the
	// old feed's rate.
	for _, after := range []time.Duration{5 * time.Minute, 3 * time.Hour} {
		got, err := store.FXFixingAtOrBeforeUnder(ctx, daily, []string{"EUR", "JMD"}, switchAt.Add(after), 124*time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		if b := got["EUR"]; b.Source != forex.FrankfurterSource || b.RateUSD != "0.91" {
			t.Errorf("switch+%v: EUR binds %+v, want the staged ECB row", after, b)
		}
		if b, ok := got["JMD"]; ok {
			t.Errorf("switch+%v: JMD binds %+v, want none", after, b)
		}
	}

	after := waitFor("the switched refresh", func(m map[string]forex.Currency) bool { return m["EUR"].Source == forex.FrankfurterSource })
	if c, ok := after["JMD"]; ok {
		t.Errorf("JMD served after the switch as %+v, want withheld (no daily source publishes it)", c)
	}
	if after["EUR"].RateUSD != 0.91 {
		t.Errorf("EUR = %v, want the daily primary's 0.91", after["EUR"].RateUSD)
	}
	if c := after["GBP"]; c.Source == "massive" || c.RateUSD != 0.79 {
		t.Errorf("GBP = %+v, want the daily row held from fx_quotes, not the old feed's 0.8", c)
	}
	for ticker, c := range after {
		if c.Source == "massive" {
			t.Errorf("%s still served from the old feed after the switch: %+v", ticker, c)
		}
	}
}
