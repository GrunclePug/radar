package probe

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var now = time.Date(2026, 12, 30, 20, 0, 0, 0, time.UTC)

func TestParseClaude(t *testing.T) {
	u, err := parseClaude([]byte(`{"is_error":false,"credential_expires_at":"2027-01-04T08:00:00Z","result":"Intro\n\nCurrent session: 10% used · 20m of 5h · resets 11:20pm (UTC)\nCurrent week (all models): 3% used · day 7 of 7 · resets Jan 2, 10pm (America/New_York)\nCurrent week (Fable): 4% used · resets Dec 31, 1:20am (UTC)\n\nLast 24h"}`), now)
	if err != nil || len(u.Windows) != 3 || u.SignInEnds.Year() != 2027 {
		t.Fatalf("%+v, %v", u, err)
	}
	for i, want := range []struct {
		name   string
		used   float64
		resets string
	}{
		{"5h", 10, "2026-12-30T23:20:00Z"}, {"week", 3, "2027-01-03T03:00:00Z"}, {"week:Fable", 4, "2026-12-31T01:20:00Z"},
	} {
		w := u.Windows[i]
		if w.Name != want.name || w.Used != want.used || w.Resets.UTC().Format(time.RFC3339) != want.resets {
			t.Errorf("got %+v, want %+v", w, want)
		}
	}
	if _, err := parseClaude([]byte(`{"result":"Unknown command"}`), now); err == nil {
		t.Error("an answer without limits passed")
	}
}

func TestParseGemini(t *testing.T) {
	u, err := parseGemini([]byte(`{"command":{"data":{"groups":[{"buckets":[
		{"id":"gemini-weekly","remaining_fraction":0.75,"reset_time":"2026-12-31T00:00:00Z"},{"id":"gemini-5h","remaining_fraction":1}]},
		{"buckets":[{"id":"3p-weekly","remaining_fraction":1}]}]}}}`))
	if err != nil || len(u.Windows) != 2 || u.Windows[0].Used != 25 || u.Windows[1].Used != 0 {
		t.Errorf("%+v, %v", u, err)
	}
}

func TestParseCodex(t *testing.T) {
	u, err := parseCodex([]byte(`{"rateLimits":{"primary":{"usedPercent":37,"windowDurationMins":10080,"resetsAt":1798416249},"secondary":null},
		"rateLimitResetCredits":{"availableCount":1,"credits":[{"id":"a","grantedAt":1798000000,"expiresAt":1799000000,"status":"available"},
		{"id":"b","grantedAt":1798000000,"expiresAt":null,"status":"redeemed"}]}}`))
	if err != nil || len(u.Windows) != 1 || u.Windows[0].Name != "week" || len(u.Credits) != 1 || !u.KnowsCredits {
		t.Errorf("%+v, %v", u, err)
	}
	u, err = parseCodex([]byte(`{"rateLimits":{"primary":{"usedPercent":1,"windowDurationMins":300}},"rateLimitResetCredits":{"availableCount":2,"credits":null}}`))
	if err != nil || u.KnowsCredits || u.Windows[0].Name != "5h" {
		t.Errorf("uncounted credits: %+v, %v", u, err)
	}
}

// stub puts a shell script named name on an otherwise empty PATH.
func stub(t *testing.T, name, script string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
}

func TestCodexProtocol(t *testing.T) {
	stub(t, "codex", `
read a; echo '{"method":"some/notification"}'; echo '{"id":1,"result":{}}'
read b; read c
echo 'not json'
echo '{"id":2,"result":{"rateLimits":{"primary":{"usedPercent":5,"windowDurationMins":10080}}}}'
read forever
`)
	u, err := (CLIs{t.TempDir()}).Usage(context.Background(), "codex", now)
	if err != nil || len(u.Windows) != 1 || u.Windows[0].Used != 5 {
		t.Errorf("%+v, %v", u, err)
	}
}

func TestSignedOut(t *testing.T) {
	for provider, script := range map[string]string{
		"codex":  `[ "$1" = login ] && echo "Not logged in" && exit 1; exit 1`,
		"claude": `[ "$1" = auth ] && echo '{"loggedIn":false}' && exit 1; echo '{"is_error":true,"result":"Not logged in"}'; exit 1`,
		"gemini": `echo "Please sign in to view account usage" >&2; exit 1`,
	} {
		stub(t, map[string]string{"codex": "codex", "claude": "claude", "gemini": "agy"}[provider], script)
		if _, err := (CLIs{t.TempDir()}).Usage(context.Background(), provider, now); !errors.Is(err, ErrSignedOut) {
			t.Errorf("%s: %v", provider, err)
		}
	}
	stub(t, "claude", `[ "$1" = auth ] && echo '{"loggedIn":true}' && exit 0; echo broken; exit 1`)
	if _, err := (CLIs{t.TempDir()}).Usage(context.Background(), "claude", now); err == nil || errors.Is(err, ErrSignedOut) {
		t.Errorf("a broken CLI: %v", err)
	}
}

func TestSettingsStayOutOfTheCLIs(t *testing.T) {
	t.Setenv("RADAR_URGENT_WEBHOOK", "hunter2")
	stub(t, "claude", `echo "1.2.3 $RADAR_URGENT_WEBHOOK" >&2; exit 1`)
	if _, err := (CLIs{filepath.Join(t.TempDir(), "new", "dir")}).Versions(context.Background()); err == nil || strings.Contains(err.Error(), "hunter2") {
		t.Errorf("%v", err)
	}
}
