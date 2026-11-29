package v1

import "testing"

// BarIssuerNAVSourceForTest flips the registry's withhold switch on for one issuer NAV source for the rest of t.
func BarIssuerNAVSourceForTest(t *testing.T, source string) {
	t.Helper()
	prev := rwaIssuerNAVBarred
	rwaIssuerNAVBarred = func(src string) bool { return src == source || prev(src) }
	t.Cleanup(func() { rwaIssuerNAVBarred = prev })
}
