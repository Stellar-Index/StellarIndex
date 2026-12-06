package freeze_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/aggregate/freeze"
	"github.com/Stellar-Index/StellarIndex/internal/cachekeys"
)

const testHorizon = 24 * time.Hour

func TestLadderUnreleased(t *testing.T) {
	now := time.Now().UTC()
	grace := freeze.DefaultLadderGrace
	for name, tc := range map[string]struct {
		st      freeze.State
		horizon time.Duration
		want    bool
	}{
		"never fired":                    {freeze.State{}, testHorizon, false},
		"inside its hold":                {freshState(now), 0, true},
		"lapsed an hour, no horizon":     {lapsedBy(freshState(now), time.Hour), 0, false},
		"lapsed an hour, inside horizon": {lapsedBy(freshState(now), time.Hour), testHorizon, true},
		"lapsed past the horizon":        {lapsedBy(freshState(now), testHorizon+time.Minute), testHorizon, false},
		"escalated, lapsed past horizon": {lapsedBy(escalatedState(now), 48*time.Hour), testHorizon, true},
		"retired ladder, lapsed an hour": {freeze.State{HoldUntil: now.Add(-time.Hour), ExtensionsUsed: 2}, testHorizon, false},
	} {
		if got := freeze.LadderUnreleased(tc.st, grace, tc.horizon, now); got != tc.want {
			t.Errorf("%s: LadderUnreleased = %v, want %v", name, got, tc.want)
		}
	}
}

// After a restart with no marker, a window whose durable ladder lapsed but was never released comes back frozen, up to
// the horizon and only when the horizon is set.
func TestWriter_UnreleasedHorizonRehydratesALapsedWindowLadder(t *testing.T) {
	for name, tc := range map[string]struct {
		horizon, lapsed time.Duration
		want            bool
	}{
		"inside the horizon": {testHorizon, time.Hour, true},
		"past the horizon":   {testHorizon, testHorizon + time.Hour, false},
		"no horizon":         {0, time.Hour, false},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			_, rdb := newRedis(t)
			store := newWindowedFakeLadderStore()
			w, err := freeze.NewWriter(rdb, 0,
				freeze.WithLadderStore(store, freeze.DefaultLadderGrace), freeze.WithUnreleasedHorizon(tc.horizon))
			if err != nil {
				t.Fatalf("NewWriter: %v", err)
			}
			asset, quote := nativeUSD(t)
			if err := store.SaveWindowLadder(ctx, asset, quote, shortWindow, lapsedBy(freshState(time.Now().UTC()), tc.lapsed)); err != nil {
				t.Fatalf("seed: %v", err)
			}
			st, _, err := w.LoadStateForWindow(ctx, asset, quote, shortWindow)
			if err != nil {
				t.Fatalf("LoadStateForWindow: %v", err)
			}
			if st.Active() != tc.want {
				t.Errorf("rehydrated = %v, want %v", st.Active(), tc.want)
			}
		})
	}
}

// A sibling that re-marked after the marker was lost wrote only its own ladder: the other window still finds its
// unreleased ladder in the durable record.
func TestWriter_UnreleasedHorizonReadsPastASiblingsMarker(t *testing.T) {
	for _, horizon := range []time.Duration{testHorizon, 0} {
		ctx := context.Background()
		mr, rdb := newRedis(t)
		store := newWindowedFakeLadderStore()
		w, err := freeze.NewWriter(rdb, 0,
			freeze.WithLadderStore(store, freeze.DefaultLadderGrace), freeze.WithUnreleasedHorizon(horizon))
		if err != nil {
			t.Fatalf("NewWriter: %v", err)
		}
		asset, quote := nativeUSD(t)
		now := time.Now().UTC()
		if err := store.SaveWindowLadder(ctx, asset, quote, shortWindow, lapsedBy(freshState(now), time.Hour)); err != nil {
			t.Fatalf("seed 5m: %v", err)
		}
		if err := store.SaveWindowLadder(ctx, asset, quote, longWindow, freshState(now)); err != nil {
			t.Fatalf("seed 1h: %v", err)
		}
		body, err := json.Marshal(freeze.Marker{
			AssetID: asset.String(), QuoteID: quote.String(), Windowed: true,
			Ladders: map[string]freeze.State{longWindow.String(): freshState(now)},
		})
		if err != nil {
			t.Fatalf("marshal marker: %v", err)
		}
		if err := mr.Set(cachekeys.Freeze(asset, quote).String(), string(body)); err != nil {
			t.Fatalf("seed marker: %v", err)
		}

		st, present, err := w.LoadStateForWindow(ctx, asset, quote, shortWindow)
		if err != nil || !present {
			t.Fatalf("horizon %s: LoadStateForWindow = (present=%v, err=%v)", horizon, present, err)
		}
		if st.Active() != (horizon > 0) {
			t.Errorf("horizon %s: 5m window frozen = %v, want %v", horizon, st.Active(), horizon > 0)
		}
	}
}

// The sweep keeps the row a restarted owner would rehydrate from, and closes it once the horizon has passed.
func TestRecovery_UnreleasedHorizonKeepsTheRowARestartRehydratesFrom(t *testing.T) {
	now := time.Now().UTC()
	for name, tc := range map[string]struct {
		horizon, lapsed time.Duration
		wantOpen        bool
	}{
		"inside the horizon": {testHorizon, time.Hour, true},
		"past the horizon":   {testHorizon, testHorizon + time.Hour, false},
		"no horizon":         {0, time.Hour, false},
	} {
		_, rdb := newRedis(t)
		closer := &unheldCloser{open: true, ladder: lapsedBy(freshState(now), tc.lapsed)}
		sweepPairOnce(t, rdb, closer, freeze.RecoveryOptions{Ladder: &ladderStub{}, UnreleasedHorizon: tc.horizon})
		if closer.isOpen() != tc.wantOpen {
			t.Errorf("%s: row open = %v, want %v", name, closer.isOpen(), tc.wantOpen)
		}
	}
}

func TestWriter_MarkerPresentIgnoresTheDurableLadder(t *testing.T) {
	ctx := context.Background()
	mr, rdb := newRedis(t)
	store := newFakeLadderStore()
	w, err := freeze.NewWriter(rdb, 0, freeze.WithLadderStore(store, freeze.DefaultLadderGrace))
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}
	asset, quote := nativeUSD(t)
	if err := store.SaveLadder(ctx, asset, quote, freshState(time.Now().UTC())); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if present, err := w.MarkerPresent(ctx, asset, quote); err != nil || present {
		t.Fatalf("MarkerPresent with a live ladder and no key = (%v, %v), want (false, nil)", present, err)
	}
	if err := mr.Set(cachekeys.Freeze(asset, quote).String(), "{}"); err != nil {
		t.Fatalf("seed marker: %v", err)
	}
	if present, err := w.MarkerPresent(ctx, asset, quote); err != nil || !present {
		t.Fatalf("MarkerPresent with the key set = (%v, %v), want (true, nil)", present, err)
	}
	mr.Close()
	if _, err := w.MarkerPresent(ctx, asset, quote); err == nil {
		t.Fatal("MarkerPresent with Redis down returned no error")
	}
}
