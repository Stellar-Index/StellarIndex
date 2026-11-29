package pyth_onchain

import (
	"strconv"

	"github.com/Stellar-Index/StellarIndex/internal/canonical"
	"github.com/Stellar-Index/StellarIndex/internal/obs"
)

// feedEntry is what one Pyth Lazer feed id prices. Identity comes from Pyth's symbols list, never
// from the consumer's alias names or the price level.
type feedEntry struct {
	Base  canonical.Asset
	Quote canonical.Asset
}

var quoteUSD = mustAsset(canonical.NewFiatAsset("USD"))

// feedRegistry maps Pyth Lazer feed ids to their pair (https://pyth.dourolabs.app/v1/symbols).
var feedRegistry = map[uint32]feedEntry{
	7:  {Base: mustAsset(canonical.NewCryptoAsset("USDC")), Quote: quoteUSD}, // Crypto.USDC/USD
	23: {Base: mustAsset(canonical.NewCryptoAsset("XLM")), Quote: quoteUSD},  // Crypto.XLM/USD
}

// rawQuote stands in for an unregistered feed's quote: about a third of Pyth Lazer feeds are not
// USD-quoted, so assuming USD would be a guess.
var rawQuote = mustAsset(canonical.NewOracleRawAsset("pyth-lazer:unknown-quote"))

// resolveFeed returns the registered pair, else raw:pyth-lazer:<id> against rawQuote, so an
// unregistered feed is recorded and promoted later, never dropped.
func resolveFeed(id uint32) feedEntry {
	if e, ok := feedRegistry[id]; ok {
		return e
	}
	obs.SourceUnknownSymbolsTotal.WithLabelValues(SourceName).Inc()
	return feedEntry{Base: rawFeedAsset(id), Quote: rawQuote}
}

// resolveEMA labels a PythLazerEma member raw:pyth-lazer-ema:<id>: an EMA is not the feed's spot price,
// so it must never share the spot series, and raw keeps it out of VWAP, divergence and MEV.
func resolveEMA(id uint32) feedEntry {
	quote := rawQuote
	if e, ok := feedRegistry[id]; ok {
		quote = e.Quote
	}
	return feedEntry{
		Base:  mustAsset(canonical.NewOracleRawAsset("pyth-lazer-ema:" + strconv.FormatUint(uint64(id), 10))),
		Quote: quote,
	}
}

func rawFeedAsset(id uint32) canonical.Asset {
	return mustAsset(canonical.NewOracleRawAsset("pyth-lazer:" + strconv.FormatUint(uint64(id), 10)))
}

func mustAsset(a canonical.Asset, err error) canonical.Asset {
	if err != nil {
		panic("pyth_onchain: registry asset: " + err.Error())
	}
	return a
}
