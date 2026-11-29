package completeness

import (
	"sort"

	"github.com/Stellar-Index/StellarIndex/internal/config"
)

// staticAuditedSources are the reconciliation-catalogue entries
// compute-completeness audits under every configuration
// (internal/ops/chops/reconciliation_catalogue.go).
var staticAuditedSources = []string{
	"aquarius", "blend", "blend_backstop", "blend_emitter", "blnt", "cctp", "comet", "defindex",
	"phoenix", "pyth-onchain", "rozo", "sdex", "sorocredit", "soroswap", "soroswap-router", "spectra",
	"sushiswap_v3", "upshift",
}

// AuditedSources returns, sorted, every source compute-completeness publishes a verdict for under cfg, before network scoping; it is the /v1/coverage denominator, so a source with no snapshot row counts as a source without a verdict.
func AuditedSources(cfg config.Config) []string {
	out := append([]string(nil), staticAuditedSources...)
	gated := []struct {
		contract string
		name     string
	}{
		{cfg.Oracle.Reflector.DEXContract, "reflector-dex"},
		{cfg.Oracle.Reflector.CEXContract, "reflector-cex"},
		{cfg.Oracle.Reflector.FXContract, "reflector-fx"},
		{cfg.Oracle.Redstone.AdapterContract, "redstone"},
		{cfg.Oracle.ChainlinkStellar.CacheContract, "chainlink-stellar"},
		{cfg.Oracle.Band.StandardReferenceContract, "band"},
	}
	for _, g := range gated {
		if g.contract != "" {
			out = append(out, g.name)
		}
	}
	if len(cfg.Supply.WatchedSEP41Contracts) > 0 {
		out = append(out, "sep41_transfers", "sep41_supply")
	}
	sort.Strings(out)
	return out
}
