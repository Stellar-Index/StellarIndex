package freeze_test

import (
	"context"
	"encoding/json"
	"log/slog"
	"testing"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/aggregate/freeze"
	"github.com/Stellar-Index/StellarIndex/internal/cachekeys"
	"github.com/Stellar-Index/StellarIndex/internal/canonical"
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

// One window's release does not end a sibling whose ladder lapsed but was never released: the pair stays marked and the
// sibling still rehydrates. Without the horizon the lapsed sibling does not count, as before.
func TestWriter_ReleaseKeepsAnUnreleasedLapsedSibling(t *testing.T) {
	for _, horizon := range []time.Duration{testHorizon, 0} {
		ctx := context.Background()
		_, rdb := newRedis(t)
		store := newWindowedFakeLadderStore()
		sink := &recoveringSink{}
		w, err := freeze.NewWriter(rdb, 0, freeze.WithLadderStore(store, freeze.DefaultLadderGrace),
			freeze.WithEventSink(sink), freeze.WithUnreleasedHorizon(horizon))
		if err != nil {
			t.Fatalf("NewWriter: %v", err)
		}
		asset, quote := nativeUSD(t)
		now := time.Now().UTC()
		if err := store.SaveWindowLadder(ctx, asset, quote, longWindow, lapsedBy(freshState(now), time.Hour)); err != nil {
			t.Fatalf("seed 1h: %v", err)
		}
		// The 5m window rehydrated and marked again after the restart; the 1h window has not been evaluated yet.
		if err := w.MarkHoldForWindow(ctx, asset, quote, shortWindow, "", ladderDecision(), freshState(now), time.Hour); err != nil {
			t.Fatalf("MarkHoldForWindow(5m): %v", err)
		}

		kept, err := w.ReleaseWindow(ctx, asset, quote, shortWindow)
		if err != nil {
			t.Fatalf("horizon %s: ReleaseWindow: %v", horizon, err)
		}
		long, _, err := w.LoadStateForWindow(ctx, asset, quote, longWindow)
		if err != nil {
			t.Fatalf("horizon %s: LoadStateForWindow(1h): %v", horizon, err)
		}
		want := horizon > 0
		if kept != want || long.Active() != want {
			t.Errorf("horizon %s: kept=%v, 1h frozen=%v, want both %v", horizon, kept, long.Active(), want)
		}
		if closed := len(sink.fakeRecoverer.calls) > 0; closed == want {
			t.Errorf("horizon %s: row closed = %v, want %v", horizon, closed, !want)
		}
	}
}

func TestWriter_ReleaseRecordRoundTrip(t *testing.T) {
	ctx := context.Background()
	mr, rdb := newRedis(t)
	w, err := freeze.NewWriter(rdb, 0)
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}
	asset, quote := nativeUSD(t)
	if _, recorded, err := w.ReleaseRecordedAt(ctx, asset, quote, shortWindow); err != nil || recorded {
		t.Fatalf("ReleaseRecordedAt before any release = (%v, %v), want (false, nil)", recorded, err)
	}
	before := time.Now().Add(-time.Second)
	if err := w.RecordRelease(ctx, asset, quote, shortWindow); err != nil {
		t.Fatalf("RecordRelease: %v", err)
	}
	at, recorded, err := w.ReleaseRecordedAt(ctx, asset, quote, shortWindow)
	if err != nil || !recorded || !at.After(before) {
		t.Fatalf("ReleaseRecordedAt = (%v, %v, %v), want a fresh record", at, recorded, err)
	}
	if _, recorded, _ := w.ReleaseRecordedAt(ctx, asset, quote, longWindow); recorded {
		t.Error("the 5m release record answered for the 1h window")
	}
	if ttl := mr.TTL(cachekeys.FreezeReleased(asset, quote, shortWindow).String()); ttl <= freeze.DefaultUnreleasedHorizon {
		t.Errorf("release record TTL %s does not outlive the %s horizon", ttl, freeze.DefaultUnreleasedHorizon)
	}
}

// At startup, a non-escalated ladder for a window nobody evaluates is retired; an evaluated one and an escalated one stay.
func TestRetireUnevaluated(t *testing.T) {
	ctx := context.Background()
	store := newWindowedFakeLadderStore()
	asset, quote := nativeUSD(t)
	now := time.Now().UTC()
	day := 24 * time.Hour
	for window, st := range map[time.Duration]freeze.State{
		shortWindow: lapsedBy(freshState(now), time.Hour),
		longWindow:  lapsedBy(freshState(now), time.Hour),
		day:         lapsedBy(escalatedState(now), time.Hour),
	} {
		if err := store.SaveWindowLadder(ctx, asset, quote, window, st); err != nil {
			t.Fatalf("seed %s: %v", window, err)
		}
	}
	lister := &fakeOpenLister{pairs: []freeze.OpenFreezePair{{Asset: asset, Quote: quote}}}
	evaluated := func(_, _ canonical.Asset, window time.Duration) bool { return window == shortWindow }

	retired, err := freeze.RetireUnevaluated(ctx, lister, store, evaluated, slog.Default())
	if err != nil || retired != 1 {
		t.Fatalf("RetireUnevaluated = (%d, %v), want (1, nil)", retired, err)
	}
	ladders, _, _, err := store.LoadWindowLadders(ctx, asset, quote)
	if err != nil {
		t.Fatalf("LoadWindowLadders: %v", err)
	}
	if !ladders[shortWindow].Active() {
		t.Error("the evaluated 5m ladder was retired")
	}
	if ladders[longWindow].Active() {
		t.Error("the unevaluated 1h ladder was kept")
	}
	if !ladders[day].Escalated {
		t.Error("the escalated ladder of an unevaluated window was retired: only an operator ends it")
	}
}
