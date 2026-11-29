package blend_backstop

import (
	"slices"
	"testing"

	"github.com/Stellar-Index/StellarIndex/internal/events"
)

// TestV21Backstop_GateAdmitsItAndRejectsTheTrialBackstop pins the v2.1 backstop into the identity gate and keeps the
// trial stack's backstop (the same WASM, no public source) and any other contract out.
func TestV21Backstop_GateAdmitsItAndRejectsTheTrialBackstop(t *testing.T) {
	const trialBackstop = "CDLMDZH2JXGTHQB5K5TCRO5UGUQBF47ACL2WIUYNM3TCSNUG7YUQZ6F3"
	d := NewDecoder()
	ev := events.Event{Topic: []string{TopicSymbolDeposit}, ContractID: MainnetBackstopV21}
	if Classify(&ev) != EventDeposit {
		t.Fatalf("fixture topic does not classify as deposit")
	}
	if !d.Matches(ev) {
		t.Error("v2.1 backstop deposit rejected")
	}
	for _, id := range []string{trialBackstop, "CAS3FL6TLZKDGGSISDBWGGPXT3NRR4DYTZD7YOD3HMYO6LTJUVGRVEAM"} {
		ev.ContractID = id
		if d.Matches(ev) {
			t.Errorf("foreign contract %s matched", id)
		}
	}
	want := []string{MainnetBackstopV1, MainnetBackstopV2, MainnetBackstopV21}
	slices.Sort(want)
	if got := MainnetBackstops(); !slices.Equal(got, want) {
		t.Errorf("MainnetBackstops() = %v, want %v", got, want)
	}
}
