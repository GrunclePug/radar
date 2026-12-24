// Package probe asks the signed-in agent CLIs how much of their limits is
// used. The commands are read-only and use no tokens.
package probe

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// ErrSignedOut means the CLI works but has no sign-in.
var ErrSignedOut = errors.New("signed out")

// Window is one usage limit: "5h", "week", or "week:<model>".
type Window struct {
	Name   string
	Used   float64 // percent
	Resets time.Time
}

// Credit is a saved reset on the account.
type Credit struct {
	ID      string
	Granted time.Time
	Expires time.Time // zero: it doesn't expire
}

type Usage struct {
	Windows      []Window
	SignInEnds   time.Time // zero: the CLI doesn't say
	Credits      []Credit
	KnowsCredits bool // Credits is complete
}

// CLIs runs the agent CLIs in Dir, which should be private and hold no
// project, so that they load no project settings.
type CLIs struct{ Dir string }

// Usage asks the CLI of provider.
func (c CLIs) Usage(ctx context.Context, provider string, now time.Time) (Usage, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	switch provider {
	case "claude":
		return c.claude(ctx, now)
	case "codex":
		return c.codex(ctx)
	case "gemini":
		return c.gemini(ctx)
	}
	return Usage{}, fmt.Errorf("no probe for %q", provider)
}

func (c CLIs) command(ctx context.Context, name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, name, args...)
	os.MkdirAll(c.Dir, 0o700) // if this fails, starting the command says so
	cmd.Dir = c.Dir
	// radar's settings include the webhook URLs.
	cmd.Env = slices.DeleteFunc(os.Environ(), func(v string) bool { return strings.HasPrefix(v, "RADAR_") })
	cmd.WaitDelay = 5 * time.Second
	return cmd
}

func (c CLIs) output(ctx context.Context, name string, args ...string) ([]byte, error) {
	out, err := c.command(ctx, name, args...).Output()
	if ee, ok := errors.AsType[*exec.ExitError](err); ok {
		if msg := firstLine(ee.Stderr); msg != "" {
			return out, fmt.Errorf("%s: %w: %s", name, err, msg)
		}
	}
	if err != nil {
		return out, fmt.Errorf("%s: %w", name, err)
	}
	return out, nil
}

func firstLine(b []byte) string {
	line, _, _ := strings.Cut(strings.TrimSpace(string(b)), "\n")
	if len(line) > 200 {
		line = line[:200]
	}
	return line
}

func (c CLIs) claude(ctx context.Context, now time.Time) (Usage, error) {
	out, err := c.output(ctx, "claude", "-p", "/usage", "--output-format", "json", "--no-session-persistence", "--strict-mcp-config")
	if err == nil {
		var u Usage
		if u, err = parseClaude(out, now); err == nil {
			return u, nil
		}
	}
	// Tell a missing sign-in from any other failure.
	status, _ := c.output(ctx, "claude", "auth", "status", "--json")
	var auth struct {
		LoggedIn *bool `json:"loggedIn"`
	}
	if json.Unmarshal(status, &auth) == nil && auth.LoggedIn != nil && !*auth.LoggedIn {
		return Usage{}, fmt.Errorf("claude: %w", ErrSignedOut)
	}
	return Usage{}, err
}

var claudeLine = regexp.MustCompile(`(?m)^Current (session|week \(([^)]+)\)): (\d+(?:\.\d+)?)% used(.*)$`)
var claudeResets = regexp.MustCompile(`resets (.+?) \(([A-Za-z_/+-]+)\)`)

func parseClaude(b []byte, now time.Time) (Usage, error) {
	var doc struct {
		Result  string    `json:"result"`
		SignIn  time.Time `json:"credential_expires_at"`
		IsError bool      `json:"is_error"`
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		return Usage{}, fmt.Errorf("claude: %w", err)
	}
	u := Usage{SignInEnds: doc.SignIn}
	for _, m := range claudeLine.FindAllStringSubmatch(doc.Result, -1) {
		w := Window{Name: "5h"}
		if m[1] != "session" {
			w.Name = "week"
			if m[2] != "all models" {
				w.Name += ":" + m[2]
			}
		}
		w.Used, _ = strconv.ParseFloat(m[3], 64)
		if r := claudeResets.FindStringSubmatch(m[4]); r != nil {
			w.Resets = clockTime(r[1], r[2], now)
		}
		u.Windows = append(u.Windows, w)
	}
	if doc.IsError || len(u.Windows) == 0 {
		return Usage{}, errors.New("claude: /usage printed no limits")
	}
	return u, nil
}

// clockTime reads times like "Jan 2, 1:20am", which leave out the year, as the
// next such moment. It returns zero when it can't.
func clockTime(s, zone string, now time.Time) time.Time {
	loc, err := time.LoadLocation(zone)
	if err != nil {
		return time.Time{}
	}
	now = now.In(loc)
	s = strings.Replace(s, " at ", ", ", 1)
	for _, layout := range []string{"Jan 2, 3:04pm", "Jan 2, 3pm"} {
		if t, err := time.ParseInLocation(layout, s, loc); err == nil {
			t = time.Date(now.Year(), t.Month(), t.Day(), t.Hour(), t.Minute(), 0, 0, loc)
			if t.Before(now.AddDate(0, 0, -7)) {
				t = t.AddDate(1, 0, 0)
			}
			return t
		}
	}
	for _, layout := range []string{"3:04pm", "3pm"} {
		if t, err := time.ParseInLocation(layout, s, loc); err == nil {
			t = time.Date(now.Year(), now.Month(), now.Day(), t.Hour(), t.Minute(), 0, 0, loc)
			if t.Before(now) {
				t = t.AddDate(0, 0, 1)
			}
			return t
		}
	}
	return time.Time{}
}

func (c CLIs) gemini(ctx context.Context) (Usage, error) {
	out, err := c.output(ctx, "agy", "usage", "--json")
	if err != nil {
		if strings.Contains(string(out)+err.Error(), "sign in") {
			return Usage{}, fmt.Errorf("agy: %w", ErrSignedOut)
		}
		return Usage{}, err
	}
	return parseGemini(out)
}

func parseGemini(b []byte) (Usage, error) {
	var doc struct {
		Command struct {
			Data struct {
				Groups []struct {
					Buckets []struct {
						ID        string    `json:"id"`
						Remaining *float64  `json:"remaining_fraction"`
						Resets    time.Time `json:"reset_time"`
					} `json:"buckets"`
				} `json:"groups"`
			} `json:"data"`
		} `json:"command"`
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		return Usage{}, fmt.Errorf("agy: %w", err)
	}
	var u Usage
	for _, g := range doc.Command.Data.Groups {
		for _, b := range g.Buckets {
			name, ok := map[string]string{"gemini-weekly": "week", "gemini-5h": "5h"}[b.ID]
			if ok && b.Remaining != nil {
				u.Windows = append(u.Windows, Window{Name: name, Used: (1 - *b.Remaining) * 100, Resets: b.Resets})
			}
		}
	}
	if len(u.Windows) == 0 {
		return Usage{}, errors.New("agy: usage lists no Gemini limits")
	}
	return u, nil
}

// codex speaks the app server's JSON-RPC over stdio, one message per line.
func (c CLIs) codex(ctx context.Context) (Usage, error) {
	u, err := c.codexRead(ctx)
	if err == nil {
		return u, nil
	}
	status, statusErr := c.command(ctx, "codex", "login", "status").CombinedOutput()
	if statusErr != nil && strings.Contains(string(status), "Not logged in") {
		return Usage{}, fmt.Errorf("codex: %w", ErrSignedOut)
	}
	return Usage{}, err
}

func (c CLIs) codexRead(ctx context.Context) (Usage, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := c.command(ctx, "codex", "app-server")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return Usage{}, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return Usage{}, err
	}
	if err := cmd.Start(); err != nil {
		return Usage{}, fmt.Errorf("codex: %w", err)
	}
	defer func() {
		stdin.Close()
		cancel()
		cmd.Wait() // killed by cancel, so its error says nothing
	}()
	in := bufio.NewScanner(stdout)
	in.Buffer(nil, 4<<20)
	if _, err := codexCall(stdin, in, 1, "initialize", `{"clientInfo":{"name":"radar","title":"radar","version":"1"}}`); err != nil {
		return Usage{}, err
	}
	if _, err := io.WriteString(stdin, `{"jsonrpc":"2.0","method":"initialized"}`+"\n"); err != nil {
		return Usage{}, fmt.Errorf("codex: %w", err)
	}
	answer, err := codexCall(stdin, in, 2, "account/rateLimits/read", "null")
	if err != nil {
		return Usage{}, err
	}
	return parseCodex(answer)
}

func codexCall(stdin io.Writer, in *bufio.Scanner, id int, method, params string) (json.RawMessage, error) {
	if _, err := fmt.Fprintf(stdin, `{"jsonrpc":"2.0","id":%d,"method":%q,"params":%s}`+"\n", id, method, params); err != nil {
		return nil, fmt.Errorf("codex: %w", err)
	}
	for in.Scan() {
		var msg struct {
			ID     *int            `json:"id"`
			Method string          `json:"method"`
			Result json.RawMessage `json:"result"`
			Error  *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal(bytes.TrimSpace(in.Bytes()), &msg) != nil || msg.ID == nil || *msg.ID != id || msg.Method != "" {
			continue // a notification, or a request of its own
		}
		if msg.Error != nil {
			return nil, fmt.Errorf("codex: %s: %s", method, firstLine([]byte(msg.Error.Message)))
		}
		return msg.Result, nil
	}
	if err := in.Err(); err != nil {
		return nil, fmt.Errorf("codex: %w", err)
	}
	return nil, fmt.Errorf("codex: app-server ended before answering %s", method)
}

func parseCodex(b []byte) (Usage, error) {
	type window struct {
		Used    float64 `json:"usedPercent"`
		Minutes int     `json:"windowDurationMins"`
		Resets  int64   `json:"resetsAt"`
	}
	var doc struct {
		Limits struct {
			Primary   *window `json:"primary"`
			Secondary *window `json:"secondary"`
		} `json:"rateLimits"`
		Credits *struct {
			Available int `json:"availableCount"`
			List      []struct {
				ID      string `json:"id"`
				Granted int64  `json:"grantedAt"`
				Expires *int64 `json:"expiresAt"`
				Status  string `json:"status"`
			} `json:"credits"`
		} `json:"rateLimitResetCredits"`
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		return Usage{}, fmt.Errorf("codex: %w", err)
	}
	var u Usage
	for _, w := range []*window{doc.Limits.Primary, doc.Limits.Secondary} {
		if w == nil {
			continue
		}
		name := "5h"
		if w.Minutes >= 7*24*60 {
			name = "week"
		}
		u.Windows = append(u.Windows, Window{Name: name, Used: w.Used, Resets: time.Unix(w.Resets, 0)})
	}
	if len(u.Windows) == 0 {
		return Usage{}, errors.New("codex: no limits in the answer")
	}
	if c := doc.Credits; c != nil {
		for _, credit := range c.List {
			if credit.Status != "available" {
				continue
			}
			got := Credit{ID: credit.ID, Granted: time.Unix(credit.Granted, 0)}
			if credit.Expires != nil {
				got.Expires = time.Unix(*credit.Expires, 0)
			}
			u.Credits = append(u.Credits, got)
		}
		u.KnowsCredits = len(u.Credits) == c.Available
	}
	return u, nil
}

var version = regexp.MustCompile(`\d+\.\d+\.\d+`)

// Versions returns the installed version of each tool, by provider. T3 Code is
// the running server where there is one.
func (c CLIs) Versions(ctx context.Context) (map[string]string, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	out := map[string]string{}
	var errs []error
	for provider, cli := range map[string]string{"claude": "claude", "codex": "codex", "gemini": "agy", "t3code": "t3"} {
		if provider == "t3code" {
			if v := t3Server(); v != "" {
				out[provider] = v
				continue
			}
		}
		if _, err := exec.LookPath(cli); err != nil {
			continue
		}
		b, err := c.output(ctx, cli, "--version")
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if v := version.FindString(string(b)); v != "" {
			out[provider] = v
		} else {
			errs = append(errs, fmt.Errorf("%s --version printed no version", cli))
		}
	}
	if len(out) == 0 && len(errs) == 0 {
		errs = append(errs, errors.New("none of claude, codex, agy and t3 is on PATH"))
	}
	return out, errors.Join(errs...)
}

func t3Server() string {
	home := os.Getenv("T3CODE_HOME")
	if home == "" {
		dir, err := os.UserHomeDir()
		if err != nil {
			return ""
		}
		home = filepath.Join(dir, ".t3")
	}
	b, err := os.ReadFile(filepath.Join(home, "userdata", "server-runtime.json"))
	if err != nil {
		return ""
	}
	var doc struct {
		Version string `json:"serverVersion"`
	}
	if json.Unmarshal(b, &doc) != nil {
		return ""
	}
	return version.FindString(doc.Version)
}
