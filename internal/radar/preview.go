package radar

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"time"

	"github.com/grunclepug/radar/internal/source"
	"github.com/grunclepug/radar/internal/store"
)

// Preview replays the last days of every source against an empty store and
// writes the pings they would have caused. It posts nothing. T3 Code's model
// list is left out, because it only has today's state.
func (r *Radar) Preview(ctx context.Context, w io.Writer, days int) error {
	if days < 1 {
		return errors.New("preview needs at least one day")
	}
	end := r.now()
	start := end.AddDate(0, 0, -days)
	r.versions, _ = r.version(ctx)
	var items []source.Item
	for _, s := range r.sources {
		if s.Name == "t3-manifest" {
			continue
		}
		res, err := r.fetch(ctx, s, source.Validators{})
		if err != nil {
			fmt.Fprintf(w, "%s: %v\n", s.Label, err)
			if !errors.Is(err, source.ErrStale) {
				continue
			}
		}
		items = append(items, res.Items...)
	}
	slices.SortStableFunc(items, func(a, b source.Item) int { return a.Published.Compare(b.Published) })
	next := 0
	for t := start; !t.After(end); t = t.Add(time.Hour) {
		if err := r.store.Update(ctx, func(tx *store.Tx) error {
			for ; next < len(items) && !items[next].Published.After(t); next++ {
				if err := r.ingest(tx, items[next], t.Equal(start), t); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return err
		}
		if err := r.remind(ctx, t); err != nil {
			return err
		}
		waiting, err := r.store.Waiting(ctx, store.ChannelUrgent)
		if err != nil {
			return err
		}
		ids := make([]int64, len(waiting))
		for i, p := range waiting {
			ids[i] = p.ID
		}
		if err := r.store.MarkSent(ctx, ids, t); err != nil {
			return err
		}
	}
	pings, err := r.store.PingsSince(ctx, start.Add(time.Second))
	if err != nil {
		return err
	}
	at := map[int64]bool{}
	for _, p := range pings {
		at[p.Created.Unix()] = true
		it, err := r.store.Item(ctx, p.ItemID)
		if err != nil {
			return err
		}
		fmt.Fprintf(w, "%s  %-6s  %s\n%27s%s\n", p.Created.In(r.cfg.Location).Format("2006-01-02 15:04"), p.Type, p.Title, "", it.URL)
	}
	fmt.Fprintf(w, "\n%d pings in %d messages over %d days: about %.1f messages a week, before quiet hours join some\n",
		len(pings), len(at), days, float64(len(at))/float64(days)*7)
	return nil
}
