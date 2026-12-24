package radar

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/grunclepug/radar/internal/discord"
	"github.com/grunclepug/radar/internal/source"
	"github.com/grunclepug/radar/internal/store"
)

const (
	colorUrgent = 0xE5484D
	colorDigest = 0x3E63DD
	colorNotice = 0xD9A514
)

// remind queues pings for offers and sign-ins about to end.
func (r *Radar) remind(ctx context.Context, now time.Time) error {
	items, err := r.store.Expiring(ctx, now, remindBefore, 6*time.Hour)
	if err != nil {
		return err
	}
	var pings []store.Ping
	reminded := map[int64]bool{}
	for _, it := range items {
		// One reminder for a reset and its follow-ups.
		group := cmp.Or(it.LeaderID, it.ID)
		if reminded[group] {
			continue
		}
		reminded[group] = true
		title := it.Title + " ends soon"
		if it.Kind == source.ModelRetirement {
			title = source.ModelName(it.Subtype) + " goes away soon"
		}
		pings = append(pings, store.Ping{
			Key: fmt.Sprintf("expiry:%d:%d", group, it.Deadline.Unix()), Channel: store.ChannelUrgent, Type: store.PingExpiry,
			ItemID: it.ID, Provider: it.Provider, Title: title, Deadline: it.Deadline, Created: now,
		})
	}
	for _, p := range r.cfg.Probes {
		v, err := r.store.State(ctx, "signin:"+p)
		if err != nil {
			return err
		}
		ends, err := time.Parse(time.RFC3339, v)
		if err != nil || !ends.After(now) {
			continue
		}
		var stage string
		switch left := ends.Sub(now); {
		case left <= 24*time.Hour:
			stage = "1d"
		case left <= 4*24*time.Hour:
			stage = "4d"
		default:
			continue
		}
		pings = append(pings, store.Ping{
			Key: fmt.Sprintf("signin:%s:%s:%s", p, ends.Format(time.DateOnly), stage), Channel: store.ChannelUrgent, Type: store.PingSignIn,
			Provider: p, Title: fmt.Sprintf("%s sign-in on %s ends soon", source.ProviderName(p), r.host),
			Body:   "Agents there stop working when it does.",
			Action: r.signIn(p), Deadline: ends, Created: now,
		})
	}
	return r.store.Update(ctx, func(t *store.Tx) error {
		for _, p := range pings {
			if err := t.AddPing(p); err != nil {
				return err
			}
		}
		return nil
	})
}

func (r *Radar) signIn(provider string) string {
	cmd := map[string]string{"claude": "claude auth login", "codex": "codex login", "gemini": "agy"}[provider]
	return fmt.Sprintf("Run `%s` on %s.", cmd, r.host)
}

func (r *Radar) signedOut(provider string, since, now time.Time) store.Ping {
	return store.Ping{
		Key: fmt.Sprintf("signin:%s:out:%d", provider, since.Unix()), Channel: store.ChannelUrgent, Type: store.PingSignIn,
		Provider: provider, Title: fmt.Sprintf("%s is signed out on %s", source.ProviderName(provider), r.host),
		Body: "Agents there can't use it until you sign in.", Action: r.signIn(provider), Created: now,
	}
}

func (r *Radar) sourceLabel(name string) string {
	for _, s := range r.sources {
		if s.Name == name {
			return s.Label
		}
	}
	return name
}

// reportHealth queues one notice for sources that keep failing, and one when
// they work again.
func (r *Radar) reportHealth(ctx context.Context, now time.Time) error {
	health, err := r.store.Sources(ctx)
	if err != nil {
		return err
	}
	var broken, fixed []string
	var changed []store.Health
	for _, name := range slices.Sorted(maps.Keys(health)) {
		h := health[name]
		switch {
		case h.Fails > 0 && h.Reported.IsZero() && h.Fails >= 3 && now.Sub(h.FailingSince) >= failingAfter:
			broken = append(broken, fmt.Sprintf("**%s** since <t:%d:f>\n%s", discord.Escape(r.sourceLabel(name)),
				h.FailingSince.Unix(), discord.Escape(source.Clip(h.LastError, 200))))
			h.Reported = now
		case h.Fails == 0 && !h.Reported.IsZero():
			fixed = append(fixed, fmt.Sprintf("**%s** was down for %s", discord.Escape(r.sourceLabel(name)), span(now.Sub(h.FailingSince))))
			h.Reported, h.FailingSince = time.Time{}, time.Time{}
		default:
			continue
		}
		changed = append(changed, h)
	}
	if len(changed) == 0 {
		return nil
	}
	return r.store.Update(ctx, func(t *store.Tx) error {
		for _, h := range changed {
			if err := t.PutHealth(h); err != nil {
				return err
			}
		}
		for _, n := range []struct {
			kind, title string
			lines       []string
		}{
			{"broken", "Sources not working", broken},
			{"fixed", "Sources working again", fixed},
		} {
			if len(n.lines) == 0 {
				continue
			}
			if err := t.AddPing(store.Ping{
				Key: fmt.Sprintf("%s:%d", n.kind, now.Unix()), Channel: store.ChannelDigest, Type: store.PingNotice,
				Title: n.title, Body: strings.Join(n.lines, "\n\n"), Created: now,
			}); err != nil {
				return err
			}
		}
		return nil
	})
}

func span(d time.Duration) string {
	if d < 48*time.Hour {
		return fmt.Sprintf("%d hours", max(1, int(d.Round(time.Hour).Hours())))
	}
	return fmt.Sprintf("%d days", int(d.Hours())/24)
}

// checkDigest queues a notice when a day's digest was neither posted nor
// skipped, so that silence means nothing happened.
func (r *Radar) checkDigest(ctx context.Context, now time.Time) error {
	local := now.In(r.cfg.Location)
	midnight := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, r.cfg.Location)
	if local.Before(r.cfg.DigestDue.On(local)) || r.started.After(midnight) {
		return nil
	}
	last, ok, err := r.store.LastDigest(ctx, "", "posted", "skipped")
	if err != nil || ok && !last.Closed.Before(midnight) {
		return err
	}
	return r.store.Update(ctx, func(t *store.Tx) error {
		return t.AddPing(store.Ping{
			Key: "digest-missing:" + local.Format(time.DateOnly), Channel: store.ChannelDigest, Type: store.PingNotice,
			Title: "No digest today", Body: "Today's digest was neither posted nor skipped. Check its scheduled task.", Created: now,
		})
	})
}

// send posts what is waiting. Pings that are due together share one message,
// so they are one notification.
func (r *Radar) send(ctx context.Context, now time.Time) error {
	tried, err := r.sendTo(ctx, store.ChannelUrgent, r.urgent, r.cfg.MentionID, now)
	if tried {
		err = errors.Join(err, r.noteDelivery(ctx, err, now))
	}
	_, derr := r.sendTo(ctx, store.ChannelDigest, r.digest, "", now)
	return errors.Join(err, derr)
}

// noteDelivery tracks urgent posts like a source, so that not getting through
// is reported in the digest channel.
func (r *Radar) noteDelivery(ctx context.Context, failed error, now time.Time) error {
	const name = "urgent posts"
	health, err := r.store.Sources(ctx)
	if err != nil {
		return err
	}
	h := health[name]
	if failed == nil && h.Fails == 0 {
		return nil
	}
	h.Name = name
	return r.store.Update(ctx, func(t *store.Tx) error { return t.PutHealth(outcome(h, failed, Interval, now)) })
}

// sendTo posts what is ready for one channel, and reports whether there was
// anything to try.
func (r *Radar) sendTo(ctx context.Context, channel string, to Poster, mention string, now time.Time) (tried bool, err error) {
	ready, err := r.ready(ctx, channel, now)
	if err != nil || len(ready) == 0 {
		return false, err
	}
	if err := r.refreshUsage(ctx, ready, now); err != nil {
		return false, err
	}
	// The new reading may show that a saved reset was used.
	if ready, err = r.ready(ctx, channel, now); err != nil || len(ready) == 0 {
		return false, err
	}
	embeds := make([]discord.Embed, len(ready))
	for i, p := range ready {
		if embeds[i], err = r.embed(ctx, p, now); err != nil {
			return false, err
		}
	}
	var errs []error
	for len(ready) > 0 {
		var batch []discord.Embed
		size, linked := 0, map[string]bool{}
		for _, e := range embeds[:min(len(embeds), discord.MaxEmbeds)] {
			if size += e.Size(); size > discord.MaxTotal && len(batch) > 0 {
				break
			}
			if linked[e.URL] {
				e.URL = "" // Discord shows only the first embed per address
			}
			linked[e.URL] = true
			batch = append(batch, e)
		}
		n := len(batch)
		err := r.post(ctx, to, mention, ready[:n], batch, now)
		if refused(err) && n > 1 {
			// One bad embed mustn't hold back the rest.
			err = nil
			for i := range n {
				err = errors.Join(err, r.post(ctx, to, mention, ready[i:i+1], embeds[i:i+1], now))
			}
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("post to %s: %w", channel, err))
			if !refused(err) {
				break // the channel can't be reached, so the rest would fail too
			}
		}
		ready, embeds = ready[n:], embeds[n:]
	}
	return true, errors.Join(errs...)
}

// ready returns the waiting pings to post now, and drops those that are no
// longer of use.
func (r *Radar) ready(ctx context.Context, channel string, now time.Time) ([]store.Ping, error) {
	waiting, err := r.store.Waiting(ctx, channel)
	if err != nil {
		return nil, err
	}
	morning, quiet := r.cfg.Quiet(now)
	// What ends before the first cycles of the morning can't wait for them.
	morning = morning.Add(2 * Interval)
	var ready []store.Ping
	var over []int64
	for _, p := range waiting {
		ends, valid, err := r.stillTrue(ctx, p)
		if err != nil {
			return nil, err
		}
		p.Deadline = ends
		switch {
		case !valid || !ends.IsZero() && !ends.After(now):
			over = append(over, p.ID)
		case quiet && (ends.IsZero() || ends.After(morning)):
		default:
			ready = append(ready, p)
		}
	}
	if len(over) == 0 {
		return ready, nil
	}
	return ready, r.store.MarkDropped(ctx, over, now)
}

// refused reports whether Discord turned down the post itself.
func refused(err error) bool {
	se, ok := errors.AsType[*discord.StatusError](err)
	return ok && se.Code == http.StatusBadRequest
}

// stillTrue checks a waiting ping against what is known by now, and returns
// when it stops being of use.
func (r *Radar) stillTrue(ctx context.Context, p store.Ping) (ends time.Time, ok bool, err error) {
	if p.ItemID != 0 {
		item, err := r.store.Item(ctx, p.ItemID)
		if err != nil {
			return time.Time{}, false, err
		}
		used, err := r.store.Used(ctx, p.ItemID)
		return item.Ends(), item.Level == store.Urgent && !used, err
	}
	if p.Type == store.PingSignIn {
		if p.Deadline.IsZero() { // signed out
			health, err := r.store.Sources(ctx)
			return time.Time{}, health[probeName(p.Provider)].Fails > 0, err
		}
		v, err := r.store.State(ctx, "signin:"+p.Provider)
		ends, _ := time.Parse(time.RFC3339, v)
		return ends, ends.Sub(p.Deadline) < 24*time.Hour, err // less isn't a new sign-in
	}
	return p.Deadline, true, nil
}

func (r *Radar) post(ctx context.Context, to Poster, mention string, pings []store.Ping, embeds []discord.Embed, now time.Time) error {
	// Stopping between Discord accepting a post and recording it would repeat it.
	ctx = context.WithoutCancel(ctx)
	id, err := to.Post(ctx, discord.Message{Mention: mention, Embeds: embeds})
	if err != nil {
		return err
	}
	ids := make([]int64, len(pings))
	for i, p := range pings {
		ids[i] = p.ID
	}
	slog.Info("posted", "message", id, "pings", len(pings), "first", pings[0].Key)
	return r.store.MarkSent(ctx, ids, now)
}

func (r *Radar) itemOf(ctx context.Context, p store.Ping) (*store.Item, error) {
	if p.ItemID == 0 {
		return nil, nil
	}
	it, err := r.store.Item(ctx, p.ItemID)
	return &it, err
}

// refreshUsage takes a new reading for every provider about to be pinged
// about, so its "For you" line is current.
func (r *Radar) refreshUsage(ctx context.Context, pings []store.Ping, now time.Time) error {
	health, err := r.store.Sources(ctx)
	if err != nil {
		return err
	}
	for _, provider := range r.cfg.Probes {
		h := health[probeName(provider)]
		about := slices.ContainsFunc(pings, func(p store.Ping) bool { return p.Provider == provider && p.ItemID != 0 })
		if !about || provider == "none" || h.Fails > 0 || now.Sub(h.OK) < 2*time.Minute {
			continue
		}
		if err := r.readProbe(ctx, provider, h, now); err != nil {
			return err
		}
	}
	return nil
}

// embed lays a ping out. Text from sources is escaped; radar's own isn't.
func (r *Radar) embed(ctx context.Context, p store.Ping, now time.Time) (discord.Embed, error) {
	e := discord.Embed{Title: source.Clip(discord.Title(cmp.Or(p.Title, "Untitled")), discord.MaxTitle-10), Description: p.Body, Color: colorUrgent}
	if p.Channel == store.ChannelDigest {
		e.Color = colorNotice
		e.Description = source.Clip(e.Description, discord.MaxDescription)
		return e, nil
	}
	item, err := r.itemOf(ctx, p)
	if err != nil {
		return e, err
	}
	action := p.Action
	if item == nil {
		if !p.Deadline.IsZero() {
			e.Description = "It ends " + discord.Time(p.Deadline) + ". " + e.Description
		}
	} else {
		e.URL = item.URL
		e.Description = discord.Escape(source.Clip(item.Body, 350))
		e.Footer = &discord.Footer{Text: "From " + r.sourceLabel(item.Source)}
		if item.Action != "" && item.Kind != source.Advisory {
			e.Description += "\n\nTerms: " + discord.Escape(source.Clip(item.Action, 350))
		}
		if !item.Deadline.IsZero() {
			e.Description += "\n\n" + deadlineLine(*item)
		}
		action = r.todo(*item)
		you, err := r.forYou(ctx, *item, now)
		if err != nil {
			return e, err
		}
		if you != "" {
			e.Fields = append(e.Fields, discord.Field{Name: "For you", Value: source.Clip(you, discord.MaxField)})
		}
	}
	e.Description = strings.TrimSpace(e.Description)
	if action != "" {
		e.Fields = append(e.Fields, discord.Field{Name: "Do", Value: source.Clip(action, discord.MaxField)})
	}
	return e, nil
}

func deadlineLine(it store.Item) string {
	switch it.Kind {
	case source.Promise:
		return "Expected " + discord.Time(it.Deadline)
	case source.ModelRetirement:
		return "Goes away " + discord.Time(it.Deadline)
	}
	return "Use it before " + discord.Time(it.Deadline)
}

func (r *Radar) todo(it store.Item) string {
	switch {
	case it.Kind == source.Reset && it.Subtype == "regular", it.Kind == source.Promise:
		return "Nothing, it applies by itself."
	case it.Kind == source.Reset && strings.HasPrefix(it.Key, "credit:"):
		return "Use it when you want it."
	case it.Kind == source.Reset:
		return "Use it when you want it, if you haven't already."
	case it.Kind == source.Advisory:
		return discord.Escape(it.Action)
	case it.Kind == source.ModelRetirement:
		return "Move what uses it to another model."
	}
	return ""
}

// forYou says what an item means for me, only from data radar has: readings,
// saved resets and the models in the settings.
func (r *Radar) forYou(ctx context.Context, it store.Item, now time.Time) (string, error) {
	name := source.ProviderName(it.Provider)
	switch it.Kind {
	case source.ModelRelease:
		var same, others []string
		for _, m := range r.cfg.Models {
			switch {
			case m == it.Subtype:
				return "It is already in your list of models.", nil
			case source.Family(m) == source.Family(it.Subtype):
				same = append(same, source.ModelName(m))
			case modelProvider(m) == it.Provider:
				others = append(others, source.ModelName(m))
			}
		}
		if len(same) > 0 {
			return "Same family as " + strings.Join(same, " and ") + ", which you use.", nil
		}
		if len(others) > 0 {
			return "From " + name + " you use " + strings.Join(others, " and ") + ".", nil
		}
		return "", nil
	case source.ModelRetirement:
		return "It is one of the models you use.", nil
	case source.Reset, source.Promise, source.Policy, source.News:
	default:
		return "", nil
	}
	after, err := r.week(ctx, it.Provider, now)
	if err != nil || after == nil {
		return "", err
	}
	line := fmt.Sprintf("Your %s week is %.0f%% used and resets %s.", name, after.Used, discord.Relative(after.Resets))
	if after.Resets.IsZero() {
		line = fmt.Sprintf("Your %s week is %.0f%% used.", name, after.Used)
	}
	if it.Kind == source.Reset && it.Subtype == "regular" {
		before, err := r.week(ctx, it.Provider, it.Published)
		if err != nil {
			return "", err
		}
		// A week that ended on its own proves nothing.
		if before != nil && (before.Resets.IsZero() || before.Resets.After(after.Taken)) && after.Taken.After(it.Published) {
			switch {
			case after.Used < before.Used-1:
				line = fmt.Sprintf("Your %s week went from %.0f%% to %.0f%% used.", name, before.Used, after.Used)
			case after.Used >= 5:
				line = fmt.Sprintf("Your %s week is still %.0f%% used, so it may not have reached you yet.", name, after.Used)
			}
		}
	}
	return line, nil
}

func (r *Radar) week(ctx context.Context, provider string, when time.Time) (*store.Reading, error) {
	readings, err := r.store.Latest(ctx, provider, when)
	if err != nil {
		return nil, err
	}
	i := slices.IndexFunc(readings, func(rd store.Reading) bool { return rd.Window == "week" })
	if i < 0 || when.Sub(readings[i].Taken) > 6*time.Hour {
		return nil, nil
	}
	return &readings[i], nil
}

func modelProvider(id string) string {
	switch {
	case strings.HasPrefix(id, "claude"):
		return "claude"
	case strings.HasPrefix(id, "gpt"):
		return "codex"
	case strings.HasPrefix(id, "gemini"):
		return "gemini"
	}
	return ""
}
