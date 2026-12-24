package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func env(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func TestParseDefaults(t *testing.T) {
	t.Setenv("HOME", "/home/user")
	t.Setenv("XDG_STATE_HOME", "")
	c, err := parse(env(nil))
	if err != nil {
		t.Fatal(err)
	}
	if c.DB != "/home/user/.local/state/radar/radar.db" || c.QuietFrom != 23*60 || c.QuietTo != 8*60 || len(c.Probes) != 3 {
		t.Errorf("unexpected defaults: %+v", c)
	}
	if err := c.CheckWebhooks(); err == nil {
		t.Error("missing webhooks passed")
	}
}

func TestParseRejects(t *testing.T) {
	for key, value := range map[string]string{
		"RADAR_MENTION_ID":  "someone",
		"RADAR_QUIET_HOURS": "late",
		"RADAR_DIGEST_DUE":  "25:00",
		"RADAR_TIMEZONE":    "Mars/Olympus",
		"RADAR_PROBES":      "claude,unknown",
	} {
		if _, err := parse(env(map[string]string{key: value})); err == nil || !strings.Contains(err.Error(), key) {
			t.Errorf("%s=%s: got %v", key, value, err)
		}
	}
}

func TestSecretsStayOutOfErrorsAndEnvironment(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".env")
	secret := "https://example.com/api/webhooks/1/hunter2"
	if err := os.WriteFile(path, []byte("RADAR_URGENT_WEBHOOK="+secret+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if c.UrgentWebhook != secret {
		t.Fatal("file was not read")
	}
	if os.Getenv("RADAR_URGENT_WEBHOOK") != "" {
		t.Error("the webhook leaked into the environment, which child processes inherit")
	}
	if err := c.CheckWebhooks(); err == nil || strings.Contains(err.Error(), "hunter2") {
		t.Errorf("want an error without the secret, got %v", err)
	}
	if err := os.WriteFile(path, []byte("RADAR hunter2 = 'x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path); err == nil || strings.Contains(err.Error(), "hunter2") {
		t.Errorf("want an error without the secret, got %v", err)
	}
}

func TestQuiet(t *testing.T) {
	c := Config{QuietFrom: 23 * 60, QuietTo: 8 * 60, Location: time.UTC}
	for _, tc := range []struct {
		at, until string
		quiet     bool
	}{
		{"2026-01-10T22:59:00Z", "", false},
		{"2026-01-10T23:00:00Z", "2026-01-11T08:00:00Z", true},
		{"2026-01-11T07:59:00Z", "2026-01-11T08:00:00Z", true},
		{"2026-01-11T08:00:00Z", "", false},
	} {
		at, _ := time.Parse(time.RFC3339, tc.at)
		until, quiet := c.Quiet(at)
		if quiet != tc.quiet || quiet && until.Format(time.RFC3339) != tc.until {
			t.Errorf("%s: got %v until %v", tc.at, quiet, until)
		}
	}
}
