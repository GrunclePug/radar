// Package config reads radar's settings from the environment and its .env file.
package config

import (
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/grunclepug/rig/xdg"
	"github.com/joho/godotenv"
)

// Config is everything radar can be told. Webhook URLs are secrets: never log
// or print them.
type Config struct {
	UrgentWebhook string
	DigestWebhook string
	MentionID     string
	Models        []string            // model IDs in use
	Plans         map[string][]string // provider -> plan names, lower case
	Probes        []string            // agent CLIs to ask for usage
	QuietFrom     Clock
	QuietTo       Clock
	DigestDue     Clock // when a missing digest is reported
	Location      *time.Location
	DB            string
}

// Clock is a time of day in minutes after midnight.
type Clock int

// On returns the clock time on the day of t, in t's location.
func (c Clock) On(t time.Time) time.Time {
	y, m, d := t.Date()
	return time.Date(y, m, d, int(c)/60, int(c)%60, 0, 0, t.Location())
}

func parseClock(s string) (Clock, error) {
	t, err := time.Parse("15:04", strings.TrimSpace(s))
	if err != nil {
		return 0, fmt.Errorf("%q is not a time like 08:00", s)
	}
	return Clock(t.Hour()*60 + t.Minute()), nil
}

// EnvFile returns the default path of the .env file.
func EnvFile() (string, error) {
	dir, err := xdg.ConfigDir("radar")
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, ".env"), nil
}

// Load reads path (a missing file is fine) under the process environment. The
// file is read into a map rather than the environment, so the webhook URLs
// never reach the CLIs radar starts.
func Load(path string) (Config, error) {
	file, err := godotenv.Read(path)
	if pe, ok := errors.AsType[*fs.PathError](err); ok && !errors.Is(err, fs.ErrNotExist) {
		return Config{}, pe
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		// godotenv quotes the offending line, which may hold a webhook URL.
		return Config{}, fmt.Errorf("read %s: not a valid .env file", path)
	}
	return parse(func(key string) string {
		if v, ok := os.LookupEnv(key); ok {
			return v
		}
		return file[key]
	})
}

func parse(get func(string) string) (Config, error) {
	or := func(key, def string) string {
		if v := strings.TrimSpace(get(key)); v != "" {
			return v
		}
		return def
	}
	c := Config{
		UrgentWebhook: or("RADAR_URGENT_WEBHOOK", ""),
		DigestWebhook: or("RADAR_DIGEST_WEBHOOK", ""),
		MentionID:     or("RADAR_MENTION_ID", ""),
		Models:        list(get("RADAR_MODELS")),
		Plans: map[string][]string{
			"claude": list(get("RADAR_CLAUDE_PLANS")),
			"codex":  list(get("RADAR_CODEX_PLANS")),
			"gemini": list(get("RADAR_GEMINI_PLANS")),
		},
		Probes:   list(or("RADAR_PROBES", "claude,codex,gemini")),
		Location: time.Local,
	}
	var errs []error
	for _, p := range c.Probes {
		if !slices.Contains([]string{"claude", "codex", "gemini", "none"}, p) {
			errs = append(errs, fmt.Errorf("RADAR_PROBES: unknown CLI %q", p))
		}
	}
	if c.MentionID != "" && !regexp.MustCompile(`^\d{15,21}$`).MatchString(c.MentionID) {
		errs = append(errs, errors.New("RADAR_MENTION_ID: not a Discord user ID"))
	}
	from, to, ok := strings.Cut(or("RADAR_QUIET_HOURS", "23:00-08:00"), "-")
	if !ok {
		errs = append(errs, errors.New("RADAR_QUIET_HOURS: want a range like 23:00-08:00"))
	} else {
		var err1, err2 error
		c.QuietFrom, err1 = parseClock(from)
		c.QuietTo, err2 = parseClock(to)
		if err := errors.Join(err1, err2); err != nil {
			errs = append(errs, fmt.Errorf("RADAR_QUIET_HOURS: %w", err))
		}
	}
	due, err := parseClock(or("RADAR_DIGEST_DUE", "10:00"))
	if err != nil {
		errs = append(errs, fmt.Errorf("RADAR_DIGEST_DUE: %w", err))
	}
	c.DigestDue = due
	if name := or("RADAR_TIMEZONE", ""); name != "" {
		loc, err := time.LoadLocation(name)
		if err != nil {
			errs = append(errs, fmt.Errorf("RADAR_TIMEZONE: %w", err))
		} else {
			c.Location = loc
		}
	}
	c.DB = or("RADAR_DB", "")
	if c.DB == "" {
		dir, err := xdg.StateDir("radar")
		if err != nil {
			errs = append(errs, err)
		}
		c.DB = filepath.Join(dir, "radar.db")
	}
	return c, errors.Join(errs...)
}

// CheckWebhooks fails unless both webhooks are set to Discord webhook URLs.
// The errors never include the value.
func (c Config) CheckWebhooks() error {
	check := func(key, value string) error {
		if value == "" {
			return fmt.Errorf("%s is not set", key)
		}
		u, err := url.Parse(value)
		if err != nil || u.Scheme != "https" || (u.Host != "discord.com" && u.Host != "discordapp.com") ||
			!strings.HasPrefix(u.Path, "/api/webhooks/") {
			return fmt.Errorf("%s is not a Discord webhook URL", key)
		}
		return nil
	}
	return errors.Join(
		check("RADAR_URGENT_WEBHOOK", c.UrgentWebhook),
		check("RADAR_DIGEST_WEBHOOK", c.DigestWebhook),
	)
}

// Quiet reports whether t falls in quiet hours, and when they end.
func (c Config) Quiet(t time.Time) (until time.Time, quiet bool) {
	t = t.In(c.Location)
	if c.QuietFrom == c.QuietTo {
		return time.Time{}, false
	}
	now := Clock(t.Hour()*60 + t.Minute())
	if c.QuietFrom < c.QuietTo {
		return c.QuietTo.On(t), now >= c.QuietFrom && now < c.QuietTo
	}
	if now >= c.QuietFrom {
		return c.QuietTo.On(t.AddDate(0, 0, 1)), true
	}
	return c.QuietTo.On(t), now < c.QuietTo
}

func list(s string) []string {
	var out []string
	for f := range strings.SplitSeq(s, ",") {
		if f = strings.ToLower(strings.TrimSpace(f)); f != "" {
			out = append(out, f)
		}
	}
	return out
}
