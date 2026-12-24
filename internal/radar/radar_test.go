package radar

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/grunclepug/radar/internal/config"
	"github.com/grunclepug/radar/internal/discord"
	"github.com/grunclepug/radar/internal/probe"
	"github.com/grunclepug/radar/internal/source"
	"github.com/grunclepug/radar/internal/store"
)

type channel struct {
	posts []discord.Message
	err   error
}

func (c *channel) Post(_ context.Context, m discord.Message) (string, error) {
	if c.err != nil {
		return "", c.err
	}
	c.posts = append(c.posts, m)
	return fmt.Sprint(len(c.posts)), nil
}

// titles lists the embeds of every post, one string per post.
func (c *channel) titles() []string {
	var out []string
	for _, m := range c.posts {
		var t []string
		for _, e := range m.Embeds {
			t = append(t, e.Title)
		}
		out = append(out, strings.Join(t, " + "))
	}
	return out
}

// world is a radar with scripted sources, CLIs and time.
type world struct {
	*Radar
	t              *testing.T
	clock          time.Time
	urgent, digest channel
	items          map[string][]source.Item
	broken         map[string]error
	usage          map[string]probe.Usage
	signedOut      map[string]bool
}

func newWorld(t *testing.T, at string) *world {
	t.Helper()
	w := &world{t: t, items: map[string][]source.Item{}, broken: map[string]error{}, usage: map[string]probe.Usage{}, signedOut: map[string]bool{}}
	w.setTime(at)
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "a b", "radar.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	cfg := config.Config{
		MentionID: "42", Models: []string{"claude-example-2", "gpt-8-example"},
		Plans:  map[string][]string{"claude": {"ultra"}, "codex": {"plus"}},
		Probes: []string{"claude", "codex"}, QuietFrom: 23 * 60, QuietTo: 8 * 60, DigestDue: 10 * 60, Location: time.UTC,
	}
	w.Radar = New(cfg, st, "test", "box", &w.urgent, &w.digest)
	w.sources = []source.Source{{Name: "one", Label: "One", Every: 5 * time.Minute}, {Name: "two", Label: "Two", Every: 5 * time.Minute}}
	w.now = func() time.Time { return w.clock }
	w.version = func(context.Context) (map[string]string, error) { return map[string]string{"claude": "2.1.300"}, nil }
	w.fetch = func(_ context.Context, s source.Source, _ source.Validators) (source.Result, error) {
		items := slices.Clone(w.items[s.Name])
		for i := range items {
			items[i].Source = s.Name
		}
		return source.Result{Items: items}, w.broken[s.Name]
	}
	w.probe = func(_ context.Context, p string, _ time.Time) (probe.Usage, error) {
		if w.signedOut[p] {
			return probe.Usage{}, probe.ErrSignedOut
		}
		return w.usage[p], nil
	}
	return w
}

func when(s string) time.Time {
	t, err := time.Parse("2006-01-02 15:04", s)
	if err != nil {
		panic(err)
	}
	return t
}

func (w *world) setTime(s string) { w.clock = when(s) }

func (w *world) cycle() {
	w.t.Helper()
	if err := w.Cycle(context.Background()); err != nil {
		w.t.Fatal(err)
	}
}

func (w *world) wantUrgent(want ...string) {
	w.t.Helper()
	if got := w.urgent.titles(); !slices.Equal(got, want) {
		w.t.Errorf("urgent posts:\n got %q\nwant %q", got, want)
	}
	w.urgent.posts = nil
}

func (w *world) wantDigest(want ...string) {
	w.t.Helper()
	if got := w.digest.titles(); !slices.Equal(got, want) {
		w.t.Errorf("digest posts:\n got %q\nwant %q", got, want)
	}
	w.digest.posts = nil
}

func reset(id, at string) source.Item {
	return source.Item{Key: "reset:codex:" + id, Kind: source.Reset, Provider: "codex", Subtype: "regular",
		Title: "Codex limits reset", URL: "https://x.com/" + id, Published: when(at)}
}

func saved(id, at, until string) source.Item {
	it := source.Item{Key: "reset:claude:" + id, Kind: source.Reset, Provider: "claude", Subtype: "banked",
		Title: "Saved reset for Claude", URL: "https://x.com/" + id, Published: when(at)}
	if until != "" {
		it.Deadline = when(until)
	}
	return it
}

func TestFirstRunReportsOnlyWhatIsStillUsable(t *testing.T) {
	w := newWorld(t, "2026-03-10 12:00")
	w.items["one"] = []source.Item{
		reset("1", "2026-03-10 09:00"), // recent, but history
		saved("2", "2026-01-01 09:00", "2026-06-01 00:00"),
		saved("3", "2026-02-01 09:00", "2026-03-01 00:00"), // over
	}
	w.usage["codex"] = probe.Usage{KnowsCredits: true, Credits: []probe.Credit{{ID: "c", Granted: when("2026-02-01 00:00")}}}
	w.usage["claude"] = probe.Usage{SignInEnds: when("2026-03-13 12:00")}
	w.cycle()
	if len(w.urgent.posts) != 1 || w.urgent.posts[0].Mention != "42" {
		t.Fatalf("want one post with one mention, got %+v", w.urgent.posts)
	}
	w.wantUrgent("Saved reset for Codex + Saved reset for Claude + Claude sign-in on box ends soon")
	w.clock = w.clock.Add(5 * time.Minute)
	w.cycle()
	w.wantUrgent()
	w.wantDigest()
}

func TestOneResetIsOnePing(t *testing.T) {
	w := newWorld(t, "2026-03-10 12:00")
	w.items["one"], w.items["two"] = []source.Item{reset("1", "2026-01-01 00:00")}, []source.Item{reset("1", "2026-01-01 00:00")}
	w.cycle()

	w.setTime("2026-03-11 12:00")
	w.items["one"] = append(w.items["one"], reset("2", "2026-03-11 11:55"))
	w.cycle()
	w.wantUrgent("Codex limits reset")
	w.clock = w.clock.Add(5 * time.Minute)
	w.items["two"] = append(w.items["two"], reset("2", "2026-03-11 11:55")) // the other tracker
	w.cycle()
	w.setTime("2026-03-11 17:00")
	w.items["two"] = append(w.items["two"], reset("3", "2026-03-11 16:55")) // "all done"
	w.cycle()
	w.wantUrgent()
	w.setTime("2026-03-11 22:55")
	w.items["one"] = append(w.items["one"], reset("4", "2026-03-11 22:50")) // the next reset, 11 hours on
	w.cycle()
	w.wantUrgent("Codex limits reset")

	business := reset("5", "2026-03-14 11:00")
	business.Body = "To all the ChatGPT Business teams: a reset"
	w.setTime("2026-03-14 12:00")
	w.items["one"] = append(w.items["one"], business, reset("6", "2026-03-14 11:30"))
	w.cycle()
	w.wantUrgent("Codex limits reset") // the one for everybody isn't a follow-up of the other
	w.setTime("2026-03-20 12:00")
	w.items["one"] = append(w.items["one"], reset("7", "2026-03-15 12:00")) // listed five days late
	w.cycle()
	w.wantUrgent()
}

func TestPromiseThenLanding(t *testing.T) {
	w := newWorld(t, "2026-03-10 12:00")
	w.cycle()
	promise := reset("1", "2026-03-10 12:00")
	promise.Key, promise.Kind, promise.Title = "promise:codex:1", source.Promise, "Codex reset promised"
	promise.Deadline = when("2026-03-11 01:00")
	w.clock = w.clock.Add(5 * time.Minute)
	w.items["one"] = []source.Item{promise}
	w.cycle()
	w.wantUrgent("Codex reset promised")
	w.setTime("2026-03-10 22:00")
	w.items["one"] = []source.Item{reset("2", "2026-03-10 21:55")}
	w.cycle()
	w.wantUrgent("Codex limits reset")
	w.setTime("2026-03-12 12:00")
	late := promise
	late.Key = "promise:codex:2" // the post that already counts as the reset
	w.items["two"] = []source.Item{late}
	w.cycle()
	w.wantUrgent()
}

func TestQuietHours(t *testing.T) {
	w := newWorld(t, "2026-03-10 22:00")
	w.cycle()
	w.setTime("2026-03-10 23:30")
	w.items["one"] = []source.Item{
		reset("1", "2026-03-10 23:20"),
		saved("2", "2026-03-10 23:20", "2026-03-11 06:00"), // over before morning
	}
	w.cycle()
	w.wantUrgent("Saved reset for Claude")
	w.setTime("2026-03-11 07:55")
	w.cycle()
	w.wantUrgent()
	w.setTime("2026-03-11 08:00")
	w.cycle()
	w.wantUrgent("Codex limits reset")
}

func TestFailedPostsAreRetried(t *testing.T) {
	w := newWorld(t, "2026-03-10 12:00")
	w.cycle()
	w.clock = w.clock.Add(5 * time.Minute)
	w.items["one"] = []source.Item{reset("1", "2026-03-10 12:00"), saved("2", "2026-03-10 12:00", "2026-03-10 12:07")}
	w.urgent.err = errors.New("down")
	if err := w.Cycle(context.Background()); err == nil {
		t.Error("the failure was not reported")
	}
	w.urgent.err = nil
	w.clock = w.clock.Add(5 * time.Minute)
	w.cycle()
	w.wantUrgent("Codex limits reset") // the offer ended meanwhile

	w.items["one"] = append(w.items["one"], reset("3", "2026-03-11 12:00"))
	w.setTime("2026-03-11 12:05")
	w.urgent.err = errors.New("webhook deleted")
	for range 40 {
		w.Cycle(context.Background())
		w.clock = w.clock.Add(5 * time.Minute)
	}
	w.digest.posts = slices.DeleteFunc(w.digest.posts, func(m discord.Message) bool { return m.Embeds[0].Title == "No digest today" })
	if len(w.digest.posts) != 1 || !strings.Contains(w.digest.posts[0].Embeds[0].Description, "**urgent posts**") {
		t.Errorf("undeliverable pings were not reported: %+v", w.digest.posts)
	}
}

func TestOneBadEmbedDoesNotBlockTheRest(t *testing.T) {
	w := newWorld(t, "2026-03-10 12:00")
	w.cycle()
	w.clock = w.clock.Add(5 * time.Minute)
	bad := saved("1", "2026-03-10 12:00", "")
	bad.Title = "bad"
	w.items["one"] = []source.Item{bad, reset("2", "2026-03-10 12:01")}
	w.Radar.urgent = picky{&w.urgent}
	if err := w.Cycle(context.Background()); err == nil {
		t.Error("the refused embed was not reported")
	}
	w.wantUrgent("Codex limits reset")
}

// picky refuses posts with an embed titled bad, as Discord does.
type picky struct{ *channel }

func (p picky) Post(ctx context.Context, m discord.Message) (string, error) {
	for _, e := range m.Embeds {
		if e.Title == "bad" {
			return "", &discord.StatusError{Code: 400}
		}
	}
	return p.channel.Post(ctx, m)
}

func TestExpiryReminder(t *testing.T) {
	w := newWorld(t, "2026-03-10 12:00")
	w.cycle()
	w.clock = w.clock.Add(5 * time.Minute)
	w.items["one"] = []source.Item{saved("1", "2026-03-10 12:00", "2026-03-12 12:00"), saved("2", "2026-03-10 12:00", "2026-03-11 10:00")}
	w.usage["codex"] = probe.Usage{KnowsCredits: true, Credits: []probe.Credit{{ID: "c", Granted: when("2026-03-10 12:00"), Expires: when("2026-03-12 14:00")}}}
	w.setTime("2026-03-10 12:35")
	w.cycle()
	w.wantUrgent("Saved reset for Codex + Saved reset for Claude + Saved reset for Claude")
	w.setTime("2026-03-10 14:00")
	w.cycle()
	w.wantUrgent() // the second ends within a day, but I was just told
	w.usage["codex"] = probe.Usage{KnowsCredits: true}
	w.setTime("2026-03-11 14:30")
	w.cycle()
	w.wantUrgent("Saved reset for Claude ends soon") // the Codex one was used
	w.clock = w.clock.Add(time.Hour)
	w.cycle()
	w.wantUrgent()
}

func TestForYouComesFromReadings(t *testing.T) {
	week := func(used float64, resets string) probe.Usage {
		return probe.Usage{Windows: []probe.Window{{Name: "week", Used: used, Resets: when(resets)}}}
	}
	for _, tc := range []struct {
		name          string
		before, after probe.Usage
		want          string
	}{
		{"landed", week(59, "2026-03-15 00:00"), week(0, "2026-03-17 00:00"), "went from 59% to 0%"},
		{"not yet", week(59, "2026-03-15 00:00"), week(60, "2026-03-15 00:00"), "still 60% used"},
		{"its week ended", week(59, "2026-03-10 12:10"), week(1, "2026-03-17 00:00"), "is 1% used and resets"},
	} {
		w := newWorld(t, "2026-03-10 12:00")
		w.usage["codex"] = tc.before
		w.cycle()
		w.setTime("2026-03-10 12:20")
		w.usage["codex"] = tc.after
		w.items["one"] = []source.Item{reset("1", "2026-03-10 12:15")}
		w.cycle()
		if len(w.urgent.posts) != 1 || !strings.Contains(w.urgent.posts[0].Embeds[0].Fields[0].Value, tc.want) {
			t.Errorf("%s: %+v", tc.name, w.urgent.posts)
		}
	}
	// A drop with nothing announced is not news.
	w := newWorld(t, "2026-03-10 12:00")
	w.usage["codex"] = week(59, "2026-03-15 00:00")
	w.cycle()
	w.setTime("2026-03-10 13:00")
	w.usage["codex"] = week(0, "2026-03-15 00:00")
	w.cycle()
	w.wantUrgent()
}

func TestSignIns(t *testing.T) {
	w := newWorld(t, "2026-03-10 12:00")
	w.usage["claude"] = probe.Usage{SignInEnds: when("2026-03-14 11:00")}
	w.cycle()
	w.wantUrgent("Claude sign-in on box ends soon")
	w.setTime("2026-03-12 12:00")
	w.cycle()
	w.wantUrgent()
	w.setTime("2026-03-13 12:00")
	w.cycle()
	w.wantUrgent("Claude sign-in on box ends soon")
	w.usage["claude"] = probe.Usage{SignInEnds: when("2026-04-14 11:00")}
	w.setTime("2026-03-13 13:00")
	w.cycle()
	w.signedOut["codex"] = true
	w.setTime("2026-03-13 14:00")
	w.cycle()
	w.wantUrgent() // once could be a token being renewed
	w.setTime("2026-03-13 14:10")
	w.cycle()
	w.wantUrgent("Codex is signed out on box")
	w.setTime("2026-03-13 20:00")
	w.cycle()
	w.wantUrgent()
}

func TestBrokenSourcesAreReportedOnce(t *testing.T) {
	w := newWorld(t, "2026-03-10 12:00")
	w.cycle()
	w.broken["one"] = errors.New("HTTP 500")
	stale := reset("1", "2026-03-10 12:05")
	w.items["two"], w.broken["two"] = []source.Item{stale}, source.ErrStale
	for range 40 {
		w.clock = w.clock.Add(5 * time.Minute)
		w.cycle()
	}
	w.wantUrgent("Codex limits reset") // stale data still counts
	if len(w.digest.posts) != 1 || !strings.Contains(w.digest.posts[0].Embeds[0].Description, "**One**") ||
		!strings.Contains(w.digest.posts[0].Embeds[0].Description, "**Two**") || w.digest.posts[0].Mention != "" {
		t.Errorf("notice: %+v", w.digest.posts)
	}
	w.wantDigest("Sources not working")
	clear(w.broken)
	w.setTime("2026-03-10 18:00")
	w.cycle()
	w.wantDigest("Sources working again")
	w.clock = w.clock.Add(time.Hour)
	w.cycle()
	w.wantDigest()
}

func TestClassify(t *testing.T) {
	w := newWorld(t, "2026-03-10 12:00")
	w.versions = map[string]string{"claude": "2.1.300"}
	advisory := func(pkg, ranges string) source.Item {
		return source.Item{Kind: source.Advisory, Provider: "claude", Affected: []source.Affected{{Package: pkg, Range: ranges, Patched: "9"}}}
	}
	for _, tc := range []struct {
		name string
		item source.Item
		want store.Level
	}{
		{"model", source.Item{Kind: source.ModelRelease, Subtype: "gpt-9"}, store.Urgent},
		{"my model retires", source.Item{Kind: source.ModelRetirement, Subtype: "claude-example-2"}, store.Urgent},
		{"another retires", source.Item{Kind: source.ModelRetirement, Subtype: "gpt-5"}, store.Weekly},
		{"limits", source.Item{Kind: source.Policy, Provider: "claude", Scope: "paid plans", Body: "Raised limits 25%"}, store.Daily},
		{"limits for a while", source.Item{Kind: source.Policy, Provider: "claude", Body: "Limits are 50% higher through August 19"}, store.Urgent},
		{"T3 Code", source.Item{Kind: source.Release, Provider: "t3code", Body: "Bug fixes"}, store.Daily},
		{"bug fixes", source.Item{Kind: source.Release, Provider: "claude", Body: "## What's changed\n\n- Bug fixes and reliability improvements\n"}, store.Drop},
		{"features", source.Item{Kind: source.Release, Provider: "claude", Body: "## What's changed\n\n- Bug fixes\n- Added a thing"}, store.Daily},
		{"nightly", source.Item{Kind: source.Prerelease, Provider: "t3code"}, store.Weekly},
		{"alpha", source.Item{Kind: source.Prerelease, Provider: "codex"}, store.Drop},
		{"offer", source.Item{Kind: source.News, Title: "Double usage", Body: "For a limited time, everyone gets more."}, store.Urgent},
		{"news", source.Item{Kind: source.News, Title: "2x faster diffs"}, store.Daily},
		{"affected", advisory("@anthropic-ai/claude-code", "< 2.1.301"), store.Urgent},
		{"patched", advisory("@anthropic-ai/claude-code", ">= 2.0.0, < 2.1.300"), store.Daily},
		{"unreadable range", advisory("@anthropic-ai/claude-code", "some versions"), store.Urgent},
		{"not installed", advisory("Claude Desktop", "< 9"), store.Drop},
	} {
		if got, _ := w.classify(&tc.item, w.clock); got != tc.want {
			t.Errorf("%s: got %s, want %s", tc.name, got, tc.want)
		}
	}
	it := source.Item{Kind: source.Reset, Provider: "claude", Offers: []source.Offer{
		{Scope: "Pro", Until: when("2026-03-11 00:00")}, {Scope: "Ultra + Team", Until: when("2026-04-01 00:00")}}}
	if level, _ := w.classify(&it, w.clock); level != store.Urgent || !it.Deadline.Equal(when("2026-04-01 00:00")) {
		t.Errorf("my plan's deadline: %s, %v", level, it.Deadline)
	}
	// Vendors mean the start of the day in California.
	it = source.Item{Kind: source.ModelRetirement, Subtype: "claude-example-2", Published: when("2026-04-01 00:00")}
	w.classify(&it, w.clock)
	if !it.Deadline.Equal(when("2026-04-01 07:00")) || !it.Published.Equal(w.clock) {
		t.Errorf("a retirement ahead: %v, %v", it.Deadline, it.Published)
	}
}

func TestAffects(t *testing.T) {
	for _, tc := range []struct {
		version, ranges string
		hit, known      bool
	}{
		{"2.1.250", "< 2.1.251", true, true},
		{"2.1.251", "< 2.1.251", false, true},
		{"2.0.67", ">= 2.0.68, < 2.1.260", false, true},
		{"2.0.56", "< v2.0.57", true, true},
		{"1.0.92", "<v1.0.93", true, true},
		{"0.38.0", "0.2.0 <= 0.38.0", true, true},
		{"0.180.0", "0.2.0 <= 0.38.0", false, true},
		{"1.0", "all", false, false},
		{"1.0", "", false, false},
	} {
		if hit, known := affects(tc.version, tc.ranges); hit != tc.hit || known != tc.known {
			t.Errorf("%s in %q: %v, %v", tc.version, tc.ranges, hit, known)
		}
	}
}

func news(n int, at string) source.Item {
	url := fmt.Sprintf("https://e.com/%d", n)
	return source.Item{Key: "news:" + url, Kind: source.News, Provider: "claude", Title: fmt.Sprintf("News %d", n), URL: url, Published: when(at)}
}

func TestDailyDigest(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t, "2026-03-10 20:00") // a Tuesday
	w.items["one"] = []source.Item{news(0, "2026-03-10 10:00")}
	w.cycle()
	alpha := source.Item{Key: "a", Kind: source.Prerelease, Provider: "codex", Published: when("2026-03-10 21:00")}
	w.setTime("2026-03-10 21:00")
	w.items["one"] = append(w.items["one"], news(1, "2026-03-10 20:30"), news(2, "2026-03-10 20:40"), reset("1", "2026-03-10 20:50"), alpha)
	w.cycle()
	w.wantUrgent("Codex limits reset")

	if err := w.PostDigest(ctx, 0, "early"); err == nil {
		t.Error("posted without an open digest")
	}
	w.setTime("2026-03-10 22:00")
	w.items["two"] = []source.Item{reset("old", "2026-03-01 09:00")} // too old for a ping
	w.cycle()
	w.setTime("2026-03-11 08:00")
	data, err := w.DigestData(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	if data.Digest != "daily" || len(data.Items) != 3 || len(data.Pinged) != 1 || data.NothingToDo {
		t.Errorf("data: %+v", data)
	}
	w.items["one"] = append(w.items["one"], news(3, "2026-03-11 08:01")) // while the agent writes
	w.setTime("2026-03-11 08:05")
	w.cycle()
	for text, want := range map[string]string{
		"":                                     "empty",
		"[x](https://evil.example/?q=1)":       "not the address",
		"@everyone hello":                      "mentions",
		strings.Repeat("a", MaxDigest+1):       "at most",
		"[a](https://e.com/1) https://e.com/9": "e.com/9",
		"[a](https://e.com/1)[b](https://e.com/8)": "e.com/8",
		"[a](HTTPS://evil.example)":                "evil.example",
		`[a](https:\/\/evil.example)`:              "not the address",
		"[a](mailto:x@evil.example)":               "evil.example",
		"[a](https://e.com/1_)":                    "e.com/1_",
		`[a](< https:\/\/evil.example>)`:           "angle brackets",
		"[a]()":                                    "not the address",
		"[a](https://e.com/1.)":                    "e.com/1.",
		"[a](https://e.com/1>more)":                "e.com/1>more",
		"[a](<https://e.com/1)/../evil>)":          "angle brackets",
		"[a]( <https://e.com/1 /../evil>)":         "angle brackets",
		"<HTTPS://e.com/1)/../evil>":               "angle brackets",
		"<mailto:x@evil.example>":                  "angle brackets",
		"[a](https://e.com/1<more)":                "e.com/1<more",
		`[a](https://e.com/1"@evil.example/)`:      "evil.example",
		"[a]\n[a]: https://evil.example":           "evil.example",
	} {
		if err := w.PostDigest(ctx, data.ID, text); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%.40q: %v", text, err)
		}
	}
	again, err := w.DigestData(ctx, false) // someone else looks, and sees more
	if err != nil || len(again.Items) != 4 {
		t.Fatalf("%+v, %v", again.Items, err)
	}
	if err := w.PostDigest(ctx, data.ID, "**[News 1](https://e.com/1)**: good (https://e.com/1), <t:1:R>."); err != nil {
		t.Fatal(err)
	}
	if err := w.PostDigest(ctx, data.ID, "[News 1](https://e.com/1)"); err == nil {
		t.Error("the same digest was posted twice")
	}
	e := w.digest.posts[0].Embeds[0]
	if e.Title != "Wednesday, March 11" || e.Fields[1].Value != "Claude posts: 1 · Codex alphas: 1" {
		t.Errorf("post: %+v", e)
	}
	w.wantDigest("Wednesday, March 11")

	data, err = w.DigestData(ctx, false)
	if err != nil || len(data.Items) != 1 || data.Items[0].Title != "News 3" {
		t.Errorf("only the item that came late is left: %+v, %v", data.Items, err)
	}
	if err := w.SkipDigest(ctx, data.ID, "nothing"); err != nil {
		t.Fatal(err)
	}
	if data, _ = w.DigestData(ctx, false); !data.NothingToDo {
		t.Errorf("after a skip: %+v", data)
	}
	if b, err := json.Marshal(data); err != nil || !strings.Contains(string(b), `"items":[]`) {
		t.Errorf("%s, %v", b, err)
	}
}

func TestWeeklyDigest(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t, "2026-03-09 09:00")
	w.cycle()
	release := source.Item{Key: "release:claude:3", Kind: source.Release, Provider: "claude", Title: "Claude Code 3", URL: "https://e.com/r", Body: "- Added x", Published: when("2026-03-10 09:00")}
	nightly := func(n int, body string) source.Item {
		return source.Item{Key: fmt.Sprint("n", n), Kind: source.Prerelease, Provider: "t3code", URL: fmt.Sprint("https://e.com/n", n), Body: body, Published: when(fmt.Sprintf("2026-03-10 1%d:00", n))}
	}
	w.setTime("2026-03-10 20:00")
	w.items["one"] = []source.Item{release, news(1, "2026-03-10 10:00"), nightly(0, "- **A.** Old.\n- **B.** B."), nightly(1, "- **A.** New.")}
	w.cycle()
	w.wantDigest("No digest today")
	w.setTime("2026-03-11 08:00")
	data, err := w.DigestData(ctx, false)
	if err != nil || data.Nightlies != nil || len(data.Items) != 2 {
		t.Fatalf("daily: %+v, %v", data, err)
	}
	if err := w.PostDigest(ctx, data.ID, "[r](https://e.com/r) [n](https://e.com/1)"); err != nil {
		t.Fatal(err)
	}
	if got := w.digest.posts[0].Embeds[0].Fields[1].Value; got != "T3 Code nightlies: 2" {
		t.Errorf("left out: %q", got)
	}
	w.setTime("2026-03-15 08:00") // Sunday
	data, err = w.DigestData(ctx, false)
	if err != nil || data.Digest != "weekly" {
		t.Fatalf("%+v, %v", data, err)
	}
	if len(data.Items) != 1 || data.Items[0].Title != "Claude Code 3" || len(data.Covered) != 1 || data.Covered[0].Title != "News 1" {
		t.Errorf("weekly: %+v, covered %+v", data.Items, data.Covered)
	}
	if data.Nightlies == nil || data.Nightlies.Text != "- **A.** New.\n- **B.** B." || data.Nightlies.URL != "https://e.com/n1" {
		t.Errorf("nightlies: %+v", data.Nightlies)
	}
	// One that comes in while the agent writes belongs to the next week, even
	// if that week's digest never runs.
	w.items["one"] = append(w.items["one"], nightly(2, "- **C.** C."))
	w.setTime("2026-03-15 08:05")
	w.cycle()
	w.setTime("2026-03-15 08:10")
	if err := w.SkipDigest(ctx, data.ID, ""); err != nil {
		t.Fatal(err)
	}
	w.setTime("2026-03-29 08:00")
	if data, err = w.DigestData(ctx, false); err != nil || data.Nightlies == nil || data.Nightlies.Text != "- **C.** C." {
		t.Errorf("two weeks on: %+v, %v", data.Nightlies, err)
	}
}

func TestMissingDigest(t *testing.T) {
	w := newWorld(t, "2026-03-10 09:00")
	w.cycle()
	w.setTime("2026-03-10 12:00")
	w.cycle()
	w.wantDigest() // it only started today
	w.setTime("2026-03-11 09:55")
	w.cycle()
	w.wantDigest()
	w.setTime("2026-03-11 10:00")
	w.cycle()
	w.setTime("2026-03-11 15:00")
	w.cycle()
	w.wantDigest("No digest today")
	w.setTime("2026-03-12 08:00")
	data, err := w.DigestData(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.SkipDigest(context.Background(), data.ID, ""); err != nil {
		t.Fatal(err)
	}
	w.setTime("2026-03-12 10:00")
	w.cycle()
	w.wantDigest()
}

func TestLongPostsAreSplit(t *testing.T) {
	w := newWorld(t, "2026-03-10 12:00")
	w.cycle()
	w.clock = w.clock.Add(5 * time.Minute)
	for i := range 12 {
		w.items["one"] = append(w.items["one"], source.Item{Key: fmt.Sprint("m", i), Kind: source.ModelRelease, Provider: "claude",
			Subtype: "x", Title: "M", URL: "https://e.com", Body: strings.Repeat("a", 900), Published: w.clock})
	}
	w.cycle()
	total := 0
	for _, p := range w.urgent.posts {
		size := 0
		for _, e := range p.Embeds {
			size += e.Size()
		}
		if len(p.Embeds) > discord.MaxEmbeds || size > discord.MaxTotal {
			t.Errorf("%d embeds with %d characters", len(p.Embeds), size)
		}
		total += len(p.Embeds)
		if p.Embeds[0].URL == "" || p.Embeds[1].URL != "" {
			t.Error("Discord hides embeds that share an address")
		}
	}
	if total != 12 || len(w.urgent.posts) != 2 {
		t.Errorf("%d embeds in %d posts", total, len(w.urgent.posts))
	}
}

func TestHeldPingsAreCheckedAgain(t *testing.T) {
	w := newWorld(t, "2026-03-10 22:00")
	w.usage["claude"] = probe.Usage{SignInEnds: when("2026-06-01 00:00")}
	w.cycle()
	w.setTime("2026-03-10 23:30")
	w.items["one"] = []source.Item{reset("1", "2026-03-10 23:20"), saved("2", "2026-03-10 23:20", "2026-03-11 08:06")}
	w.usage["codex"] = probe.Usage{KnowsCredits: true, Credits: []probe.Credit{{ID: "c", Granted: when("2026-03-10 15:00")}}}
	w.usage["claude"] = probe.Usage{SignInEnds: when("2026-03-13 12:00")}
	w.cycle()
	w.wantUrgent("Saved reset for Claude") // over before a morning cycle could send it

	business := reset("1", "2026-03-10 23:20")
	business.Scope = "Business"
	w.items["two"] = []source.Item{business}                              // the other tracker knows better
	w.usage["codex"] = probe.Usage{KnowsCredits: true}                    // used overnight
	w.usage["claude"] = probe.Usage{SignInEnds: when("2026-06-01 00:00")} // signed in again
	w.setTime("2026-03-11 02:00")
	w.cycle()
	w.signedOut["codex"] = true
	w.setTime("2026-03-11 03:00")
	w.cycle()
	w.setTime("2026-03-11 03:10")
	w.cycle()
	w.signedOut["codex"] = false
	w.setTime("2026-03-11 03:20")
	w.cycle()
	w.setTime("2026-03-11 08:00")
	w.cycle()
	w.wantUrgent()
}

func TestQuietHoursAreNotADelivery(t *testing.T) {
	w := newWorld(t, "2026-03-10 18:00")
	w.cycle()
	w.urgent.err = errors.New("webhook deleted")
	w.items["one"] = []source.Item{reset("1", "2026-03-10 18:02")}
	for w.clock.Before(when("2026-03-11 09:55")) {
		w.clock = w.clock.Add(5 * time.Minute)
		w.Cycle(context.Background())
	}
	w.wantDigest("Sources not working")
}

func TestLateFirstRead(t *testing.T) {
	w := newWorld(t, "2026-03-10 12:00")
	w.broken["one"] = errors.New("down")
	w.cycle()
	delete(w.broken, "one")
	w.items["one"] = []source.Item{reset("1", "2026-03-10 09:00"), reset("2", "2026-03-10 20:00")}
	w.setTime("2026-03-10 20:05")
	w.cycle()
	w.wantUrgent("Codex limits reset") // only what came out since radar started
}

func TestOneReminderPerReset(t *testing.T) {
	w := newWorld(t, "2026-03-10 12:00")
	// On the first run an undated post doesn't hide the dated one after it.
	w.items["one"] = []source.Item{saved("1", "2026-03-10 09:00", ""), saved("2", "2026-03-10 10:00", "2026-03-20 08:30")}
	w.cycle()
	w.wantUrgent("Saved reset for Claude")
	w.setTime("2026-03-10 12:05")
	w.items["one"] = append(w.items["one"], saved("3", "2026-03-10 12:01", "2026-03-20 08:35")) // a follow-up
	w.cycle()
	for _, at := range []string{"2026-03-19 08:30", "2026-03-19 08:35", "2026-03-19 08:40"} {
		w.setTime(at)
		w.cycle()
	}
	w.wantUrgent("Saved reset for Claude ends soon")
}

func TestOneReminderAcrossMidnight(t *testing.T) {
	w := newWorld(t, "2026-03-10 12:00")
	w.items["one"] = []source.Item{saved("1", "2026-03-10 09:00", "2026-03-19 23:55"), saved("2", "2026-03-10 10:00", "2026-03-20 00:05")}
	w.cycle()
	w.wantUrgent("Saved reset for Claude")
	for _, at := range []string{"2026-03-19 08:00", "2026-03-19 12:00", "2026-03-19 23:56"} {
		w.setTime(at)
		w.cycle()
	}
	w.wantUrgent("Saved reset for Claude ends soon")
}

func TestOneReminderForDeadlinesApart(t *testing.T) {
	w := newWorld(t, "2026-03-10 12:00")
	w.items["one"] = []source.Item{saved("1", "2026-03-10 08:00", "2026-03-20 11:02"), saved("2", "2026-03-10 10:00", "2026-03-20 11:58"),
		saved("3", "2026-03-10 09:00", "2026-03-20 10:05")}
	w.cycle()
	w.wantUrgent("Saved reset for Claude")
	for w.setTime("2026-03-19 09:00"); w.clock.Before(when("2026-03-20 12:00")); w.clock = w.clock.Add(5 * time.Minute) {
		w.cycle()
	}
	w.wantUrgent("Saved reset for Claude ends soon")
}

func TestReminderIsAboutTheOneLeft(t *testing.T) {
	w := newWorld(t, "2026-03-10 23:30")
	w.usage["codex"] = probe.Usage{KnowsCredits: true, Credits: []probe.Credit{
		{ID: "a", Granted: when("2026-03-10 23:20"), Expires: when("2026-03-20 12:00")},
		{ID: "b", Granted: when("2026-03-10 23:20"), Expires: when("2026-03-20 12:45")}}}
	w.cycle()
	w.setTime("2026-03-11 08:00")
	w.cycle()
	w.wantUrgent("Saved reset for Codex")
	w.usage["codex"] = credits("2026-03-20 12:45", "b")
	w.setTime("2026-03-19 12:50")
	w.cycle()
	if d := w.urgent.posts[0].Embeds[0].Description; !strings.Contains(d, fmt.Sprint(when("2026-03-20 12:45").Unix())) {
		t.Errorf("reminder: %s", d)
	}
	w.wantUrgent("Saved reset for Codex ends soon")

	// One used before its ping went out doesn't silence the next.
	w = newWorld(t, "2026-03-10 23:30")
	w.usage["codex"] = credits("2026-03-20 12:00", "a")
	w.cycle()
	w.usage["codex"] = credits("2026-03-20 12:00")
	w.setTime("2026-03-11 00:05")
	w.cycle()
	w.usage["codex"] = credits("2026-03-20 12:00", "b")
	w.setTime("2026-03-11 08:00")
	w.cycle()
	w.setTime("2026-03-19 12:50")
	w.cycle()
	w.wantUrgent("Saved reset for Codex ends soon")
}

// credits are saved resets on my Codex account, granted at 23:20 on March 10.
func credits(expires string, ids ...string) probe.Usage {
	u := probe.Usage{KnowsCredits: true}
	for _, id := range ids {
		u.Credits = append(u.Credits, probe.Credit{ID: id, Granted: when("2026-03-10 23:20"), Expires: when(expires)})
	}
	return u
}

func TestUsedCredits(t *testing.T) {
	w := newWorld(t, "2026-03-10 22:00")
	w.cycle()
	post := saved("1", "2026-03-10 23:20", "")
	post.Key, post.Provider, post.Title = "reset:codex:1", "codex", "Saved reset for Codex"
	w.items["one"] = []source.Item{post} // read before the account shows it
	w.setTime("2026-03-10 23:21")
	w.cycle()
	w.usage["codex"] = credits("2026-03-20 12:00", "a", "b")
	w.setTime("2026-03-11 07:45")
	w.cycle()
	w.usage["codex"] = credits("2026-03-20 12:00", "b")
	w.setTime("2026-03-11 08:00")
	w.cycle()
	w.wantUrgent("Saved reset for Codex")
	w.setTime("2026-03-19 12:30")
	w.cycle()
	w.wantUrgent("Saved reset for Codex ends soon") // the other one is left

	w = newWorld(t, "2026-03-10 22:00")
	w.cycle()
	w.items["one"] = []source.Item{post}
	w.usage["codex"] = credits("2026-03-20 12:00", "a", "b")
	w.setTime("2026-03-11 07:45")
	w.cycle()
	w.usage["codex"] = credits("") // both used since, which the reading before the post shows
	w.setTime("2026-03-11 08:00")
	w.cycle()
	w.wantUrgent()
}

func TestFollowUpBringsTheDeadline(t *testing.T) {
	w := newWorld(t, "2026-03-10 22:00")
	w.cycle()
	w.items["one"] = []source.Item{saved("1", "2026-03-10 23:02", "")}
	w.setTime("2026-03-10 23:05")
	w.cycle()
	w.wantUrgent()
	w.items["one"] = append(w.items["one"], saved("2", "2026-03-10 23:07", "2026-03-11 14:00"))
	w.setTime("2026-03-10 23:10")
	w.cycle()
	w.wantUrgent()
	w.items["one"][1] = saved("2", "2026-03-10 23:07", "2026-03-11 06:00") // corrected
	w.setTime("2026-03-10 23:15")
	w.cycle()
	if d := w.urgent.posts[0].Embeds[0].Description; !strings.Contains(d, fmt.Sprint(when("2026-03-11 06:00").Unix())) {
		t.Errorf("no deadline: %s", d)
	}
	w.wantUrgent("Saved reset for Claude")
}

func TestSignInMovesALittle(t *testing.T) {
	w := newWorld(t, "2026-03-10 22:00")
	w.cycle()
	w.usage["claude"] = probe.Usage{SignInEnds: when("2026-03-11 14:00")}
	w.setTime("2026-03-10 23:30")
	w.cycle()
	w.usage["claude"] = probe.Usage{SignInEnds: when("2026-03-11 16:00")}
	w.setTime("2026-03-11 08:00")
	w.cycle()
	if d := w.urgent.posts[0].Embeds[0].Description; !strings.Contains(d, fmt.Sprint(when("2026-03-11 16:00").Unix())) {
		t.Errorf("old time: %s", d)
	}
	w.wantUrgent("Claude sign-in on box ends soon")
}

func TestFollowUpWithoutAPing(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t, "2026-03-10 22:00")
	w.cycle()
	w.items["one"] = []source.Item{reset("1", "2026-03-10 23:20"), reset("2", "2026-03-10 23:50")}
	w.setTime("2026-03-10 23:55")
	w.cycle()
	if d, err := w.DigestData(ctx, false); err != nil || len(d.Pinged) != 2 || len(d.Items) != 0 {
		t.Errorf("while the ping waits: %+v, %v", d, err)
	}
	business := reset("2", "2026-03-10 23:50")
	business.Scope = "Business"
	w.items["two"] = []source.Item{business}
	w.setTime("2026-03-11 00:05")
	w.cycle()
	if d, err := w.DigestData(ctx, false); err != nil || len(d.Pinged) != 1 || len(d.Items) != 0 {
		t.Errorf("a follow-up for others: %+v, %v", d, err)
	}
	business = reset("1", "2026-03-10 23:20")
	business.Scope = "Business"
	plus := reset("2", "2026-03-10 23:50")
	plus.Scope = "Plus"
	w.items["two"] = []source.Item{business, plus}
	w.setTime("2026-03-11 08:00")
	w.cycle()
	w.wantUrgent()
	if d, err := w.DigestData(ctx, false); err != nil || len(d.Pinged) != 0 || len(d.Items) != 1 {
		t.Errorf("after it was dropped: %+v, %v", d, err)
	}
}

func TestDigestIDsAreNotReused(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t, "2026-03-10 08:00")
	old, err := w.DigestData(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	w.setTime("2026-03-11 08:05")
	first, _ := w.DigestData(ctx, false)
	second, _ := w.DigestData(ctx, false)
	if old.ID == first.ID || first.ID == second.ID {
		t.Errorf("IDs %d, %d, %d", old.ID, first.ID, second.ID)
	}
	if err := w.PostDigest(ctx, first.ID, "News."); err != nil {
		t.Fatal(err)
	}
	if err := w.PostDigest(ctx, second.ID, "News."); err == nil {
		t.Error("the same news was posted twice")
	}
}

func TestRemovedToolIsForgotten(t *testing.T) {
	w := newWorld(t, "2026-03-10 12:00")
	w.cycle()
	w.version = func(context.Context) (map[string]string, error) { return map[string]string{"codex": "0.5.0"}, nil }
	w.setTime("2026-03-10 13:05")
	w.items["one"] = []source.Item{{Key: "advisory:1", Kind: source.Advisory, Provider: "claude", Title: "Security: x", Published: w.clock,
		Affected: []source.Affected{{Package: "@anthropic-ai/claude-code", Range: "< 3.0.0", Patched: "3.0.0"}}}}
	w.cycle()
	w.wantUrgent()
}

func TestVersionsSurviveAFailedLook(t *testing.T) {
	w := newWorld(t, "2026-03-10 12:00")
	w.cycle()
	w.version = func(context.Context) (map[string]string, error) {
		return map[string]string{"codex": "0.5.0"}, errors.New("claude: exit status 1")
	}
	w.setTime("2026-03-10 13:05")
	w.items["one"] = []source.Item{{Key: "advisory:1", Kind: source.Advisory, Provider: "claude", Title: "Security: x", Published: w.clock,
		Affected: []source.Affected{{Package: "@anthropic-ai/claude-code", Range: "< 3.0.0", Patched: "3.0.0"}}}}
	w.cycle()
	w.wantUrgent("Security: x")
}
