package explorer

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"testing"
	"time"
)

// TestAccountSponsorships_StaleOnlyPastItsTimers: two healthy cycles behind the tip is current, a stopped derive is not.
func TestAccountSponsorships_StaleOnlyPastItsTimers(t *testing.T) {
	const wm = 200
	for _, tc := range []struct {
		name string
		tip  uint32
		want bool
	}{
		{"at the tip", wm, false},
		{"two timer cycles behind", wm + 290, false},
		{"at the bound", wm + entryHistoryStaleLedgers, false},
		{"past the bound", wm + entryHistoryStaleLedgers + 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newProbeHandler(newSponsorshipsReader(wm), nil)
			h.ParseLimit = func(http.ResponseWriter, *http.Request, int, int) (int, bool) { return 5, true }
			h.LakeWatermark = func(context.Context) (uint32, bool, bool) { return tc.tip, false, true }
			got, served := false, false
			h.WriteJSON = func(w http.ResponseWriter, _ any, stale bool) {
				got, served = stale, true
				w.WriteHeader(http.StatusOK)
			}
			r := httptest.NewRequest(http.MethodGet, "/v1/accounts/x/sponsorships?direction=sponsored", nil)
			r.SetPathValue("g_strkey", validTestAccount)
			h.AccountSponsorships(httptest.NewRecorder(), r)
			if !served || got != tc.want {
				t.Fatalf("served %t flags.stale %t, want %t", served, got, tc.want)
			}
		})
	}
}

// TestEntryHistoryStaleBoundCoversItsTimers: the sponsorship derive trails the index it follows, so their cycles add up.
func TestEntryHistoryStaleBoundCoversItsTimers(t *testing.T) {
	const ledger = 5 * time.Second
	var healthy time.Duration
	for _, timer := range []string{"entry-index", "sponsorship-events"} {
		raw, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "configs", "ansible", "roles", "archival-node", "templates", "systemd", timer+".timer.j2"))
		if err != nil {
			t.Fatal(err)
		}
		for re, unit := range map[string]time.Duration{`(?m)^OnUnitInactiveSec=(\d+)min\s*$`: time.Minute, `(?m)^RandomizedDelaySec=(\d+)\s*$`: time.Second} {
			m := regexp.MustCompile(re).FindSubmatch(raw)
			if m == nil {
				t.Fatalf("%s.timer has no %s line", timer, re)
			}
			n, err := strconv.Atoi(string(m[1]))
			if err != nil {
				t.Fatal(err)
			}
			healthy += time.Duration(n) * unit
		}
	}
	if bound := time.Duration(entryHistoryStaleLedgers) * ledger; bound <= healthy || bound > 2*healthy {
		t.Errorf("bound %v, want past the timers' %v and within twice it", bound, healthy)
	}
}
