package external

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"math/big"
	"strings"
	"sync"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/canonical"
	"github.com/Stellar-Index/StellarIndex/internal/obs"
	"github.com/Stellar-Index/StellarIndex/internal/sources/external/scale"
)

// DecimalText is a JSON decimal kept as its text, whether the vendor sent it quoted or bare, so it never passes through a float64.
type DecimalText string

// UnmarshalJSON implements json.Unmarshaler.
func (d *DecimalText) UnmarshalJSON(b []byte) error {
	if string(b) == "null" {
		*d = ""
		return nil
	}
	var n json.Number
	if len(b) > 0 && b[0] == '"' {
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
		n = json.Number(s)
	} else if err := json.Unmarshal(b, &n); err != nil {
		return err
	}
	*d = DecimalText(n)
	return nil
}

// NAVRow is one issuer-published NAV per share, as its decimal text, before it is scaled.
type NAVRow struct {
	Source, Symbol, Currency, Value string
	// AsOf is the NAV's own valuation instant, never the fetch time.
	AsOf time.Time
	// Seed keys the stored row, so a re-read of the same NAV hits the same primary key.
	Seed string
}

// NAVUpdate scales r into the `raw:<symbol>` / fiat:<currency> row an issuer-NAV poller emits. The text is scaled without
// a float; more fractional digits than decimals, or a non-positive value, is refused rather than truncated or stored.
func NAVUpdate(r NAVRow, decimals uint8) (canonical.OracleUpdate, error) {
	if dot := strings.IndexByte(r.Value, '.'); dot >= 0 && len(r.Value)-dot-1 > int(decimals) {
		return canonical.OracleUpdate{}, fmt.Errorf("%s %s: NAV %q has more than %d fractional digits", r.Source, r.Symbol, r.Value, decimals)
	}
	asset, err := canonical.NewOracleRawAsset(r.Symbol)
	if err != nil {
		return canonical.OracleUpdate{}, fmt.Errorf("%s %s: %w", r.Source, r.Symbol, err)
	}
	quote, err := canonical.NewFiatAsset(r.Currency)
	if err != nil {
		return canonical.OracleUpdate{}, fmt.Errorf("%s %s: %w", r.Source, r.Symbol, err)
	}
	price, err := scale.DecimalStringToScaledInt(r.Value, int(decimals))
	if err != nil {
		return canonical.OracleUpdate{}, fmt.Errorf("%s %s: NAV %q: %w", r.Source, r.Symbol, r.Value, err)
	}
	if price.Sign() <= 0 {
		return canonical.OracleUpdate{}, fmt.Errorf("%s %s: NAV %q is not positive", r.Source, r.Symbol, r.Value)
	}
	txHash, err := scale.StrictSyntheticTxHash(r.Seed)
	if err != nil {
		return canonical.OracleUpdate{}, fmt.Errorf("%s %s: %w", r.Source, r.Symbol, err)
	}
	return canonical.OracleUpdate{
		Source:    r.Source,
		TxHash:    txHash,
		Timestamp: r.AsOf.UTC(),
		Asset:     asset,
		Quote:     quote,
		Price:     canonical.NewAmount(price),
		Decimals:  decimals,
	}, nil
}

// Refusal reasons an issuer-NAV poller counts on stellarindex_external_poller_refused_entries_total.
const (
	RefusedNAVStep      = "nav_step"
	RefusedNAVMalformed = "nav_malformed"
)

// NAVStepBound is the widest ratio between consecutive NAVs of one series a poller records: 6/5, a 20% move. The bound
// series are money-market and short sovereign-bond funds whose NAV moves well under 1% a day in its own currency; 20% leaves
// room for a stressed bond fund and still refuses a slipped decimal (10x) or a changed unit.
var NAVStepBound = big.NewRat(6, 5)

// NAVStepGuard remembers the last NAV each series recorded and refuses one more than [NAVStepBound] away from it. A refused
// NAV never becomes the previous one. It is in memory, so after a restart the first NAV has no previous; the API bounds that
// one against the token's listing price.
type NAVStepGuard struct {
	mu   sync.Mutex
	last map[string]*big.Rat
}

// Admit reports whether u may be recorded, counting and logging a refusal.
func (g *NAVStepGuard) Admit(u canonical.OracleUpdate, logger *slog.Logger) bool {
	v := new(big.Rat).SetFrac(u.Price.BigInt(), new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(u.Decimals)), nil))
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.last == nil {
		g.last = map[string]*big.Rat{}
	}
	if prev, seen := g.last[u.Asset.Code]; seen && prev.Sign() > 0 {
		ratio := new(big.Rat).Quo(v, prev)
		if ratio.Cmp(NAVStepBound) > 0 || new(big.Rat).Mul(ratio, NAVStepBound).Cmp(big.NewRat(1, 1)) < 0 {
			obs.ExternalPollerRefusedEntriesTotal.WithLabelValues(u.Source, RefusedNAVStep).Inc()
			logger.Warn("issuer NAV departs from the previous one by more than the step bound; not recorded",
				"source", u.Source, "symbol", u.Asset.Code, "nav", v.FloatString(8), "previous", prev.FloatString(8))
			return false
		}
	}
	g.last[u.Asset.Code] = v
	return true
}

// RefuseMalformedNAV counts and logs one series' unusable NAV; the poller skips it and keeps the others.
func RefuseMalformedNAV(source, symbol string, err error, logger *slog.Logger) {
	obs.ExternalPollerRefusedEntriesTotal.WithLabelValues(source, RefusedNAVMalformed).Inc()
	logger.Warn("issuer NAV unusable; series skipped this poll", "source", source, "symbol", symbol, "err", err)
}

// InitNAVAge sets the NAV-age gauge to zero for every bound series at startup, so a series that published nothing since
// before a restart still reads as old and alerts, rather than having no sample at all.
func InitNAVAge(source string, symbols []string) {
	for _, s := range symbols {
		obs.IssuerNAVAsOfUnix.WithLabelValues(source, s).Set(0)
	}
}

// ObserveNAVAge stamps the newest valuation instant per series among rows; a row dated after now is never fresh.
func ObserveNAVAge(source string, rows []canonical.OracleUpdate, now time.Time) {
	newest := map[string]time.Time{}
	for _, u := range rows {
		if !u.Timestamp.After(now) && u.Timestamp.After(newest[u.Asset.Code]) {
			newest[u.Asset.Code] = u.Timestamp
		}
	}
	for symbol, ts := range newest {
		obs.IssuerNAVAsOfUnix.WithLabelValues(source, symbol).Set(float64(ts.Unix()))
	}
}
