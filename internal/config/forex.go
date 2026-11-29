package config

import (
	"fmt"
	"time"
)

// Forex primaries.
const (
	ForexPrimaryMassive     = "massive"
	ForexPrimaryFrankfurter = "frankfurter"
)

// ForexConfig selects the forex worker's primary feed and how the fiat read paths treat FX rows.
type ForexConfig struct {
	Primary  string `toml:"primary" doc:"Forex primary: \"massive\" (hourly vendor bars) or \"frankfurter\" (daily central-bank reference rates resolved through fx_source_policy). Under frankfurter the read paths never bind a massive row and daily bindings age out at 124h. Must be identical on every API and aggregator host." default:"massive"`
	SwitchAt string `toml:"switch_at" doc:"RFC 3339 instant before which no daily-primary fixing binds, so rows written at the switch for earlier days never change an earlier bucket. Required when primary is frankfurter; identical on every host." default:""`
}

// SwitchTime parses SwitchAt; zero when unset.
func (c ForexConfig) SwitchTime() (time.Time, error) {
	if c.SwitchAt == "" {
		return time.Time{}, nil
	}
	t, err := time.Parse(time.RFC3339, c.SwitchAt)
	if err != nil {
		return time.Time{}, fmt.Errorf("forex.switch_at: %w", err)
	}
	return t.UTC(), nil
}

func (c ForexConfig) validate() error {
	switch c.Primary {
	case ForexPrimaryMassive, "":
		return nil
	case ForexPrimaryFrankfurter:
		if c.SwitchAt == "" {
			return fmt.Errorf("forex.switch_at is required when forex.primary = %q", c.Primary)
		}
		_, err := c.SwitchTime()
		return err
	}
	return fmt.Errorf("forex.primary = %q: want %q or %q", c.Primary, ForexPrimaryMassive, ForexPrimaryFrankfurter)
}
