package external

import (
	"encoding/json"
	"fmt"
	"strings"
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

// ObserveNAVAge stamps the newest valuation instant per series among rows, the NAV-age metric's only writer.
func ObserveNAVAge(source string, rows []canonical.OracleUpdate) {
	newest := map[string]time.Time{}
	for _, u := range rows {
		if u.Timestamp.After(newest[u.Asset.Code]) {
			newest[u.Asset.Code] = u.Timestamp
		}
	}
	for symbol, ts := range newest {
		obs.IssuerNAVAsOfUnix.WithLabelValues(source, symbol).Set(float64(ts.Unix()))
	}
}
