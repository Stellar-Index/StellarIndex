package rwa

import (
	"fmt"
	"sort"
	"strings"
	"time"
)

// Issuer NAV bindings: which issuer-published NAV series values one exact Stellar identity. Keyed
// on the contract address or the (code, issuer) pair, never a symbol, so a token that names itself
// eurSAFO cannot be handed Spiko's NAV. Curated, fail-closed, re-read every
// [ConstantNAVReviewInterval]; the NAV itself is fetched live by the issuer's own keyless API.

// Issuer NAV sources, spelled as the source registry and the pollers spell them.
const (
	IssuerNAVSourceSpiko     = "spiko"
	IssuerNAVSourceEtherfuse = "etherfuse"
)

// IssuerNAVBinding binds one Stellar identity to an issuer's NAV series.
type IssuerNAVBinding struct {
	// ContractID binds a contract-issued token; Code and Issuer a classic one. Exactly one is set.
	ContractID   string
	Code, Issuer string
	// Source is the registered source that fetches the series; Symbol the issuer's own key for it.
	Source, Symbol string
	// Currency is the ISO 4217 code the NAV is published in; a row in another currency is refused.
	Currency string
	// NAVURL is the issuer endpoint the NAV is read from, served beside the figure.
	NAVURL string
	// Evidence is the issuer's own document naming this Stellar identity for Symbol, and
	// VerifiedOn the UTC date (YYYY-MM-DD) it was read there.
	Evidence   string
	VerifiedOn string
	// ReviewBy is VerifiedOn plus [ConstantNAVReviewInterval], derived at indexing.
	ReviewBy string
}

const (
	spikoNAVBase      = "https://public-api.spiko.io/v0/net-asset-values/"
	spikoShareClasses = "https://public-api.spiko.io/v0/share-classes/"
	etherfuseBonds    = "https://api.etherfuse.com/lookup/stablebonds"
	issuerNAVReadOn   = "2026-11-29"
)

// spikoNAV binds a Spiko share class; its /share-classes/ record lists this address under
// network Stellar, matching the address contractInstruments took from Spiko's GitHub.
func spikoNAV(contractID, symbol, currency string) IssuerNAVBinding {
	return IssuerNAVBinding{
		ContractID: contractID, Source: IssuerNAVSourceSpiko, Symbol: symbol, Currency: currency,
		NAVURL: spikoNAVBase + symbol, Evidence: spikoShareClasses, VerifiedOn: issuerNAVReadOn,
	}
}

// etherfuseNAV binds an Etherfuse Stablebond; the bond's `blockchains[]` entry for stellar names
// CODE-issuer as its tokenIdentifier, and the poller re-checks that on every read.
func etherfuseNAV(code, currency string) IssuerNAVBinding {
	return IssuerNAVBinding{
		Code: code, Issuer: etherfuseIssuer, Source: IssuerNAVSourceEtherfuse, Symbol: code, Currency: currency,
		NAVURL: etherfuseBonds, Evidence: etherfuseBonds, VerifiedOn: issuerNAVReadOn,
	}
}

var issuerNAVBindings = []IssuerNAVBinding{
	spikoNAV(spikoEUTBL, "EUTBL", "EUR"),
	spikoNAV(spikoUSTBL, "USTBL", "USD"),
	spikoNAV(spikoUKTBL, "UKTBL", "GBP"),
	spikoNAV(spikoEurUSTBL, "eurUSTBL", "EUR"),
	spikoNAV(spikoEurUKTBL, "eurUKTBL", "EUR"),
	spikoNAV(spikoEurSAFO, "eurSAFO", "EUR"),
	spikoNAV(spikoSAFO, "SAFO", "USD"),
	spikoNAV(spikoGbpSAFO, "gbpSAFO", "GBP"),
	spikoNAV(spikoChfSAFO, "chfSAFO", "CHF"),
	// tokenPriceDecimal is in the bond's own currency (bondCurrency), not dollars.
	etherfuseNAV("CETES", "MXN"),
	etherfuseNAV("USTRY", "USD"),
	etherfuseNAV("EUROB", "EUR"),
	etherfuseNAV("GILTS", "GBP"),
	etherfuseNAV("TESOURO", "BRL"),
	// Matured: bound so the poller's end-of-life rule, not a missing row, decides it.
	etherfuseNAV("KTB", "KRW"),
}

type issuerNAVTable struct {
	byContract map[string]IssuerNAVBinding
	byPair     map[instrumentKey]IssuerNAVBinding
	// bySeries is keyed source + "/" + symbol.
	bySeries map[string]IssuerNAVBinding
}

var issuerNAVIndex = func() issuerNAVTable {
	t, err := indexIssuerNAV(issuerNAVBindings)
	if err != nil {
		panic("rwa: " + err.Error())
	}
	return t
}()

// indexIssuerNAV stamps ReviewBy and refuses an identity or series bound twice, or a binding
// naming both identity kinds or neither.
func indexIssuerNAV(bindings []IssuerNAVBinding) (issuerNAVTable, error) {
	t := issuerNAVTable{
		byContract: map[string]IssuerNAVBinding{}, byPair: map[instrumentKey]IssuerNAVBinding{}, bySeries: map[string]IssuerNAVBinding{},
	}
	for i, b := range bindings {
		reviewBy, err := reviewByDate(b.VerifiedOn, ConstantNAVReviewInterval)
		if err != nil {
			return issuerNAVTable{}, fmt.Errorf("issuer NAV binding %s: %w", b.Symbol, err)
		}
		b.ReviewBy = reviewBy
		bindings[i] = b
		if (b.ContractID == "") == (b.Code == "" || b.Issuer == "") {
			return issuerNAVTable{}, fmt.Errorf("issuer NAV binding %s: set a contract or a (code, issuer), not both", b.Symbol)
		}
		if _, dup := t.bySeries[b.Source+"/"+b.Symbol]; dup {
			return issuerNAVTable{}, fmt.Errorf("issuer NAV binding %s/%s: series bound twice", b.Source, b.Symbol)
		}
		t.bySeries[b.Source+"/"+b.Symbol] = b
		if b.ContractID != "" {
			if _, dup := t.byContract[b.ContractID]; dup {
				return issuerNAVTable{}, fmt.Errorf("issuer NAV binding %s: contract %s bound twice", b.Symbol, b.ContractID)
			}
			t.byContract[b.ContractID] = b
			continue
		}
		key := instrumentKey{code: b.Code, issuer: b.Issuer}
		if _, dup := t.byPair[key]; dup {
			return issuerNAVTable{}, fmt.Errorf("issuer NAV binding %s: pair bound twice", b.Symbol)
		}
		t.byPair[key] = b
	}
	return t, nil
}

// IssuerNAVFor returns the binding for a contract-issued token (contractID set) or a classic
// (code, issuer); exact match only.
func IssuerNAVFor(contractID, code, issuer string) (IssuerNAVBinding, bool) {
	if id := strings.TrimSpace(contractID); id != "" {
		b, ok := issuerNAVIndex.byContract[id]
		return b, ok
	}
	b, ok := issuerNAVIndex.byPair[instrumentKey{code: strings.TrimSpace(code), issuer: strings.TrimSpace(issuer)}]
	return b, ok
}

// IssuerNAVBindings returns one source's bindings sorted by symbol: the set its poller fetches.
func IssuerNAVBindings(source string) []IssuerNAVBinding {
	var out []IssuerNAVBinding
	for _, b := range issuerNAVBindings {
		if b.Source == source {
			out = append(out, b)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Symbol < out[j].Symbol })
	return out
}

// AllIssuerNAVBindings returns a copy of every binding, of every source.
func AllIssuerNAVBindings() []IssuerNAVBinding {
	return append([]IssuerNAVBinding(nil), issuerNAVBindings...)
}

// IsIssuerNAVSource reports whether source publishes issuer NAV series.
func IsIssuerNAVSource(source string) bool {
	return source == IssuerNAVSourceSpiko || source == IssuerNAVSourceEtherfuse
}

// IsIssuerNAVStream reports whether an oracle_updates stream, as wire ids, is a bound issuer NAV series exactly as its
// binding states it: `raw:<symbol>` in `fiat:<currency>` from the binding's source. Such a row stays raw on purpose so
// no price path reads it; it is matched to its Stellar identity here, not by a symbol mapping.
func IsIssuerNAVStream(source, asset, quote string) bool {
	symbol, raw := strings.CutPrefix(asset, "raw:")
	if !raw {
		return false
	}
	b, ok := issuerNAVIndex.bySeries[source+"/"+symbol]
	return ok && quote == "fiat:"+b.Currency
}

// ReviewDue reports whether the binding is strictly past its review deadline at now.
func (b IssuerNAVBinding) ReviewDue(now time.Time) bool {
	return now.After(reviewDeadline(b.ReviewBy))
}
