package config

import "testing"

func TestForexConfig_SwitchAt(t *testing.T) {
	t.Parallel()
	cases := []struct {
		primary, switchAt string
		ok                bool
	}{
		{ForexPrimaryMassive, "", true},
		{ForexPrimaryFrankfurter, "", false},
		{ForexPrimaryFrankfurter, "2026-12-01T00:00:00Z", true},
		{ForexPrimaryFrankfurter, "2026-12-01T00:00:00+00:00", false},
		{ForexPrimaryFrankfurter, "2026-12-01T06:00:00Z", false},
		{ForexPrimaryFrankfurter, "2026-12-01", false},
		{"other", "", false},
	}
	for _, c := range cases {
		err := ForexConfig{Primary: c.primary, SwitchAt: c.switchAt}.validate()
		if (err == nil) != c.ok {
			t.Errorf("primary %q switch_at %q: err = %v, want ok=%v", c.primary, c.switchAt, err, c.ok)
		}
	}
}
