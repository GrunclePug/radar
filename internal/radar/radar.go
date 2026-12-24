// Package radar decides what is worth saying, when, and says it.
package radar

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/grunclepug/radar/internal/config"
	"github.com/grunclepug/radar/internal/discord"
	"github.com/grunclepug/radar/internal/probe"
	"github.com/grunclepug/radar/internal/source"
	"github.com/grunclepug/radar/internal/store"
)

const (
	// Interval is how often the service looks for work.
	Interval = 5 * time.Minute

	probeEvery    = 30 * time.Minute
	versionsEvery = time.Hour

	// mergeWindow joins a reset's follow-up posts ("all done") to it. Separate
	// resets have been as little as 12 hours apart.
	mergeWindow = 6 * time.Hour
	// tooOld is when news a source only now lists stops being worth a ping.
	tooOld = 72 * time.Hour
	// forgetAfter is how far back releases and news are stored at all.
	forgetAfter = 30 * 24 * time.Hour
	// failingAfter is how long a source must fail before it is reported.
	failingAfter = 3 * time.Hour
	remindBefore = 24 * time.Hour
	keepReadings = 30 * 24 * time.Hour
)

// Poster posts to one channel.
type Poster interface {
	Post(context.Context, discord.Message) (string, error)
}

type Radar struct {
	cfg     config.Config
	store   *store.Store
	fetch   func(context.Context, source.Source, source.Validators) (source.Result, error)
	probe   func(context.Context, string, time.Time) (probe.Usage, error)
	version func(context.Context) (map[string]string, error)
	sources []source.Source
	urgent  Poster
	digest  Poster
	now     func() time.Time
	host    string

	versions map[string]string // installed tools, as last seen
	started  time.Time         // first cycle ever; what was out before is history
}

// New returns a Radar that reads the real sources and posts to the given
// channels.
func New(cfg config.Config, st *store.Store, version, host string, urgent, digest Poster) *Radar {
	clis := probe.CLIs{Dir: filepath.Dir(cfg.DB)}
	return &Radar{
		cfg: cfg, store: st, urgent: urgent, digest: digest, host: host,
		fetch: source.NewClient(version).Fetch, probe: clis.Usage, version: clis.Versions,
		sources: source.All(), now: time.Now, versions: map[string]string{},
	}
}

// Run cycles until ctx ends.
func (r *Radar) Run(ctx context.Context) error {
	tick := time.NewTicker(Interval)
	defer tick.Stop()
	for {
		if err := r.Cycle(ctx); err != nil && ctx.Err() == nil {
			slog.Error("cycle failed", "err", err)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
		}
	}
}

// Cycle reads everything that is due and posts what came of it.
func (r *Radar) Cycle(ctx context.Context) error {
	now := r.now()
	health, err := r.store.Sources(ctx)
	if err != nil {
		return err
	}
	if err := r.loadVersions(ctx); err != nil {
		return err
	}
	if err := r.loadStart(ctx, now); err != nil {
		return err
	}
	// Each step stands alone, so one failing doesn't hold up the others.
	errs := []error{r.readProbes(ctx, health, now), r.readSources(ctx, health, now)}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	errs = append(errs, r.remind(ctx, now), r.reportHealth(ctx, now), r.checkDigest(ctx, now), r.send(ctx, r.now()))
	return errors.Join(errs...)
}

func due(h store.Health, now time.Time) bool {
	return !h.Next.After(now.Add(30 * time.Second)) // the ticker isn't exact
}

func (r *Radar) loadVersions(ctx context.Context) error {
	v, err := r.store.State(ctx, "versions")
	if err != nil || v == "" {
		return err
	}
	return json.Unmarshal([]byte(v), &r.versions)
}

func (r *Radar) loadStart(ctx context.Context, now time.Time) error {
	v, err := r.store.State(ctx, "started")
	if err != nil {
		return err
	}
	if v == "" {
		r.started = now
		return r.store.Update(ctx, func(t *store.Tx) error { return t.SetState("started", now.UTC().Format(time.RFC3339)) })
	}
	if r.started, err = time.Parse(time.RFC3339, v); err != nil {
		return fmt.Errorf("state started: %w", err)
	}
	return nil
}

// history reports whether an item on a source's first read is old news. That
// read may come late, and then what came out since radar started is new.
func (r *Radar) history(it source.Item, now time.Time) bool {
	return !it.Published.After(r.started) || it.Published.After(now)
}

func probeName(provider string) string {
	return map[string]string{"claude": "claude", "codex": "codex", "gemini": "agy"}[provider] + " usage"
}

func (r *Radar) readProbes(ctx context.Context, health map[string]store.Health, now time.Time) error {
	var errs []error
	if h := health["versions"]; due(h, now) {
		h.Name = "versions"
		v, err := r.version(ctx)
		if err == nil {
			r.versions = v
		} else {
			maps.Copy(r.versions, v) // one that didn't answer is still installed
		}
		errs = append(errs, r.store.Update(ctx, func(t *store.Tx) error {
			b, _ := json.Marshal(r.versions)
			if err := t.SetState("versions", string(b)); err != nil {
				return err
			}
			return t.PutHealth(outcome(h, err, versionsEvery, now))
		}))
	}
	for _, p := range r.cfg.Probes {
		if p != "none" && due(health[probeName(p)], now) {
			errs = append(errs, r.readProbe(ctx, p, health[probeName(p)], now))
		}
	}
	return errors.Join(errs...)
}

func (r *Radar) readProbe(ctx context.Context, provider string, h store.Health, now time.Time) error {
	h.Name = probeName(provider)
	u, perr := r.probe(ctx, provider, now)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	first, before := h.OK.IsZero(), h.LastError
	h = outcome(h, perr, probeEvery, now)
	return r.store.Update(ctx, func(t *store.Tx) error {
		if err := t.PutHealth(h); err != nil {
			return err
		}
		if errors.Is(perr, probe.ErrSignedOut) && h.LastError == before { // once could be a token being renewed
			return t.AddPing(r.signedOut(provider, h.FailingSince, now))
		}
		if perr != nil {
			return nil
		}
		for _, w := range u.Windows {
			if err := t.PutReading(store.Reading{Provider: provider, Window: w.Name, Used: w.Used, Resets: w.Resets, Taken: now}); err != nil {
				return err
			}
		}
		if err := t.PruneReadings(now.Add(-keepReadings)); err != nil {
			return err
		}
		if !u.SignInEnds.IsZero() {
			if err := t.SetState("signin:"+provider, u.SignInEnds.UTC().Format(time.RFC3339)); err != nil {
				return err
			}
		}
		if !u.KnowsCredits {
			return nil
		}
		var keys []string
		for _, c := range u.Credits {
			it := source.Item{
				Key: "credit:" + provider + ":" + c.ID, Source: h.Name, Kind: source.Reset, Provider: provider,
				Subtype: "banked", Title: "Saved reset for " + source.ProviderName(provider),
				Body: "It is on your account now.", Published: c.Granted, Deadline: c.Expires,
			}
			keys = append(keys, it.Key)
			if err := r.ingest(t, it, first && r.history(it, now), now); err != nil {
				return err
			}
		}
		return t.CloseMissing("credit:"+provider+":", keys, now)
	})
}

// outcome updates a source's health after an attempt.
func outcome(h store.Health, err error, every time.Duration, now time.Time) store.Health {
	if err != nil {
		if h.Fails == 0 {
			h.FailingSince = now
		}
		h.Fails++
		if msg := source.Clip(err.Error(), 300); msg != h.LastError {
			slog.Warn("source failed", "source", h.Name, "err", msg)
			h.LastError = msg
		}
		h.Next = now.Add(min(every, 10*time.Minute))
		return h
	}
	h.OK, h.Next, h.Fails, h.LastError = now, now.Add(every), 0, ""
	if h.Reported.IsZero() {
		h.FailingSince = time.Time{} // otherwise reportHealth still needs it
	}
	return h
}

// readSources fetches in parallel and stores one source at a time.
func (r *Radar) readSources(ctx context.Context, health map[string]store.Health, now time.Time) error {
	type answer struct {
		source.Result
		err error
	}
	var todo []source.Source
	for _, s := range r.sources {
		if due(health[s.Name], now) {
			todo = append(todo, s)
		}
	}
	answers := make([]answer, len(todo))
	var wg sync.WaitGroup
	for i, s := range todo {
		wg.Go(func() {
			res, err := r.fetch(ctx, s, health[s.Name].Validators)
			answers[i] = answer{res, err}
		})
	}
	wg.Wait()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	var errs []error
	for i, s := range todo {
		a, h := answers[i], health[s.Name]
		h.Name = s.Name
		usable := a.err == nil || errors.Is(a.err, source.ErrStale)
		if a.err == nil {
			h.Validators = a.Validators
		}
		first := h.OK.IsZero()
		err := r.store.Update(ctx, func(t *store.Tx) error {
			if usable && !a.NotModified {
				slices.SortStableFunc(a.Items, func(a, b source.Item) int { return a.Published.Compare(b.Published) })
				for _, it := range a.Items {
					if err := r.ingest(t, it, first && r.history(it, now), now); err != nil {
						return fmt.Errorf("%s: %w", it.Key, err)
					}
				}
			}
			h := outcome(h, a.err, s.Every, now)
			if usable && a.err != nil {
				h.OK = now // it was read, so what it lists next is news
			}
			return t.PutHealth(h)
		})
		if err != nil {
			errs = append(errs, fmt.Errorf("store %s: %w", s.Name, err))
		}
	}
	return errors.Join(errs...)
}

// ingest stores one item and queues a ping if it deserves one. seeding is set
// on a source's first read, when all it lists is history.
func (r *Radar) ingest(t *store.Tx, it source.Item, seeding bool, now time.Time) error {
	if (it.Kind == source.News || it.Kind == source.Release || it.Kind == source.Prerelease) && now.Sub(it.Published) > forgetAfter {
		return nil
	}
	level, reason := r.classify(&it, now)
	row := store.Item{Item: it, Seen: now, Level: level, Reason: reason, Seeded: seeding}
	if it.Kind == source.Promise {
		landed, err := t.HasItem("reset:" + strings.TrimPrefix(it.Key, "promise:"))
		if err != nil || landed {
			return err
		}
	}
	known, err := t.HasItem(it.Key)
	if err != nil {
		return err
	}
	if !known && it.Kind == source.Reset && level == store.Urgent {
		near, err := t.ResetsNear(row, mergeWindow)
		if err != nil {
			return err
		}
		for _, leader := range near {
			// One that didn't ping can't stand in for one that should.
			silent := leader.Seeded && !usable(leader, now) && usable(row, now)
			// Two saved resets with different deadlines are two resets.
			same := it.Deadline.IsZero() || leader.Deadline.IsZero() || it.Deadline.Sub(leader.Deadline).Abs() < time.Hour
			if same && !silent {
				row.LeaderID = leader.ID
				break
			}
		}
	}
	got, _, err := t.PutItem(row)
	if err != nil || got.Level != store.Urgent || got.LeaderID != 0 {
		return err
	}
	if ends := got.Ends(); !ends.IsZero() && !ends.After(now) {
		return nil
	}
	if !usable(got, now) && (got.Seeded || now.Sub(got.Published) > tooOld) {
		return nil
	}
	return t.AddPing(store.Ping{
		Key: "new:" + got.Key, Channel: store.ChannelUrgent, Type: store.PingNew, ItemID: got.ID, Provider: got.Provider,
		Title: got.Title, Deadline: got.Deadline, Created: now,
	})
}

// usable reports whether an item is an offer that can still be used, which
// makes it worth a ping however old it is.
func usable(it store.Item, now time.Time) bool {
	switch it.Kind {
	case source.Reset, source.Policy, source.News:
		return it.Deadline.After(now) || it.Deadline.IsZero() && strings.HasPrefix(it.Key, "credit:")
	}
	return false
}
