package rwa

import (
	"strings"
	"testing"
	"time"
)

// TestIssuerNAV_BindingsAreExactIdentities: every Spiko binding is a curated contract and every Etherfuse binding is the
// Etherfuse issuer's own code; a lookalike contract, code or issuer finds nothing.
func TestIssuerNAV_BindingsAreExactIdentities(t *testing.T) {
	for _, b := range issuerNAVBindings {
		switch b.Source {
		case IssuerNAVSourceSpiko:
			if _, ok := contractInstrumentOf(b.ContractID); !ok {
				t.Errorf("%s: contract %s is not a curated contract instrument", b.Symbol, b.ContractID)
			}
			if b.NAVURL != spikoNAVBase+b.Symbol {
				t.Errorf("%s: NAV URL %q", b.Symbol, b.NAVURL)
			}
		case IssuerNAVSourceEtherfuse:
			if b.Issuer != etherfuseIssuer || b.Code != b.Symbol {
				t.Errorf("%s: bound to %s-%s", b.Symbol, b.Code, b.Issuer)
			}
		default:
			t.Errorf("%s: unknown source %q", b.Symbol, b.Source)
		}
		if b.ReviewBy == "" || b.Evidence == "" || len(b.Currency) != 3 {
			t.Errorf("%s: evidence fields incomplete: %+v", b.Symbol, b)
		}
	}
	if b, ok := IssuerNAVFor(spikoEurSAFO, "", ""); !ok || b.Symbol != "eurSAFO" || b.Currency != "EUR" {
		t.Errorf("eurSAFO contract = %+v, %v", b, ok)
	}
	for _, miss := range [][3]string{
		{"CAAQEAYEAUDAOCAJBIFQYDIOB4IBCEQTCQKRMFYYDENBWHA5DYPSBFLM", "eurSAFO", ""}, // foreign contract named eurSAFO
		{"", "eurSAFO", etherfuseIssuer},                                            // symbol as a classic code
		{"", "EUROB", ondoIssuer},                                                   // right code, wrong issuer
		{"", "eurob", etherfuseIssuer},                                              // case variant
	} {
		if b, ok := IssuerNAVFor(miss[0], miss[1], miss[2]); ok {
			t.Errorf("IssuerNAVFor(%q, %q, %q) = %+v, want no binding", miss[0], miss[1], miss[2], b)
		}
	}
}

func TestIssuerNAV_IndexRefusesDefects(t *testing.T) {
	good := etherfuseNAV("CETES", "MXN")
	for name, bad := range map[string][]IssuerNAVBinding{
		"pair twice":   {good, func() IssuerNAVBinding { b := good; b.Symbol = "CETES2"; return b }()},
		"series twice": {good, func() IssuerNAVBinding { b := good; b.Code = "OTHER"; return b }()},
		"both kinds":   {func() IssuerNAVBinding { b := good; b.ContractID = spikoSAFO; return b }()},
		"bad date":     {func() IssuerNAVBinding { b := good; b.VerifiedOn = "29/11/2026"; return b }()},
	} {
		if _, err := indexIssuerNAV(bad); err == nil {
			t.Errorf("%s: indexed", name)
		}
	}
}

// TestIsIssuerNAVStream: every binding's own row shape is an issuer NAV stream; any other source, symbol, currency or a
// mapped asset id is not.
func TestIsIssuerNAVStream(t *testing.T) {
	for _, b := range issuerNAVBindings {
		if !IsIssuerNAVStream(b.Source, "raw:"+b.Symbol, "fiat:"+b.Currency) {
			t.Errorf("%s/%s in %s is not recognised", b.Source, b.Symbol, b.Currency)
		}
	}
	for _, c := range [][3]string{
		{IssuerNAVSourceEtherfuse, "raw:CETES", "fiat:USD"},
		{IssuerNAVSourceEtherfuse, "raw:NEWBOND", "fiat:MXN"},
		{IssuerNAVSourceEtherfuse, "rwa:CETES", "fiat:MXN"},
		{IssuerNAVSourceEtherfuse, "CETES", "fiat:MXN"},
		{"redstone", "raw:CETES", "fiat:MXN"},
		{IssuerNAVSourceSpiko, "raw:CETES", "fiat:MXN"},
	} {
		if IsIssuerNAVStream(c[0], c[1], c[2]) {
			t.Errorf("%v recognised as an issuer NAV stream", c)
		}
	}
}

func TestIssuerNAV_ReviewDue(t *testing.T) {
	b, _ := IssuerNAVFor("", "EUROB", etherfuseIssuer)
	deadline := reviewDeadline(b.ReviewBy)
	if b.ReviewDue(deadline) || !b.ReviewDue(deadline.Add(time.Second)) || !strings.HasPrefix(b.ReviewBy, "2027-") {
		t.Errorf("ReviewBy %s: due exactly at deadline or not after", b.ReviewBy)
	}
}
