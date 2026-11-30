package config

import (
	"fmt"
	"strings"
	"time"
)

// Forex primaries.
const (
	ForexPrimaryMassive     = "massive"
	ForexPrimaryFrankfurter = "frankfurter"
)

// ForexConfig selects the forex worker's primary feed and how the fiat read paths treat FX rows.
type ForexConfig struct {
	Primary  string `toml:"primary" doc:"Forex primary: \"massive\" (hourly vendor bars) or \"frankfurter\" (daily central-bank reference rates resolved through fx_source_policy). frankfurter takes effect at switch_at; before it every read and the worker run as under massive. From switch_at no read path uses a massive row at any date, so a fiat rate before the switch exists only where fx-history-backfill --source=frankfurter-v2 re-derived it; daily bindings age out at 124h. Must be identical in the API, aggregator and indexer configs on every host. The archival-node role renders frankfurter (stellarindex_forex_primary)." default:"massive"`
	SwitchAt string `toml:"switch_at" doc:"Instant the frankfurter primary takes effect, on every host at once whenever each restarted; no daily-primary fixing binds before it, so rows written at the switch for earlier days never change an earlier bucket. RFC 3339 in UTC with a trailing Z, at 00:00:00Z, in the future when deployed. Required when primary is frankfurter (the binaries and config-check refuse the file without it); identical in the API, aggregator and indexer configs on every host. The archival-node role renders stellarindex_forex_switch_at." default:""`
}

// SwitchTime parses SwitchAt; zero when unset. It must be RFC 3339 with a trailing Z, at a UTC midnight.
func (c ForexConfig) SwitchTime() (time.Time, error) {
	if c.SwitchAt == "" {
		return time.Time{}, nil
	}
	t, err := time.Parse(time.RFC3339, c.SwitchAt)
	switch {
	case err != nil:
		return time.Time{}, fmt.Errorf("forex.switch_at: %w", err)
	case !strings.HasSuffix(c.SwitchAt, "Z"):
		return time.Time{}, fmt.Errorf("forex.switch_at %q: want UTC with a trailing Z", c.SwitchAt)
	case !t.Equal(t.Truncate(24 * time.Hour)):
		return time.Time{}, fmt.Errorf("forex.switch_at %q: want a UTC midnight (00:00:00Z)", c.SwitchAt)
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
