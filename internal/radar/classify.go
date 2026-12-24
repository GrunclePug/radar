package radar

import (
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/grunclepug/radar/internal/source"
	"github.com/grunclepug/radar/internal/store"
)

// pacific is where vendors' dates and deadlines are set.
var pacific = func() *time.Location {
	loc, err := time.LoadLocation("America/Los_Angeles")
	if err != nil {
		return time.UTC
	}
	return loc
}()

// offer finds limited-time offers in vendor news. It is narrow on purpose: the
// digest catches what it misses, and a false match is a needless ping.
var offer = regexp.MustCompile(`(?i)\b(limited[- ]time|for a limited time|(2x|double|bonus|extra) (usage|limits|quota|credits)|usage promotion|free (until|through)|no extra (charge|cost) (until|through))\b`)

// untilDate finds limit changes that end, which are offers too.
var untilDate = regexp.MustCompile(`\b(through|until) (Jan|Feb|Mar|Apr|May|Jun|Jul|Aug|Sep|Oct|Nov|Dec)[a-z]* \d`)

// trivial release notes say nothing, such as "Bug fixes and reliability
// improvements".
var trivial = regexp.MustCompile(`(?i)^(bug fixes( and (reliability|performance|stability|other)? ?improvements)?|(minor|various|other) (bug )?fixes.*|full changelog.*|no user-facing changes.*)?\.?$`)

// classify decides how urgent an item is, and for drops, why. It also settles
// what depends on me: which plan's deadline counts.
func (r *Radar) classify(it *source.Item, now time.Time) (store.Level, string) {
	switch it.Kind {
	case source.Reset, source.Promise, source.Policy:
		plans := r.cfg.Plans[it.Provider]
		if len(it.Offers) > 0 && len(plans) > 0 {
			i := slices.IndexFunc(it.Offers, func(o source.Offer) bool {
				return source.ForPlan(it.Provider, o.Scope, "", plans)
			})
			if i < 0 {
				return store.Drop, "resets for other plans"
			}
			it.Deadline = it.Offers[i].Until
			if len(it.Offers[i].Conditions) > 0 {
				it.Action = strings.Join(it.Offers[i].Conditions, " ")
			}
		} else if !source.ForPlan(it.Provider, it.Scope, it.Body, plans) {
			return store.Drop, "resets for other plans"
		}
		if it.Kind == source.Policy && it.Deadline.IsZero() && !untilDate.MatchString(it.Body) {
			return store.Daily, ""
		}
		return store.Urgent, ""

	case source.ModelRelease:
		return store.Urgent, ""

	case source.ModelRetirement:
		// The date is when it goes, which may be ahead.
		if it.Published.After(now) {
			y, m, d := it.Published.Date()
			it.Deadline = time.Date(y, m, d, 0, 0, 0, 0, pacific)
			it.Published = now
		}
		if slices.Contains(r.cfg.Models, it.Subtype) {
			return store.Urgent, ""
		}
		return store.Weekly, ""

	case source.Release:
		if it.Provider != "t3code" && saysNothing(it.Body) {
			return store.Drop, "bug-fix releases"
		}
		return store.Daily, ""

	case source.Prerelease:
		if it.Provider == "t3code" {
			return store.Weekly, ""
		}
		return store.Drop, source.ProviderName(it.Provider) + " alphas"

	case source.Advisory:
		return r.classifyAdvisory(it)

	case source.News:
		if offer.MatchString(it.Title) || offer.MatchString(it.Body) {
			return store.Urgent, ""
		}
		return store.Daily, ""
	}
	return store.Daily, ""
}

func saysNothing(notes string) bool {
	for line := range strings.Lines(notes) {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if !trivial.MatchString(strings.Trim(line, "-*• ")) {
			return false
		}
	}
	return true
}

// packages maps the names advisories use to the tools radar knows.
var packages = map[string]string{
	"@anthropic-ai/claude-code": "claude",
	"@openai/codex":             "codex",
}

func (r *Radar) classifyAdvisory(it *source.Item) (store.Level, string) {
	level := store.Drop
	var lines []string
	for _, a := range it.Affected {
		tool := packages[a.Package]
		if it.Provider == "t3code" {
			tool = "t3code" // its advisories have no naming habit yet
		}
		have := r.versions[tool]
		if tool == "" || have == "" {
			continue
		}
		line := a.Package + " " + a.Range
		if a.Patched != "" {
			line += ", fixed in " + a.Patched
		}
		lines = append(lines, line)
		if hit, known := affects(have, a.Range); hit || !known {
			level = store.Urgent
			it.Action = "Update " + a.Package
			if a.Patched != "" {
				it.Action += " to " + a.Patched + " or later"
			}
			it.Action += ". This machine has " + have + "."
		} else if level == store.Drop {
			level = store.Daily
		}
	}
	if level == store.Drop {
		return level, "advisories for tools not installed here"
	}
	it.Body = "Severity: " + it.Subtype + "\n" + strings.Join(lines, "\n")
	return level, ""
}

var (
	bound   = regexp.MustCompile(`^(<=|>=|<|>|=)?\s*v?(\d+(?:\.\d+)*)$`)
	between = regexp.MustCompile(`^v?(\d+(?:\.\d+)*)\s*<=\s*v?(\d+(?:\.\d+)*)$`)
)

// affects reports whether version is in an advisory's range, such as
// ">= 2.0.68, < 2.1.260". known is false when the range can't be read.
func affects(version, ranges string) (hit, known bool) {
	if strings.TrimSpace(ranges) == "" {
		return false, false
	}
	for part := range strings.SplitSeq(ranges, ",") {
		part = strings.TrimSpace(part)
		if m := between.FindStringSubmatch(part); m != nil {
			if compare(version, m[1]) < 0 || compare(version, m[2]) > 0 {
				return false, true
			}
			continue
		}
		m := bound.FindStringSubmatch(part)
		if m == nil {
			return false, false
		}
		c := compare(version, m[2])
		ok := map[string]bool{"<": c < 0, "<=": c <= 0, ">": c > 0, ">=": c >= 0, "=": c == 0, "": c == 0}[m[1]]
		if !ok {
			return false, true
		}
	}
	return true, true
}

func compare(a, b string) int {
	x, y := strings.Split(a, "."), strings.Split(b, ".")
	for i := range max(len(x), len(y)) {
		var m, n int
		if i < len(x) {
			m, _ = strconv.Atoi(x[i])
		}
		if i < len(y) {
			n, _ = strconv.Atoi(y[i])
		}
		if m != n {
			if m < n {
				return -1
			}
			return 1
		}
	}
	return 0
}
