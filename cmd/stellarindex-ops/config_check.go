package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/config"
)

// configCheckOut is where config-check reports success; a var so the test can capture it.
var configCheckOut io.Writer = os.Stdout

// configCheck loads a config file with the loader every daemon boots through and exits non-zero where they would refuse
// to start. It is file-only (no environment overrides, no network, no datastore), so the archival-node role can run it
// on a rendered temp file before that file replaces the live one.
func configCheck(args []string) error {
	fs := flag.NewFlagSet("config-check", flag.ContinueOnError)
	path := fs.String("config", "", "Path to the TOML config file to check (required). Read-only: the file is parsed, "+
		"unknown keys and invalid values are refused, and nothing else is read. Environment overrides (secrets) are "+
		"NOT applied, so a check passes without them; it validates structure, not credentials.")
	live := fs.String("live", "", "Path to the live config the checked file would replace (optional; a missing file means "+
		"none). With it, a forex.switch_at that is not in the future is refused unless the live file already carries it.")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *path == "" {
		fs.Usage()
		return errors.New("-config is required")
	}
	cfg, err := config.Load(*path)
	if err != nil {
		return err
	}
	if *live != "" {
		if err := checkForexAdoption(cfg.Forex, *live); err != nil {
			return err
		}
	}
	_, err = fmt.Fprintf(configCheckOut, "config-check: ok %s\n", *path)
	return err
}

// configCheckNow is the clock the forex adoption rule compares switch_at with; a var so the test can pin it.
var configCheckNow = time.Now

// checkForexAdoption applies [config.ForexConfig.CheckAdoption] against the live file at path, read only when the checked
// file selects the daily primary.
func checkForexAdoption(next config.ForexConfig, path string) error {
	if next.Primary != config.ForexPrimaryFrankfurter {
		return nil
	}
	var live *config.ForexConfig
	switch cur, err := config.Load(path); {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return fmt.Errorf("config-check: read the live config %s for the forex switch rule: %w", path, err)
	default:
		live = &cur.Forex
	}
	return next.CheckAdoption(live, configCheckNow())
}
