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

func modelItem(kind Kind, provider, model string) Item {
	it := Item{
		Key: fmt.Sprintf("%s:%s:%s", kind, provider, model), Kind: kind, Provider: provider, Subtype: model,
		Title: "New model: " + ModelName(model),
	}
	if kind == ModelRetirement {
		it.Title = ModelName(model) + " is being retired"
	}
	return it
}

// parseModelEvents reads claude-resets.com's list of releases and retirements.
// Their dates have no time.
func parseModelEvents(b []byte) ([]Item, error) {
	var doc struct {
		Events []struct {
			Provider, Model, Kind, Date, Source, Scope string
		} `json:"events"`
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		return nil, err
	}
	var items []Item
	for _, e := range doc.Events {
		if !slices.Contains([]string{"claude", "codex", "gemini"}, e.Provider) {
			continue
		}
		date, err := time.Parse(time.DateOnly, e.Date)
		if err != nil {
			return nil, err
		}
		var it Item
		switch e.Kind {
		case "release":
			it = modelItem(ModelRelease, e.Provider, e.Model)
		case "retirement":
			it = modelItem(ModelRetirement, e.Provider, e.Model)
		default:
			continue
		}
		it.URL, it.Published = e.Source, date
		if e.Scope != "" {
			it.Body = "Applies to: " + e.Scope
		}
		items = append(items, it)
	}
	return items, nil
}

// parseManifest reads the models T3 Code offers. It only adds releases: a
// model leaving T3 Code's list says nothing about the vendor.
func parseManifest(b []byte) ([]Item, error) {
	var doc struct {
		UpdatedAt     time.Time           `json:"updatedAt"`
		CurrentModels map[string][]string `json:"currentModels"`
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		return nil, err
	}
	if doc.UpdatedAt.IsZero() {
		return nil, errors.New("no updatedAt")
	}
	var items []Item
	for key, provider := range map[string]string{"claudeAgent": "claude", "codex": "codex", "antigravity": "gemini"} {
		if len(doc.CurrentModels[key]) == 0 {
			return nil, fmt.Errorf("no current models for %s", key)
		}
		for _, model := range doc.CurrentModels[key] {
			if variant.MatchString(model) {
				continue
			}
			it := modelItem(ModelRelease, provider, model)
			it.URL = "https://github.com/pingdotgg/t3code/blob/main/apps/server/src/provider/model-manifest.json"
			it.Body = "Now in T3 Code's model list."
			it.Published = doc.UpdatedAt
			items = append(items, it)
		}
	}
	return items, nil
}

// variant matches IDs that repeat a model: per effort level, or as an alias.
var variant = regexp.MustCompile(`-(low|medium|high|latest)$`)

// ModelName turns an ID like claude-example-4-5 into "Claude Example 4.5".
func ModelName(id string) string {
	var out []string
	for part := range strings.SplitSeq(id, "-") {
		if part == "" {
			continue
		}
		switch last := len(out) - 1; {
		case part == "gpt":
			out = append(out, "GPT")
		case last >= 0 && out[last] == "GPT" && part[0] >= '0' && part[0] <= '9':
			out[last] += "-" + part
		case isNumber(part) && last >= 0 && isNumber(out[last]):
			out[last] += "." + part
		default:
			out = append(out, strings.ToUpper(part[:1])+part[1:])
		}
	}
	return strings.Join(out, " ")
}

func isNumber(s string) bool { return s != "" && strings.Trim(s, "0123456789") == "" }

var digits = regexp.MustCompile(`[0-9.]+`)

// Family is a model ID without its version, so successors compare equal.
func Family(id string) string {
	return strings.Join(strings.FieldsFunc(digits.ReplaceAllString(id, ""), func(r rune) bool { return r == '-' }), "-")
}
