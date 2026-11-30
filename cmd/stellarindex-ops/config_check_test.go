package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const configCheckValid = `
[region]
id = "r2"

[stellar]
network = "pubnet"

[storage]
postgres_dsn = "postgres://stellarindex@127.0.0.1/stellarindex"
s3_access_key_env = "CONFIG_CHECK_TEST_UNSET_ACCESS_KEY"
`

func writeConfigCheckFile(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "stellarindex.toml")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// runConfigCheck goes through the dispatch table and exit-code mapping, as `stellarindex-ops config-check` does.
func runConfigCheck(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	run, ok := subcommands["config-check"]
	if !ok {
		t.Fatal("config-check is not in the subcommands table")
	}
	var stdout, stderr bytes.Buffer
	configCheckOut = &stdout
	t.Cleanup(func() { configCheckOut = os.Stdout })
	code := dispatchExitCode("config-check", run(append([]string{"config-check"}, args...)), &stderr)
	return code, stdout.String(), stderr.String()
}

func TestConfigCheck(t *testing.T) {
	t.Run("unknown key is refused by name, never by value", func(t *testing.T) {
		p := writeConfigCheckFile(t, configCheckValid+`
[api.dashboard]
config_check_key_from_a_newer_release = "SEAL_VALUE_MUST_NOT_PRINT"
`)
		code, stdout, stderr := runConfigCheck(t, "-config", p)
		if code == 0 {
			t.Fatalf("exit 0 for a file the daemons refuse to boot on; stdout=%q", stdout)
		}
		if !strings.Contains(stderr, "api.dashboard.config_check_key_from_a_newer_release") {
			t.Errorf("stderr does not name the unknown key: %q", stderr)
		}
		if strings.Contains(stdout+stderr, "SEAL_VALUE_MUST_NOT_PRINT") {
			t.Errorf("output carries the key's value: %q", stdout+stderr)
		}
	})

	t.Run("valid file exits 0", func(t *testing.T) {
		code, stdout, stderr := runConfigCheck(t, "-config", writeConfigCheckFile(t, configCheckValid))
		if code != 0 {
			t.Fatalf("exit %d for a valid file: %s", code, stderr)
		}
		if !strings.Contains(stdout, "ok") {
			t.Errorf("stdout = %q, want an ok line", stdout)
		}
	})

	t.Run("shipped example config exits 0", func(t *testing.T) {
		code, _, stderr := runConfigCheck(t, "-config", filepath.Join("..", "..", "configs", "example.toml"))
		if code != 0 {
			t.Fatalf("exit %d for configs/example.toml: %s", code, stderr)
		}
	})

	// The role validates in its own environment, where the daemons' secrets are absent: a check that read them
	// would refuse a good file there, or accept a file only because of a value the daemon may not see.
	t.Run("absent or invalid env secrets do not change the verdict", func(t *testing.T) {
		t.Setenv("CONFIG_CHECK_TEST_UNSET_ACCESS_KEY", "")
		t.Setenv("STELLARINDEX_POSTGRES_DSN", "not a dsn")
		code, _, stderr := runConfigCheck(t, "-config", writeConfigCheckFile(t, configCheckValid))
		if code != 0 {
			t.Fatalf("exit %d: the check read the environment: %s", code, stderr)
		}
	})

	t.Run("missing -config is a failure", func(t *testing.T) {
		if code, _, _ := runConfigCheck(t); code == 0 {
			t.Fatal("exit 0 with no -config")
		}
	})

	t.Run("forex switch_at adoption", func(t *testing.T) {
		configCheckNow = func() time.Time { return time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC) }
		t.Cleanup(func() { configCheckNow = time.Now })
		forex := func(primary, at string) string {
			return configCheckValid + "\n[forex]\nprimary = \"" + primary + "\"\nswitch_at = \"" + at + "\"\n"
		}
		past, future := forex("frankfurter", "2026-12-01T00:00:00Z"), forex("frankfurter", "2026-12-07T00:00:00Z")
		absent := filepath.Join(t.TempDir(), "absent.toml")
		for _, tc := range []struct {
			name, next, live string
			ok               bool
		}{
			{"first adoption of a future instant", future, forex("massive", ""), true},
			{"first adoption of a past instant", past, forex("massive", ""), false},
			{"another host's past instant on a host that set a different one", past, forex("frankfurter", "2026-12-07T00:00:00Z"), false},
			{"restart after the instant it adopted in time", past, past, true},
			{"restart with that instant written with milliseconds", forex("frankfurter", "2026-12-01T00:00:00.000Z"), past, true},
			{"a switched host given its own instant written with milliseconds", past, forex("frankfurter", "2026-12-01T00:00:00.000Z"), true},
			{"rollback to the hourly feed", forex("massive", ""), past, true},
			{"a host with no live config yet", past, "", true},
			{"a switched host given a new future instant", future, past, false},
			{"a not-yet-switched host moving its future instant", future, forex("frankfurter", "2026-12-04T00:00:00Z"), true},
		} {
			livePath := absent
			if tc.live != "" {
				livePath = writeConfigCheckFile(t, tc.live)
			}
			code, _, stderr := runConfigCheck(t, "-config", writeConfigCheckFile(t, tc.next), "-live", livePath)
			if (code == 0) != tc.ok {
				t.Errorf("%s: exit %d (%s), want ok=%v", tc.name, code, stderr, tc.ok)
			}
		}
		if code, _, _ := runConfigCheck(t, "-config", writeConfigCheckFile(t, past)); code != 0 {
			t.Error("without -live a past instant is refused; the daemons accept it on restart")
		}
	})

	t.Run("unreadable path is a failure", func(t *testing.T) {
		if code, _, _ := runConfigCheck(t, "-config", filepath.Join(t.TempDir(), "absent.toml")); code == 0 {
			t.Fatal("exit 0 for a file that does not exist")
		}
	})
}
