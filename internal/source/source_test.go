package source

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestCodexStatus(t *testing.T) {
	items, err := parseCodexStatus([]byte(`{"data":{
		"latest_reset":{"id":"11","reset_type":"banked","announced_at":"2026-03-01T10:00:00.000Z","text":"Done https://t.co/abc","source":{"url":"https://x.com/a/status/11"}},
		"scheduled_reset":{"id":"12","reset_type":"regular","announced_at":"2026-03-02T10:00:00.000Z","scheduled_for":null,"text":"Tomorrow","source":{"url":"https://x.com/a/status/12"}},
		"active_watch":null}}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 2 || items[0].Key != "reset:codex:11" || items[0].Subtype != "banked" || items[0].Body != "Done" {
		t.Errorf("reset: %+v", items)
	}
	if p := items[1]; p.Key != "promise:codex:12" || p.Kind != Promise || !p.Deadline.IsZero() {
		t.Errorf("promise: %+v", p)
	}
	for _, bad := range []string{`{}`, `{"data":{"latest_reset":null}}`, `<html>`} {
		if _, err := parseCodexStatus([]byte(bad)); err == nil {
			t.Errorf("%s: no error", bad)
		}
	}
}

const claudeResets = `{"meta":{"detector":{"status":"fresh"},"codexSync":{"status":"STATUS"},"geminiSync":{"status":"fresh"}},
	"providers":{
	"claude":{"events":[
		{"id":"21","date":"2026-03-01T10:00:00Z","kind":"reset","resetType":"banked","resetCoverage":"fable","scope":"Eligible plans","note":"n","url":"u",
		 "bankedDeadlines":[{"scope":"Pro","usableUntil":"2026-03-05T00:00:00Z"},{"scope":"Max","usableUntil":"2026-06-05T00:00:00Z","conditions":["One."]}]},
		{"id":"22","date":"2026-03-02T10:00:00Z","kind":"policy","note":"Raised","url":"u"}]},
	"codex":{"events":[{"id":"observed-11","date":"2026-03-01T10:00:00Z","kind":"reset","resetType":"regular","note":"n","url":"u"}]},
	"gemini":{"events":[{"id":"31","date":"2026-03-01T10:00:00Z","kind":"reset","url":"u"}]},
	"grok":{"events":[{"id":"41","date":"2026-03-01T10:00:00Z","kind":"reset","url":"u"}]}}}`

func TestClaudeResets(t *testing.T) {
	items, err := parseClaudeResets([]byte(strings.Replace(claudeResets, "STATUS", "fresh", 1)))
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 4 {
		t.Fatalf("want 4 items without other providers, got %d", len(items))
	}
	if it := items[0]; it.Title != "Saved reset for Claude Fable" || len(it.Offers) != 2 || it.Offers[1].Until.Month() != time.June {
		t.Errorf("banked: %+v", it)
	}
	if items[1].Key != "policy:claude:22" || items[2].Key != "reset:codex:11" {
		t.Errorf("keys: %s, %s", items[1].Key, items[2].Key)
	}
	items, err = parseClaudeResets([]byte(strings.Replace(claudeResets, "STATUS", "stale", 1)))
	if !errors.Is(err, ErrStale) || len(items) != 4 || !strings.Contains(err.Error(), "codexSync") {
		t.Errorf("stale: %d items, %v", len(items), err)
	}
	if _, err := parseClaudeResets([]byte(`{"providers":{"claude":{"events":[]}}}`)); err == nil || errors.Is(err, ErrStale) {
		t.Errorf("empty: %v", err)
	}
}

func TestForPlan(t *testing.T) {
	for _, tc := range []struct {
		provider, scope, text string
		mine                  []string
		want                  bool
	}{
		{"claude", "Pro, Max, Ultra + Team", "", []string{"max"}, true},
		{"claude", "Max, Ultra + premium seats on Team", "", []string{"max"}, true},
		{"claude", "Pro + standard Team seats", "", []string{"max"}, false},
		{"claude", "all", "", []string{"max"}, true},
		{"claude", "affected users", "", []string{"max"}, true},
		{"claude", "Pro", "", nil, true},
		{"codex", "", "To all the ChatGPT Business teams out there.", []string{"pro"}, false},
		{"codex", "", "For Plus and Pro users.", []string{"pro"}, true},
		{"codex", "", "Free users get one.", []string{"pro"}, false},
		{"codex", "", "Reset for Plus, Pro, and Business users.", []string{"pro"}, true},
		{"codex", "", "For ChatGPT Business only", []string{"pro"}, false},
		{"codex", "", "Go build something amazing for your users", []string{"pro"}, true},
		{"codex", "", "Done", []string{"pro"}, true},
	} {
		if got := ForPlan(tc.provider, tc.scope, tc.text, tc.mine); got != tc.want {
			t.Errorf("%q %q for %v: got %v", tc.scope, tc.text, tc.mine, got)
		}
	}
}

func TestModels(t *testing.T) {
	items, err := parseModelEvents([]byte(`{"events":[
		{"provider":"claude","model":"claude-example-5-6","kind":"release","date":"2026-03-01","source":"u"},
		{"provider":"codex","model":"gpt-5.5","kind":"retirement","date":"2026-04-01","source":"u","scope":"Codex"},
		{"provider":"grok","model":"grok-9","kind":"release","date":"2026-03-01","source":"u"}]}`))
	if err != nil || len(items) != 2 || items[0].Title != "New model: Claude Example 5.6" || items[1].Title != "GPT-5.5 is being retired" {
		t.Errorf("events: %+v, %v", items, err)
	}
	items, err = parseManifest([]byte(`{"updatedAt":"2026-03-01T00:00:00Z","currentModels":{
		"claudeAgent":["claude-example-5-6"],"codex":["gpt-6","gpt-6-latest"],"antigravity":["gemini-3.8-flash","gemini-3.8-flash-high"]}}`))
	if err != nil || len(items) != 3 {
		t.Errorf("manifest: %+v, %v", items, err)
	}
	for id, want := range map[string]string{
		"gpt-6.3-sun": "GPT-6.3 Sun", "gemini-4-sun": "Gemini 4 Sun", "claude-sun-5": "Claude Sun 5", "claude-sun-4-5": "Claude Sun 4.5", "gpt-sun-1": "GPT Sun 1",
	} {
		if got := ModelName(id); got != want {
			t.Errorf("%s: %s", id, got)
		}
	}
	if Family("gpt-6.3-sun") != Family("gpt-7-sun") || Family("claude-sun-5-6") == Family("claude-moon-5-6") {
		t.Error("families")
	}
}

func TestFeed(t *testing.T) {
	rss := []byte(`<?xml version="1.0"?><rss xmlns:content="http://purl.org/rss/1.0/modules/content/"><channel>
		<item><title>Codex CLI Release: 1.0</title><link>https://e.com/1</link><pubDate>Wed, 04 Mar 2026 00:00:00 GMT</pubDate></item>
		<item><title>News &amp; more</title><link>https://e.com/2</link><pubDate>Wed, 04 Mar 2026 00:00:00 GMT</pubDate>
			<content:encoded><![CDATA[<p>One <b>two</b></p><ul><li>three &amp; four</li></ul>]]></content:encoded></item></channel></rss>`)
	items, err := feed("codex", notCLIRelease)(rss)
	if err != nil || len(items) != 1 || items[0].Title != "News & more" || items[0].Body != "One two\nthree & four" {
		t.Errorf("%+v, %v", items, err)
	}
}

func TestAntigravity(t *testing.T) {
	page := `<article class="rn-row release-entry" id="rel-hub-2.4.0" data-release-time="1772600000000"><h3 class="rn-headline">Head</h3><div class="rn-summary"><p>Sum</p></div></article>
		<article class="rn-row release-entry rn-model-row" id="rel-models-gemini-9" data-release-key="models/gemini-9"><time class="rn-date" datetime="2026-03-04">x</time><h3 class="rn-headline rn-model-name">Gemini 9</h3></article>
		<article class="rn-row release-entry rn-model-row" id="rel-cli-model-gemini-9" data-release-key="models/gemini-9"></article>
		<article class="rn-row release-entry" id="rel-sdk-1.0.0" data-release-time="1772600000000"></article>`
	items, err := parseAntigravity([]byte(page))
	if err != nil || len(items) != 2 || items[0].Title != "Antigravity 2.4.0" || items[0].Body != "Head\nSum" || items[1].Key != "model-release:gemini:gemini-9" {
		t.Errorf("%+v, %v", items, err)
	}
	if _, err := parseAntigravity([]byte("<html>redesigned</html>")); err == nil {
		t.Error("an unknown page passed")
	}
}

func TestGitHub(t *testing.T) {
	items, err := releases("t3code", "T3 Code")([]byte(`[
		{"tag_name":"v0.2.0","html_url":"u","published_at":"2026-03-04T00:00:00Z","body":"Notes\n<details>long"},
		{"tag_name":"v0.3.0-nightly.1","prerelease":true,"published_at":"2026-03-04T00:00:00Z","body":"x\n- **One.** First.\n* noise"},
		{"tag_name":"v9","draft":true}]`))
	if err != nil || len(items) != 2 || items[0].Body != "Notes" || items[1].Kind != Prerelease || items[1].Body != "- **One.** First." {
		t.Errorf("releases: %+v, %v", items, err)
	}
	object := []byte(`{"message":"API rate limit exceeded"}`)
	if _, err := releases("codex", "Codex CLI")(object); err == nil {
		t.Error("an error object passed as releases")
	}
	if _, err := advisories("codex")(object); err == nil {
		t.Error("an error object passed as advisories")
	}
}

func TestFetch(t *testing.T) {
	body, status := "[]", 200
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("User-Agent") != "radar/test" {
			t.Errorf("User-Agent %q", r.Header.Get("User-Agent"))
		}
		if r.Header.Get("If-None-Match") == `"v1"` {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", `"v1"`)
		w.WriteHeader(status)
		w.Write([]byte(body))
	}))
	defer srv.Close()
	c, ctx := NewClient("test"), context.Background()
	s := Source{Name: "s", URL: srv.URL, Parse: advisories("codex")}
	if _, err := c.Fetch(ctx, s, Validators{}); err == nil {
		t.Error("an empty answer passed")
	}
	s.MayBeEmpty = true
	res, err := c.Fetch(ctx, s, Validators{})
	if err != nil || res.Validators.ETag != `"v1"` {
		t.Fatalf("%+v, %v", res, err)
	}
	if res, err = c.Fetch(ctx, s, res.Validators); err != nil || !res.NotModified {
		t.Errorf("conditional: %+v, %v", res, err)
	}
	status = 403
	if _, err := c.Fetch(ctx, s, Validators{}); err == nil {
		t.Error("HTTP 403 passed")
	}
}

func TestVendorLink(t *testing.T) {
	for link, want := range map[string]bool{
		"https://x.com/a/status/1": true, "https://help.openai.com/en/articles/1": true, "https://antigravity.google/docs/changelog/#rel-1": true,
		"http://x.com/a": false, "https://outside.example/x.com": false, "https://notx.com/": false, "https://x.com@evil.example/": false,
		"https://x.com/a b": false, "javascript:alert(1)": false, "": false,
	} {
		if got := vendorLink(link); got != want {
			t.Errorf("%q: %v", link, got)
		}
	}
}

func TestClip(t *testing.T) {
	if got := Clip("héllo wörld again", 12); got != "héllo wörld…" {
		t.Errorf("got %q", got)
	}
	if got := Clip(" short ", 12); got != "short" {
		t.Errorf("got %q", got)
	}
}
