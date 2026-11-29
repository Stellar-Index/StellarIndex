package pyth_onchain

import (
	"errors"
	"math/big"
	"testing"
)

// Generative run (the seed corpus also runs under plain `go test`):
//
//	go test -run=NONE -fuzz=FuzzDecodePricePushed -fuzztime=60s -parallel=2 ./internal/sources/pyth_onchain/

// FuzzDecodePricePushed checks a member's value round-trips exactly at its exponent, and a zero,
// over-scaled or over-large one is refused rather than written.
func FuzzDecodePricePushed(f *testing.F) {
	f.Add(uint32(23), uint64(12284417), uint32(8), uint64(1795911761), false)
	f.Add(uint32(7), uint64(0), uint32(8), uint64(0), true)
	f.Add(uint32(1), ^uint64(0), uint32(0), ^uint64(0), false)
	f.Add(uint32(1), uint64(1), uint32(39), uint64(1), false)
	f.Fuzz(func(t *testing.T, id uint32, value uint64, exp uint32, ts uint64, flag bool) {
		ev := pushEvent(t, tuple(id, value, exp, ts, flag))
		out, err := NewDecoder().Decode(ev)
		switch {
		case value == 0:
			if !errors.Is(err, ErrNonPositivePrice) {
				t.Fatalf("value 0: err = %v", err)
			}
			return
		case exp > maxExponent:
			if !errors.Is(err, ErrExponentRange) {
				t.Fatalf("exp %d: err = %v", exp, err)
			}
			return
		}
		limit := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(15+exp)), nil)
		if new(big.Int).SetUint64(value).Cmp(limit) > 0 {
			if !errors.Is(err, ErrMalformedPayload) {
				t.Fatalf("value %d at e-%d over the bound: err = %v", value, exp, err)
			}
			return
		}
		if err != nil {
			t.Fatalf("value %d e-%d: %v", value, exp, err)
		}
		u := out[0].(UpdateEvent).Update
		if u.Price.BigInt().Cmp(new(big.Int).SetUint64(value)) != 0 || uint32(u.Decimals) != exp {
			t.Fatalf("price = %s e-%d, want %d e-%d", u.Price, u.Decimals, value, exp)
		}
	})
}
