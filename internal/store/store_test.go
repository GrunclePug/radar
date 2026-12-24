package store

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/grunclepug/radar/internal/source"
)

func open(t *testing.T, path string) *Store {
	t.Helper()
	s, err := Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func put(t *testing.T, s *Store, it Item) (got Item, added bool) {
	t.Helper()
	if err := s.Update(context.Background(), func(tx *Tx) (err error) {
		got, added, err = tx.PutItem(it)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return got, added
}

func TestPutItemMerges(t *testing.T) {
	s := open(t, filepath.Join(t.TempDir(), "radar.db"))
	at := time.Unix(1000, 0).UTC()
	first := Item{Item: source.Item{Key: "reset:codex:1", Source: "a", Kind: source.Reset, Provider: "codex", Subtype: "regular", Title: "A", Published: at}, Seen: at, Level: Urgent}
	if _, added := put(t, s, first); !added {
		t.Fatal("not added")
	}
	// Another source fills gaps, and one that knows the audience decides.
	other := first
	other.Source, other.Title, other.Body, other.Deadline = "b", "B", "text", at.Add(time.Hour)
	got, added := put(t, s, other)
	if added || got.Source != "a" || got.Title != "A" || got.Body != "text" || !got.Deadline.Equal(at.Add(time.Hour)) || got.Level != Urgent {
		t.Errorf("merged: %+v", got)
	}
	other.Deadline = at.Add(2 * time.Hour)
	if got, _ = put(t, s, other); !got.Deadline.Equal(other.Deadline) {
		t.Errorf("a corrected deadline: %+v", got)
	}
	other.Scope, other.Level, other.Reason = "Business", Drop, "other plans"
	if got, _ = put(t, s, other); got.Level != Drop {
		t.Errorf("scope: %+v", got)
	}
	other.Key, other.Scope, other.Offers = "reset:codex:2", "", []source.Offer{{Scope: "Business"}}
	first.Key = other.Key
	put(t, s, first)
	if got, _ = put(t, s, other); got.Level != Drop {
		t.Errorf("offers: %+v", got)
	}
	// Without the other's word, its own source may lift what it dropped.
	own := first
	own.Key, own.Level, own.Reason = "reset:codex:3", Drop, "other plans"
	put(t, s, own)
	own.Level, own.Reason = Urgent, ""
	if got, _ = put(t, s, own); got.Level != Urgent {
		t.Errorf("lifted: %+v", got)
	}
	first.Key = "reset:codex:1"
	// Its own source may correct it, without losing what the other knew.
	first.Title = "A2"
	if got, _ = put(t, s, first); got.Title != "A2" || got.Deadline.IsZero() {
		t.Errorf("corrected: %+v", got)
	}
}

func TestCopyLeavesTheOriginal(t *testing.T) {
	ctx, dir := context.Background(), filepath.Join(t.TempDir(), "with space")
	s := open(t, filepath.Join(dir, "radar.db"))
	if err := s.Update(ctx, func(tx *Tx) error { return tx.SetState("k", "v") }); err != nil {
		t.Fatal(err)
	}
	if err := Copy(ctx, filepath.Join(dir, "radar.db"), filepath.Join(dir, "copy.db")); err != nil {
		t.Fatal(err)
	}
	c := open(t, filepath.Join(dir, "copy.db"))
	if v, err := c.State(ctx, "k"); err != nil || v != "v" {
		t.Errorf("%q, %v", v, err)
	}
}

func TestNewerDatabaseIsRefused(t *testing.T) {
	path := filepath.Join(t.TempDir(), "radar.db")
	s := open(t, path)
	if _, err := s.db.Exec("PRAGMA user_version = 99"); err != nil {
		t.Fatal(err)
	}
	s.Close()
	if s, err := Open(context.Background(), path); err == nil {
		s.Close()
		t.Error("opened a database from a newer version")
	}
}
