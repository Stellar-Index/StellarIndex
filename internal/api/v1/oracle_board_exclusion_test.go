package v1_test

import (
	"math/big"
	"net/http"
	"strings"
	"testing"
	"time"

	v1 "github.com/Stellar-Index/StellarIndex/internal/api/v1"
	"github.com/Stellar-Index/StellarIndex/internal/canonical"
)

// TestOracleBoard_SourceExclusionWithholdsOurPrice: the board's our_price is /v1/price's answer, so an in-force exclusion
// withholds it there too and every reading's divergence goes null instead of comparing against the excluded value.
func TestOracleBoard_SourceExclusionWithholdsOurPrice(t *testing.T) {
	usd, _ := canonical.NewFiatAsset("USD")
	oracle := &stubOracleReader{updates: []canonical.OracleUpdate{{
		Source: "band", Asset: canonical.NativeAsset(), Quote: usd, Decimals: 9,
		Price: canonical.NewAmount(big.NewInt(250_000_000)), Timestamp: time.Now().UTC(),
	}}}
	for _, tc := range exclCases() {
		srv := v1.New(v1.Options{Prices: &stubPriceReader{}, Oracle: oracle, Triangulated: exclCache{value: "0.2468", direct: true}, Exclusions: tc.gate})
		status, body := exclGet(t, srv, "/v1/oracle/board")
		if status != http.StatusOK {
			t.Fatalf("%s: status %d %s", tc.name, status, body)
		}
		if tc.withheld == "" {
			// The cache layer serves below the closed-bucket contract, flagged stale, so it is shown but not compared.
			if !strings.Contains(body, `"price":"0.2468"`) || !strings.Contains(body, `"reason":"stale"`) {
				t.Errorf("%s: %s, want our (stale) price served", tc.name, body)
			}
			continue
		}
		if strings.Contains(body, "0.2468") || !strings.Contains(body, `"withheld_reason":"`+tc.withheld+`"`) ||
			!strings.Contains(body, `"divergence_bps":null`) {
			t.Errorf("%s: %s, want our price withheld (%s) and no divergence", tc.name, body, tc.withheld)
		}
	}
}
