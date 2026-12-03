package pricingguard

import (
	"context"
	"errors"
	"log/slog"
	"reflect"
	"testing"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/canonical"
	"github.com/Stellar-Index/StellarIndex/internal/storage/timescale"
)

// setStore is a minuteStore with the one-statement form: each key is answered by the same union the single read takes.
type setStore struct {
	*minuteStore
	singles  int
	setReads []int // keys per set call
	setErr   error
	keyErr   map[int]error
}

func (s *setStore) PairMarketSubstance(
	ctx context.Context, bases, quotes []canonical.Asset, window time.Duration,
) (timescale.MarketSubstance, error) {
	s.singles++
	return s.minuteStore.PairMarketSubstance(ctx, bases, quotes, window)
}

func (s *setStore) PairMarketSubstanceSet(
	ctx context.Context, reads []timescale.SubstanceRead, window time.Duration,
) ([]timescale.KeyResult[timescale.MarketSubstance], error) {
	s.setReads = append(s.setReads, len(reads))
	if s.setErr != nil {
		return nil, s.setErr
	}
	out := make([]timescale.KeyResult[timescale.MarketSubstance], len(reads))
	for i, r := range reads {
		if err := s.keyErr[i]; err != nil {
			out[i].Err = err
			continue
		}
		out[i].Value, _ = s.minuteStore.PairMarketSubstance(ctx, r.Bases, r.Quotes, window)
	}
	return out, nil
}

// prefetchFixture is a deep XLM-quoted market split over two XLM spellings, a thin one, a deep USD one and nothing else.
func prefetchFixture(t *testing.T) (rows []minuteRow, pairs []canonical.Pair) {
	t.Helper()
	usdc := mustAsset(t, "USDC-GA5ZSEJYB37JRC5AVCIA5MOP4RHTM335X2KGX3IHOJAPP5RE34K4KZVN")
	toka := mustAsset(t, "TOKA-GCQTGZQQ5G4PTM2GL7CDIFKUBIPEC52BROAQIAPW53XBRJVN6ZJVTG6V")
	tokb := mustAsset(t, "TOKB-GBNZILSTVQZ4R7IKQDGHYGY2QXL5QOFJYQMXPKWRRM5PAV7Y4M67AQUA")
	shrt := mustAsset(t, "SHRT-GCQTGZQQ5G4PTM2GL7CDIFKUBIPEC52BROAQIAPW53XBRJVN6ZJVTG6V")
	native, xlm, usd := mustAsset(t, "native"), mustAsset(t, "crypto:XLM"), mustAsset(t, "fiat:USD")
	start := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	for i := 0; i < 30; i++ {
		minute := start.Add(time.Duration(i) * 20 * time.Minute)
		spelling := "native"
		if i%2 == 1 {
			spelling = "crypto:XLM"
		}
		rows = append(rows,
			minuteRow{usdc.String(), spelling, minute, 500},
			minuteRow{usd.String(), toka.String(), minute, 900}, // stored quote-first
		)
		if i < 3 {
			rows = append(rows, minuteRow{tokb.String(), "native", minute, 5})
		}
	}
	pairs = []canonical.Pair{
		{Base: usdc, Quote: native},
		{Base: usdc, Quote: xlm},
		{Base: toka, Quote: usd},
		{Base: tokb, Quote: native},
		{Base: shrt, Quote: native},
		{Base: shrt, Quote: usd},
		{Base: tokb, Quote: usdc},
	}
	return rows, pairs
}

func fixedClock(g *SubstanceGate, at time.Time) *time.Time {
	now := at
	g.now = func() time.Time { return now }
	return &now
}

// A prefetched verdict is the verdict and evidence Measure alone returns, and Measure then reads nothing.
func TestSubstanceGate_PrefetchEqualsMeasure(t *testing.T) {
	rows, pairs := prefetchFixture(t)
	at := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	plain := NewSubstanceGate(&minuteStore{rows: rows}, SubstanceGateOptions{})
	fixedClock(plain, at)
	store := &setStore{minuteStore: &minuteStore{rows: rows}}
	gate := NewSubstanceGate(store, SubstanceGateOptions{})
	fixedClock(gate, at)

	// Duplicates, a flipped orientation and an out-of-scope pair cost no key.
	ask := append(append([]canonical.Pair{}, pairs...), pairs[0], canonical.Pair{Base: pairs[3].Quote, Quote: pairs[3].Base},
		canonical.Pair{Base: mustAsset(t, "crypto:BTC"), Quote: mustAsset(t, "fiat:USD")})
	gate.Prefetch(context.Background(), ask)
	if !reflect.DeepEqual(store.setReads, []int{len(pairs)}) || store.singles != 0 {
		t.Fatalf("prefetch made set reads %v and %d single reads; want one set read of %d keys", store.setReads, store.singles, len(pairs))
	}
	var allowed, refused int
	for _, p := range pairs {
		want, got := plain.Measure(context.Background(), p.Base, p.Quote), gate.Measure(context.Background(), p.Base, p.Quote)
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s/%s: prefetched verdict %+v, single-read verdict %+v", p.Base, p.Quote, got, want)
		}
		if want.Allowed {
			allowed++
		} else {
			refused++
		}
	}
	if allowed == 0 || refused == 0 {
		t.Fatalf("fixture has %d allowed and %d refused pairs; want both", allowed, refused)
	}
	if store.singles != 0 {
		t.Errorf("%d single reads after the prefetch; want 0", store.singles)
	}
}

// A live verdict is not measured again, and a prefetched one lapses on Measure's own TTL.
func TestSubstanceGate_PrefetchKeepsTheVerdictTTL(t *testing.T) {
	rows, pairs := prefetchFixture(t)
	store := &setStore{minuteStore: &minuteStore{rows: rows}}
	gate := NewSubstanceGate(store, SubstanceGateOptions{})
	now := fixedClock(gate, time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC))

	gate.Measure(context.Background(), pairs[0].Base, pairs[0].Quote)
	gate.Prefetch(context.Background(), pairs[:3])
	if !reflect.DeepEqual(store.setReads, []int{2}) {
		t.Fatalf("set reads %v; want one of the 2 pairs with no live verdict", store.setReads)
	}
	gate.Prefetch(context.Background(), pairs[:3])
	if len(store.setReads) != 1 {
		t.Fatalf("a prefetch of live verdicts read the store: %v", store.setReads)
	}
	*now = now.Add(substanceCacheTTL - time.Second)
	gate.Measure(context.Background(), pairs[1].Base, pairs[1].Quote)
	if store.singles != 1 {
		t.Fatalf("%d single reads inside the TTL; want only the first Measure's", store.singles)
	}
	*now = now.Add(time.Second)
	gate.Measure(context.Background(), pairs[1].Base, pairs[1].Quote)
	if store.singles != 2 {
		t.Errorf("%d single reads at the TTL; want the prefetched verdict expired and measured again", store.singles)
	}
}

// A set read that fails, or rejects one key, caches nothing for those pairs: each is measured by its own read.
func TestSubstanceGate_PrefetchFailureFallsBackToSingleReads(t *testing.T) {
	rows, pairs := prefetchFixture(t)
	at := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	plain := NewSubstanceGate(&minuteStore{rows: rows}, SubstanceGateOptions{})
	fixedClock(plain, at)
	for name, tc := range map[string]struct {
		setErr      error
		keyErr      map[int]error
		wantSingles int
	}{
		"whole read fails": {setErr: errors.New("down"), wantSingles: len(pairs)},
		"one key rejected": {keyErr: map[int]error{2: errors.New("bad key")}, wantSingles: 1},
	} {
		store := &setStore{minuteStore: &minuteStore{rows: rows}, setErr: tc.setErr, keyErr: tc.keyErr}
		gate := NewSubstanceGate(store, SubstanceGateOptions{})
		fixedClock(gate, at)
		gate.Prefetch(context.Background(), pairs)
		for _, p := range pairs {
			want, got := plain.Measure(context.Background(), p.Base, p.Quote), gate.Measure(context.Background(), p.Base, p.Quote)
			if !reflect.DeepEqual(got, want) {
				t.Errorf("%s: %s/%s: verdict %+v, want %+v", name, p.Base, p.Quote, got, want)
			}
		}
		if store.singles != tc.wantSingles {
			t.Errorf("%s: %d single reads; want %d", name, store.singles, tc.wantSingles)
		}
	}
}

// A store without the set form, and a nil gate, prefetch nothing.
func TestSubstanceGate_PrefetchWithoutTheSetFormIsANoOp(t *testing.T) {
	rows, pairs := prefetchFixture(t)
	gate := NewSubstanceGate(&minuteStore{rows: rows}, SubstanceGateOptions{})
	gate.Prefetch(context.Background(), pairs)
	if len(gate.cache) != 0 {
		t.Errorf("%d verdicts cached without a set read", len(gate.cache))
	}
	var none *SubstanceGate
	none.Prefetch(context.Background(), pairs)
}

// A prefetched verdict is logged when a caller first reads it, once, and never for a market no caller was judged on.
func TestSubstanceGate_PrefetchLogsOnFirstUseOnly(t *testing.T) {
	rows, pairs := prefetchFixture(t)
	warns := 0
	gate := NewSubstanceGate(&setStore{minuteStore: &minuteStore{rows: rows}}, SubstanceGateOptions{Logger: slog.New(countingHandler{warns: &warns})})
	fixedClock(gate, time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC))
	gate.Prefetch(context.Background(), pairs)
	if warns != 0 {
		t.Fatalf("prefetch logged %d withholdings before any caller read a verdict", warns)
	}
	thin := pairs[3] // TOKB/native: three minutes of market
	for range 3 {
		if v := gate.Measure(context.Background(), thin.Base, thin.Quote); v.Allowed {
			t.Fatal("fixture: the thin pair cleared")
		}
	}
	if warns != 1 {
		t.Errorf("%d withholding logs for one refused pair read three times; want 1", warns)
	}
}

// A verdict Measure cached while the set statement ran is not replaced by the prefetch's older one.
func TestSubstanceGate_PrefetchKeepsANewerMeasure(t *testing.T) {
	rows, pairs := prefetchFixture(t)
	store := &racingStore{setStore: &setStore{minuteStore: &minuteStore{rows: rows}}}
	gate := NewSubstanceGate(store, SubstanceGateOptions{})
	now := fixedClock(gate, time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC))
	store.during = func() {
		*now = now.Add(time.Second)
		gate.Measure(context.Background(), pairs[0].Base, pairs[0].Quote)
	}
	gate.Prefetch(context.Background(), pairs[:2])
	want := now.Add(substanceCacheTTL)
	if got := gate.cache[pairCacheKey(pairs[0].Base, pairs[0].Quote)].expires; !got.Equal(want) {
		t.Errorf("the pair measured during the prefetch expires %v, want the newer measurement's %v", got, want)
	}
	if got := gate.cache[pairCacheKey(pairs[1].Base, pairs[1].Quote)].expires; !got.Equal(want.Add(-time.Second)) {
		t.Errorf("the other pair expires %v, want the prefetch instant's TTL", got)
	}
}

type racingStore struct {
	*setStore
	during func()
}

func (s *racingStore) PairMarketSubstanceSet(
	ctx context.Context, reads []timescale.SubstanceRead, window time.Duration,
) ([]timescale.KeyResult[timescale.MarketSubstance], error) {
	out, err := s.setStore.PairMarketSubstanceSet(ctx, reads, window)
	s.during()
	return out, err
}
