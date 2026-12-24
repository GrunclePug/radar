// Package source reads the places radar watches and turns what they publish
// into items. Everything it returns is untrusted text.
package source

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
)

type Kind string

const (
	Reset           Kind = "reset"   // a limit reset that landed, or a saved one that was granted
	Promise         Kind = "promise" // a reset announced for later
	Policy          Kind = "policy"  // a change to limits or plans
	ModelRelease    Kind = "model-release"
	ModelRetirement Kind = "model-retirement"
	Release         Kind = "release"
	Prerelease      Kind = "prerelease"
	Advisory        Kind = "advisory"
	News            Kind = "news"
)

// Item is one piece of news. Key identifies the news rather than the page it
// was read from, so two sources reporting the same thing produce the same key.
type Item struct {
	Key       string
	Source    string
	Kind      Kind
	Provider  string // claude, codex, gemini, t3code
	Subtype   string // reset: regular or banked; model: its ID; release: its version
	Title     string
	URL       string
	Body      string
	Action    string // what the source says to do
	Published time.Time
	Deadline  time.Time // offers: last use; promises: when it is expected

	Scope    string     // resets and policies: who it is for, "" when unknown
	Offers   []Offer    // resets whose deadline depends on the plan
	Affected []Affected // advisories
}

// Offer is one plan's terms of a saved reset.
type Offer struct {
	Scope      string
	Until      time.Time
	Conditions []string
}

// Affected is one package an advisory covers.
type Affected struct {
	Package string
	Range   string
	Patched string
}

// Source is one address to read.
type Source struct {
	Name  string
	Label string // for people
	URL   string
	Every time.Duration
	Parse func([]byte) ([]Item, error)
	// MayBeEmpty is set where an empty answer is normal. Elsewhere it means
	// the source changed shape.
	MayBeEmpty bool
}

// ErrStale marks a source that answered but says its own data is old. Its
// items are still returned.
var ErrStale = errors.New("the source says its data is stale")

// Validators make a request conditional.
type Validators struct{ ETag, LastModified string }

type Result struct {
	NotModified bool
	Items       []Item
	Validators  Validators
}

const maxBody = 32 << 20

type Client struct {
	HTTP      *http.Client
	UserAgent string
}

func NewClient(version string) *Client {
	return &Client{HTTP: &http.Client{Timeout: 90 * time.Second}, UserAgent: "radar/" + version}
}

// Fetch reads s, conditionally if v is set. With ErrStale the result is usable.
func (c *Client) Fetch(ctx context.Context, s Source, v Validators) (Result, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.URL, nil)
	if err != nil {
		return Result{}, err
	}
	req.Header.Set("User-Agent", c.UserAgent)
	if v.ETag != "" {
		req.Header.Set("If-None-Match", v.ETag)
	}
	if v.LastModified != "" {
		req.Header.Set("If-Modified-Since", v.LastModified)
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return Result{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotModified {
		return Result{NotModified: true, Validators: v}, nil
	}
	if resp.StatusCode != http.StatusOK {
		return Result{}, fmt.Errorf("HTTP %s", resp.Status)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil {
		return Result{}, fmt.Errorf("read body: %w", err)
	}
	if len(body) > maxBody {
		return Result{}, fmt.Errorf("body is larger than %d MB", maxBody>>20)
	}
	items, err := s.Parse(body)
	if err != nil && !errors.Is(err, ErrStale) {
		return Result{}, fmt.Errorf("parse: %w", err)
	}
	if len(items) == 0 && !s.MayBeEmpty {
		return Result{}, errors.New("parse: no items found, its format may have changed")
	}
	for i := range items {
		items[i].Source = s.Name
		if !vendorLink(items[i].URL) {
			items[i].URL = ""
		}
	}
	return Result{Items: items, Validators: Validators{
		ETag: resp.Header.Get("ETag"), LastModified: resp.Header.Get("Last-Modified"),
	}}, err
}

// vendorHosts are the sites that may be linked to, with their subdomains. The
// trackers are run by volunteers, and a post that mentions someone shouldn't
// send them to just any address one of them lists.
var vendorHosts = []string{
	"x.com", "twitter.com", "github.com", "anthropic.com", "claude.com", "claude.ai",
	"openai.com", "chatgpt.com", "google.com", "google",
}

func vendorLink(s string) bool {
	u, err := url.Parse(s)
	if err != nil || u.Scheme != "https" || u.User != nil || strings.ContainsAny(s, " \t\r\n<>\\") {
		return false
	}
	host := strings.ToLower(u.Host)
	return slices.ContainsFunc(vendorHosts, func(v string) bool { return host == v || strings.HasSuffix(host, "."+v) })
}

// All returns every source radar watches.
func All() []Source {
	const min = time.Minute
	github := func(repo, path string) string { return "https://api.github.com/repos/" + repo + "/" + path }
	return []Source{
		{Name: "codex-resets", Label: "codex-resets.com", Every: 5 * min,
			URL: "https://codex-resets.com/api/v1/status", Parse: parseCodexStatus},
		{Name: "claude-resets", Label: "claude-resets.com", Every: 5 * min,
			URL: "https://claude-resets.com/api/resets", Parse: parseClaudeResets},
		{Name: "resetgemini", Label: "ResetGemini.com (CC BY 4.0)", Every: 5 * min,
			URL: "https://resetgemini.com/data/resets.json", Parse: parseGeminiResets},
		{Name: "model-events", Label: "claude-resets.com model events", Every: 5 * min,
			URL: "https://claude-resets.com/api/model-events", Parse: parseModelEvents},
		{Name: "t3-manifest", Label: "T3 Code's model manifest", Every: 15 * min,
			URL:   "https://raw.githubusercontent.com/pingdotgg/t3code/main/apps/server/src/provider/model-manifest.json",
			Parse: parseManifest},
		{Name: "claude-changelog", Label: "Claude changelog", Every: 15 * min,
			URL: "https://claude.com/changelog/rss.xml", Parse: feed("claude", nil)},
		{Name: "codex-changelog", Label: "Codex changelog", Every: 30 * min,
			URL: "https://learn.chatgpt.com/docs/changelog/rss.xml", Parse: feed("codex", notCLIRelease)},
		{Name: "antigravity", Label: "Antigravity changelog", Every: 30 * min,
			URL: antigravityURL, Parse: parseAntigravity},
		{Name: "gemini-blog", Label: "Gemini blog", Every: 60 * min,
			URL: "https://blog.google/products-and-platforms/products/gemini/rss/", Parse: feed("gemini", nil)},
		{Name: "openai-news", Label: "OpenAI news", Every: 60 * min,
			URL: "https://openai.com/news/rss.xml", Parse: feed("codex", productNews)},
		{Name: "t3code-releases", Label: "T3 Code releases", Every: 60 * min,
			URL: github("pingdotgg/t3code", "releases?per_page=15"), Parse: releases("t3code", "T3 Code")},
		{Name: "claude-code-releases", Label: "Claude Code releases", Every: 60 * min,
			URL: github("anthropics/claude-code", "releases?per_page=10"), Parse: releases("claude", "Claude Code")},
		{Name: "codex-releases", Label: "Codex CLI releases", Every: 60 * min,
			URL: github("openai/codex", "releases?per_page=10"), Parse: releases("codex", "Codex CLI")},
		{Name: "t3code-advisories", Label: "T3 Code security advisories", Every: 30 * min, MayBeEmpty: true,
			URL: github("pingdotgg/t3code", "security-advisories?per_page=30"), Parse: advisories("t3code")},
		{Name: "claude-code-advisories", Label: "Claude Code security advisories", Every: 30 * min,
			URL: github("anthropics/claude-code", "security-advisories?per_page=30"), Parse: advisories("claude")},
		{Name: "codex-advisories", Label: "Codex security advisories", Every: 30 * min,
			URL: github("openai/codex", "security-advisories?per_page=30"), Parse: advisories("codex")},
	}
}

// Clip shortens s to at most n runes, at a word where it can.
func Clip(s string, n int) string {
	s = strings.TrimSpace(s)
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	cut := string(r[:n-1])
	if i := strings.LastIndexAny(cut, " \n"); i > len(cut)*3/4 {
		cut = cut[:i]
	}
	return strings.TrimRight(cut, " \n.,;:") + "…"
}
