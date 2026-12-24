package radar

import (
	"context"
	"fmt"
	"io"
	"maps"
	"slices"
	"text/tabwriter"
	"time"

	"github.com/grunclepug/radar/internal/discord"
)

// Status writes the state of the sources, the pings and the digest.
func (r *Radar) Status(ctx context.Context, w io.Writer) error {
	now := r.now()
	stamp := func(t time.Time) string {
		if t.IsZero() {
			return "never"
		}
		return t.In(r.cfg.Location).Format("2006-01-02 15:04")
	}
	health, err := r.store.Sources(ctx)
	if err != nil {
		return err
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "SOURCE\tLAST READ\tSTATE")
	for _, name := range slices.Sorted(maps.Keys(health)) {
		h, state := health[name], "ok"
		if h.Fails > 0 {
			state = fmt.Sprintf("failing since %s: %s", stamp(h.FailingSince), h.LastError)
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\n", name, stamp(h.OK), state)
	}
	fmt.Fprintln(tw, "\nPING\tSENT\tTITLE")
	pings, err := r.store.PingsSince(ctx, now.AddDate(0, 0, -7))
	if err != nil {
		return err
	}
	for _, p := range pings {
		sent := "waiting"
		switch {
		case !p.Sent.IsZero():
			sent = stamp(p.Sent)
		case !p.Dropped.IsZero():
			sent = "over by then"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\n", stamp(p.Created), sent, p.Title)
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	d, ok, err := r.store.LastDigest(ctx, "", "posted", "skipped")
	if err != nil {
		return err
	}
	if ok {
		fmt.Fprintf(w, "\nLast digest: %s, %s %s\n", d.Kind, d.Status, stamp(d.Closed))
	} else {
		fmt.Fprintln(w, "\nNo digest yet")
	}
	return nil
}

// TestMessage is a post that says it is a test.
func TestMessage(host, mention string, silent bool) discord.Message {
	return discord.Message{Mention: mention, Silent: silent, Embeds: []discord.Embed{{
		Title: "Test from radar", Description: "radar on " + host + " can post here. Nothing happened.", Color: colorNotice,
	}}}
}
