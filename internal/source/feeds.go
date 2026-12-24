package source

import (
	"bytes"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"html"
	"net/mail"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

type rssItem struct {
	Title       string   `xml:"title"`
	Link        string   `xml:"link"`
	PubDate     string   `xml:"pubDate"`
	Description string   `xml:"description"`
	Encoded     string   `xml:"http://purl.org/rss/1.0/modules/content/ encoded"`
	Categories  []string `xml:"category"`
}

func notCLIRelease(i rssItem) bool { return !strings.HasPrefix(i.Title, "Codex CLI Release") }

func productNews(i rssItem) bool {
	return slices.Contains(i.Categories, "Product") || slices.Contains(i.Categories, "Release")
}

// feed parses a vendor's RSS. Entries keep doesn't want are ignored.
func feed(provider string, keep func(rssItem) bool) func([]byte) ([]Item, error) {
	return func(b []byte) ([]Item, error) {
		var doc struct {
			Items []rssItem `xml:"channel>item"`
		}
		if err := xml.NewDecoder(bytes.NewReader(b)).Decode(&doc); err != nil {
			return nil, err
		}
		var items []Item
		for _, i := range doc.Items {
			if keep != nil && !keep(i) {
				continue
			}
			at, err := mail.ParseDate(i.PubDate)
			if err != nil {
				return nil, fmt.Errorf("%q: %w", i.Title, err)
			}
			body := i.Encoded
			if body == "" {
				body = i.Description
			}
			body = Text(body)
			if body == strings.TrimSpace(i.Title) {
				body = ""
			}
			link := strings.TrimSpace(i.Link)
			items = append(items, Item{
				Key: "news:" + link, Kind: News, Provider: provider,
				Title: strings.TrimSpace(i.Title), URL: link, Body: Clip(body, 2500), Published: at,
			})
		}
		return items, nil
	}
}

var (
	blockTag = regexp.MustCompile(`(?i)</?(p|li|h[1-6]|ul|ol|div|br|summary|details)\b[^>]*>`)
	anyTag   = regexp.MustCompile(`<[^>]*>`)
	gaps     = regexp.MustCompile(`\s*\n\s*`)
)

// Text strips HTML tags.
func Text(s string) string {
	s = anyTag.ReplaceAllString(blockTag.ReplaceAllString(s, "\n"), "")
	return strings.TrimSpace(gaps.ReplaceAllString(html.UnescapeString(s), "\n"))
}

const antigravityURL = "https://antigravity.google/docs/changelog/"

var (
	article  = regexp.MustCompile(`(?s)<article class="[^"]*\brelease-entry\b[^"]*" id="rel-([^"]+)"([^>]*)>(.*?)</article>`)
	relTime  = regexp.MustCompile(`data-release-time="(\d+)"`)
	dayTime  = regexp.MustCompile(`<time[^>]* datetime="(\d{4}-\d{2}-\d{2})"`)
	headline = regexp.MustCompile(`(?s)<h3 class="rn-headline[^"]*">(.*?)</h3>`)
	summary  = regexp.MustCompile(`(?s)<div class="rn-summary[^"]*">(.*?)</div>`)
)

// parseAntigravity reads the changelog page, which has no feed: model launches
// plus releases of the app and the CLI. Extensions and the SDK are ignored.
func parseAntigravity(b []byte) ([]Item, error) {
	var items []Item
	var models, versions int
	for _, m := range article.FindAllSubmatch(b, -1) {
		id, attrs, body := string(m[1]), m[2], m[3]
		var title, text string
		if h := headline.FindSubmatch(body); h != nil {
			title = Text(string(h[1]))
		}
		if s := summary.FindSubmatch(body); s != nil {
			text = Clip(Text(string(s[1])), 2500)
		}
		if model, ok := strings.CutPrefix(id, "models-"); ok {
			day := dayTime.FindSubmatch(body)
			if day == nil {
				return nil, fmt.Errorf("no date for %s", id)
			}
			at, err := time.Parse(time.DateOnly, string(day[1]))
			if err != nil {
				return nil, err
			}
			it := modelItem(ModelRelease, "gemini", model)
			it.URL, it.Body, it.Published = antigravityURL+"#rel-"+id, text, at
			items = append(items, it)
			models++
			continue
		}
		panel, version, _ := strings.Cut(id, "-")
		name, ok := map[string]string{"hub": "Antigravity", "cli": "Antigravity CLI"}[panel]
		if !ok || version == "" || version[0] < '0' || version[0] > '9' {
			continue
		}
		ms := relTime.FindSubmatch(attrs)
		if ms == nil {
			return nil, fmt.Errorf("no time for %s", id)
		}
		n, err := strconv.ParseInt(string(ms[1]), 10, 64)
		if err != nil {
			return nil, err
		}
		if title != "" {
			text = title + "\n" + text
		}
		items = append(items, Item{
			Key: "release:antigravity-" + panel + ":" + version, Kind: Release, Provider: "gemini", Subtype: version,
			Title: name + " " + version, URL: antigravityURL + "#rel-" + id, Body: strings.TrimSpace(text),
			Published: time.UnixMilli(n),
		})
		versions++
	}
	if models == 0 || versions == 0 {
		return nil, fmt.Errorf("found %d models and %d releases, its format may have changed", models, versions)
	}
	return items, nil
}

// releases parses a GitHub releases list. An error object in place of the
// list fails to decode.
func releases(provider, name string) func([]byte) ([]Item, error) {
	return func(b []byte) ([]Item, error) {
		var doc []struct {
			Tag        string    `json:"tag_name"`
			URL        string    `json:"html_url"`
			Body       string    `json:"body"`
			Draft      bool      `json:"draft"`
			Prerelease bool      `json:"prerelease"`
			Published  time.Time `json:"published_at"`
		}
		if err := json.Unmarshal(b, &doc); err != nil {
			return nil, err
		}
		var items []Item
		for _, r := range doc {
			if r.Draft {
				continue
			}
			if r.Tag == "" || r.Published.IsZero() {
				return nil, errors.New("a release has no tag or date")
			}
			version := strings.TrimPrefix(strings.TrimPrefix(r.Tag, "rust-"), "v")
			it := Item{
				Key: "release:" + provider + ":" + version, Kind: Release, Provider: provider, Subtype: version,
				Title: name + " " + version, URL: r.URL, Published: r.Published,
			}
			body, _, _ := strings.Cut(r.Body, "<details>")
			if r.Prerelease {
				it.Key, it.Kind = "pre"+it.Key, Prerelease // it may become a release later
				it.Body = strings.Join(Bullets(body), "\n")
			} else {
				it.Body = Clip(strings.TrimSpace(body), 5000)
			}
			items = append(items, it)
		}
		return items, nil
	}
}

// Bullets returns the "- **Name.** …" lines that T3 Code's nightlies open with.
func Bullets(body string) []string {
	var out []string
	for line := range strings.Lines(body) {
		if line = strings.TrimSpace(line); strings.HasPrefix(line, "- **") {
			out = append(out, line)
		}
	}
	return out
}

func advisories(provider string) func([]byte) ([]Item, error) {
	return func(b []byte) ([]Item, error) {
		var doc []struct {
			ID              string    `json:"ghsa_id"`
			URL             string    `json:"html_url"`
			Summary         string    `json:"summary"`
			Severity        string    `json:"severity"`
			Published       time.Time `json:"published_at"`
			Vulnerabilities []struct {
				Package struct {
					Name string `json:"name"`
				} `json:"package"`
				Range   string `json:"vulnerable_version_range"`
				Patched string `json:"patched_versions"`
			} `json:"vulnerabilities"`
		}
		if err := json.Unmarshal(b, &doc); err != nil {
			return nil, err
		}
		var items []Item
		for _, a := range doc {
			if a.ID == "" || a.Published.IsZero() {
				return nil, errors.New("an advisory has no ID or date")
			}
			it := Item{
				Key: "advisory:" + a.ID, Kind: Advisory, Provider: provider, Subtype: a.Severity,
				Title: "Security: " + strings.TrimSpace(a.Summary), URL: a.URL, Published: a.Published,
			}
			for _, v := range a.Vulnerabilities {
				it.Affected = append(it.Affected, Affected{Package: v.Package.Name, Range: v.Range, Patched: v.Patched})
			}
			items = append(items, it)
		}
		return items, nil
	}
}
