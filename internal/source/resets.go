package source

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
)

// maxText keeps a tracker's text to what a ping needs.
const maxText = 600

var shortLink = regexp.MustCompile(`\s*https://t\.co/\w+`)

func cleanPost(s string) string { return Clip(shortLink.ReplaceAllString(s, ""), maxText) }

// resetKey is the same for every tracker: they all use the X status ID, which
// one of them prefixes when it saw the reset before a post about it.
func resetKey(kind Kind, provider, id string) string {
	return string(kind) + ":" + provider + ":" + strings.TrimPrefix(id, "observed-")
}

func resetTitle(provider, resetType, coverage string) string {
	name := ProviderName(provider)
	if coverage != "" {
		name += " " + strings.ToUpper(coverage[:1]) + coverage[1:]
	}
	if resetType == "banked" {
		return "Saved reset for " + name
	}
	return name + " limits reset"
}

// ProviderName is a provider's name for people.
func ProviderName(provider string) string {
	switch provider {
	case "claude":
		return "Claude"
	case "codex":
		return "Codex"
	case "gemini":
		return "Gemini"
	case "t3code":
		return "T3 Code"
	}
	return provider
}

type trackerPost struct {
	ID           string    `json:"id"`
	Kind         string    `json:"kind"` // resetgemini only
	ResetType    string    `json:"reset_type"`
	Scope        string    `json:"scope"`
	AnnouncedAt  time.Time `json:"announced_at"`
	ScheduledFor time.Time `json:"scheduled_for"`
	Text         string    `json:"text"`
	Source       struct {
		URL string `json:"url"`
	} `json:"source"`
}

func (p trackerPost) item(provider string) Item {
	it := Item{
		Key: resetKey(Reset, provider, p.ID), Kind: Reset, Provider: provider,
		Subtype: "regular", Title: resetTitle(provider, p.ResetType, ""),
		URL: p.Source.URL, Body: cleanPost(p.Text), Published: p.AnnouncedAt, Scope: p.Scope,
	}
	if p.ResetType == "banked" {
		it.Subtype = "banked"
	}
	return it
}

// parseCodexStatus reads codex-resets.com: the last reset, and one that was
// announced but hasn't landed. A passed scheduled_for doesn't mean it landed.
func parseCodexStatus(b []byte) ([]Item, error) {
	var doc struct {
		Data *struct {
			Latest    *trackerPost `json:"latest_reset"`
			Scheduled *trackerPost `json:"scheduled_reset"`
		} `json:"data"`
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		return nil, err
	}
	if doc.Data == nil || doc.Data.Latest == nil || doc.Data.Latest.ID == "" || doc.Data.Latest.AnnouncedAt.IsZero() {
		return nil, errors.New("no latest reset")
	}
	items := []Item{doc.Data.Latest.item("codex")}
	if p := doc.Data.Scheduled; p != nil && p.ID != "" {
		it := p.item("codex")
		it.Key, it.Kind, it.Title = resetKey(Promise, "codex", p.ID), Promise, "Codex reset promised"
		it.Deadline = p.ScheduledFor
		items = append(items, it)
	}
	return items, nil
}

// parseClaudeResets reads claude-resets.com, which tracks every provider.
func parseClaudeResets(b []byte) ([]Item, error) {
	type status struct {
		Status string `json:"status"`
	}
	var doc struct {
		Meta      map[string]json.RawMessage `json:"meta"`
		Providers map[string]struct {
			Events []struct {
				ID          string    `json:"id"`
				Date        time.Time `json:"date"`
				Kind        string    `json:"kind"`
				ResetType   string    `json:"resetType"`
				Coverage    string    `json:"resetCoverage"`
				Scope       string    `json:"scope"`
				Note        string    `json:"note"`
				URL         string    `json:"url"`
				Conditions  []string  `json:"conditions"`
				UsableUntil time.Time `json:"usableUntil"`
				Deadlines   []struct {
					Scope       string    `json:"scope"`
					UsableUntil time.Time `json:"usableUntil"`
					Conditions  []string  `json:"conditions"`
				} `json:"bankedDeadlines"`
			} `json:"events"`
		} `json:"providers"`
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		return nil, err
	}
	var items []Item
	for _, provider := range []string{"claude", "codex", "gemini"} {
		events := doc.Providers[provider].Events
		if len(events) == 0 {
			return nil, fmt.Errorf("no %s events", provider)
		}
		for _, e := range events {
			if e.ID == "" || e.Date.IsZero() {
				return nil, fmt.Errorf("a %s event has no ID or date", provider)
			}
			it := Item{
				Provider: provider, Subtype: "regular", URL: e.URL, Body: cleanPost(e.Note),
				Action: strings.Join(e.Conditions, " "), Published: e.Date, Deadline: e.UsableUntil, Scope: e.Scope,
			}
			for _, d := range e.Deadlines {
				it.Offers = append(it.Offers, Offer{Scope: d.Scope, Until: d.UsableUntil, Conditions: d.Conditions})
			}
			switch e.Kind {
			case "reset":
				it.Kind, it.Key = Reset, resetKey(Reset, provider, e.ID)
				if e.ResetType == "banked" {
					it.Subtype = "banked"
				}
				it.Title = resetTitle(provider, e.ResetType, e.Coverage)
			case "policy":
				it.Kind, it.Key = Policy, resetKey(Policy, provider, e.ID)
				it.Title = ProviderName(provider) + " limits changed"
			default:
				continue
			}
			items = append(items, it)
		}
	}
	var stale []string
	for _, key := range []string{"detector", "codexSync", "geminiSync"} {
		var s status
		if err := json.Unmarshal(doc.Meta[key], &s); err != nil || s.Status != "fresh" {
			stale = append(stale, key)
		}
	}
	if len(stale) > 0 {
		return items, fmt.Errorf("%w (%s)", ErrStale, strings.Join(stale, ", "))
	}
	return items, nil
}

// parseGeminiResets reads ResetGemini.com, published under CC BY 4.0.
func parseGeminiResets(b []byte) ([]Item, error) {
	var doc struct {
		Data []trackerPost `json:"data"`
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		return nil, err
	}
	var items []Item
	for _, p := range doc.Data {
		if p.ID == "" || p.AnnouncedAt.IsZero() {
			return nil, errors.New("an entry has no ID or date")
		}
		it := p.item("gemini")
		switch p.Kind {
		case "reset":
		case "policy":
			it.Key, it.Kind = resetKey(Policy, "gemini", p.ID), Policy
			it.Title = "Gemini limits changed"
		default:
			continue
		}
		items = append(items, it)
	}
	return items, nil
}

var planNames = map[string][]string{
	"claude": {"free", "pro", "max", "ultra", "team", "enterprise"},
	"codex":  {"free", "go", "plus", "pro", "business", "team", "enterprise", "edu"},
	"gemini": {"free", "plus", "pro", "ultra", "business", "enterprise"},
}

var word = regexp.MustCompile(`[a-z]+`)

// audience finds a plan name used as one, as in "the ChatGPT Business teams".
// Go is left out: "Go build something" starts too many posts.
var audience = regexp.MustCompile(`\b(Free|Plus|Pro|Max|Ultra|Business|Team|Enterprise|Edu)(?: \w+)? (?:only|teams?|users?|customers?|accounts?|plans?|subscribers?|workspaces?|seats?)\b`)

// ForPlan reports whether a reset or policy covers one of mine. It answers no
// only when the source names other plans and none of mine, because missing a
// reset is worse than one ping too many.
func ForPlan(provider, scope, text string, mine []string) bool {
	if len(mine) == 0 {
		return true
	}
	if scope != "" {
		var named []string
		for _, w := range word.FindAllString(strings.ToLower(scope), -1) {
			if slices.Contains(planNames[provider], w) {
				named = append(named, w)
			}
		}
		return len(named) == 0 || overlaps(named, mine)
	}
	// Naming mine anywhere is enough: "for Plus, Pro, and Business users".
	return !audience.MatchString(text) || overlaps(word.FindAllString(strings.ToLower(text), -1), mine)
}

func overlaps(a, b []string) bool {
	return slices.ContainsFunc(a, func(s string) bool { return slices.Contains(b, s) })
}
