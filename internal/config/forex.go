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
	Primary  string `toml:"primary" doc:"Forex primary: \"massive\" (hourly vendor bars) or \"frankfurter\" (daily central-bank reference rates resolved through fx_source_policy). frankfurter takes effect at switch_at; before it every read and the worker run as under massive. From switch_at no read path uses a massive row at any date, so a fiat rate before the switch exists only where fx-history-backfill --source=frankfurter-v2 re-derived it; daily bindings age out at 124h. Must be identical in the API, aggregator and indexer configs on every host. The archival-node role renders frankfurter only when stellarindex_forex_switch_at is set, else massive; stellarindex_forex_primary overrides it." default:"massive"`
	SwitchAt string `toml:"switch_at" doc:"Instant the frankfurter primary takes effect, on every host at once whenever each restarted; no daily-primary fixing binds before it, so rows written at the switch for earlier days never change an earlier bucket. RFC 3339 in UTC with a trailing Z, at 00:00:00Z. Required when primary is frankfurter (the binaries and config-check refuse the file without it). The binaries accept a past instant, so a restart after the switch is unchanged; config-check -live refuses a past instant the live file does not already carry, and any other instant on a host already switched, so a host that missed the instant cannot switch late: the fleet rolls back to massive everywhere, then sets one new future instant; identical in the API, aggregator and indexer configs on every host. The archival-node role renders stellarindex_forex_switch_at." default:""`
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

// CheckAdoption refuses a frankfurter switch_at that is not after now unless live, the config this one replaces, already
// carries the same primary and switch_at. A serving host that adopts a past instant late would re-bind buckets it already
// served under the old feed and would have served differently from the hosts that switched on time; a host restarting with
// the instant it adopted in time is unchanged. A host already switched (live is frankfurter at a past instant) refuses any
// other switch_at: a later one would put it back on the hourly rule until then and withhold its closed fiat crosses since
// the first switch. Only massive (the rollback) leaves it, and a fleet with a host that missed the instant converges by
// rolling back everywhere, then setting one new future instant. live is nil on a host with no config yet: it has served
// nothing, and from its first boot answers as every switched host does.
func (c ForexConfig) CheckAdoption(live *ForexConfig, now time.Time) error {
	if c.Primary != ForexPrimaryFrankfurter || live == nil || (live.Primary == c.Primary && c.sameSwitchAt(*live)) {
		return nil
	}
	if live.Primary == ForexPrimaryFrankfurter {
		if was, err := live.SwitchTime(); err == nil && !was.IsZero() && !was.After(now) {
			return fmt.Errorf("forex.switch_at: this host switched at %s; a different instant (%s) is refused: "+
				"roll back to %q on every host, then set one new future instant", live.SwitchAt, c.SwitchAt, ForexPrimaryMassive)
		}
	}
	t, err := c.SwitchTime()
	if err != nil {
		return err
	}
	if !t.After(now) {
		return fmt.Errorf("forex.switch_at %s is not in the future and the live config does not already carry it: "+
			"set one future instant on every host (a fleet where some host already switched: roll back to %q everywhere first)",
			c.SwitchAt, ForexPrimaryMassive)
	}
	return nil
}

// sameSwitchAt reports whether both switch_at values name one instant, however each is written.
func (c ForexConfig) sameSwitchAt(o ForexConfig) bool {
	if c.SwitchAt == o.SwitchAt {
		return true
	}
	a, errA := c.SwitchTime()
	b, errB := o.SwitchTime()
	return errA == nil && errB == nil && a.Equal(b)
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
