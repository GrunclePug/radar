// Package store keeps what radar has seen, posted and measured in SQLite.
package store

import (
	"cmp"
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/grunclepug/radar/internal/source"
	_ "modernc.org/sqlite"
)

//go:embed migrations/*.sql
var migrations embed.FS

type Level string

const (
	Urgent Level = "urgent"
	Daily  Level = "daily"
	Weekly Level = "weekly"
	Drop   Level = "drop"
)

// Item is a stored piece of news.
type Item struct {
	source.Item
	ID       int64
	Seen     time.Time
	Level    Level
	Reason   string
	Seeded   bool
	LeaderID int64 // the item this one follows up
	DigestID int64

	levelFrom string // the source whose report decided the level
}

// Ends is when the item stops being of use. A promise's deadline is when it is
// expected instead.
func (it Item) Ends() time.Time {
	if it.Kind == source.Promise {
		return time.Time{}
	}
	return it.Deadline
}

const (
	ChannelUrgent = "urgent"
	ChannelDigest = "digest"
)

type PingType string

const (
	PingNew    PingType = "new"
	PingExpiry PingType = "expiry"
	PingSignIn PingType = "signin"
	PingNotice PingType = "notice"
)

// Ping is a post waiting for Discord, or one it has accepted.
type Ping struct {
	ID       int64
	Key      string
	Channel  string
	Type     PingType
	ItemID   int64
	Provider string
	Title    string
	Body     string
	Action   string
	Deadline time.Time
	Created  time.Time
	Sent     time.Time
	Dropped  time.Time // it was no longer true when it could be sent
}

// Reading is one usage window at one moment.
type Reading struct {
	Provider string
	Window   string
	Used     float64
	Resets   time.Time
	Taken    time.Time
}

// Health is how reading one source has gone.
type Health struct {
	Name         string
	Validators   source.Validators
	Next         time.Time
	OK           time.Time
	FailingSince time.Time
	Fails        int
	Reported     time.Time
	LastError    string
}

type Digest struct {
	ID        int64
	Kind      string
	Status    string
	ThroughID int64
	Opened    time.Time
	Closed    time.Time
	Note      string
}

type Store struct{ db *sql.DB }

// Open opens the database at path, creating and migrating it as needed.
func Open(ctx context.Context, path string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	dsn := "file:" + (&url.URL{Path: path}).EscapedPath() +
		"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(10000)&_pragma=synchronous(NORMAL)&_pragma=foreign_keys(ON)&_txlock=immediate"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	s := &Store{db: db}
	if err := s.migrate(ctx); err != nil {
		db.Close()
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	return s, nil
}

func (s *Store) Close() error { return s.db.Close() }

func (s *Store) migrate(ctx context.Context) error {
	names, err := fs.Glob(migrations, "migrations/*.sql")
	if err != nil {
		return err
	}
	var version int
	if err := s.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	if version > len(names) {
		return fmt.Errorf("database version %d is newer than this radar", version)
	}
	for i := version; i < len(names); i++ {
		script, err := migrations.ReadFile(names[i])
		if err != nil {
			return err
		}
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, string(script)+fmt.Sprintf("\nPRAGMA user_version = %d;", i+1))
		if err != nil {
			tx.Rollback()
			return fmt.Errorf("%s: %w", names[i], err)
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}

// Copy writes a consistent copy of the database at from to a new file. It
// leaves the original as it is, unmigrated.
func Copy(ctx context.Context, from, to string) error {
	db, err := sql.Open("sqlite", "file:"+(&url.URL{Path: from}).EscapedPath()+"?mode=ro&_pragma=busy_timeout(10000)")
	if err != nil {
		return err
	}
	defer db.Close()
	if _, err := db.ExecContext(ctx, "VACUUM INTO ?", to); err != nil {
		return fmt.Errorf("copy %s: %w", from, err)
	}
	return nil
}

// Tx is one write transaction.
type Tx struct {
	ctx context.Context
	tx  *sql.Tx
}

// Update runs fn in a transaction and commits it unless fn fails.
func (s *Store) Update(ctx context.Context, fn func(*Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := fn(&Tx{ctx, tx}); err != nil {
		return err
	}
	return tx.Commit()
}

func unix(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.Unix()
}

func at(n int64) time.Time {
	if n == 0 {
		return time.Time{}
	}
	return time.Unix(n, 0).UTC()
}

func null(id int64) sql.NullInt64 { return sql.NullInt64{Int64: id, Valid: id != 0} }

const itemColumns = `id, key, source, kind, provider, subtype, title, url, body, action, published_at, seen_at,
	deadline, level, reason, level_from, seeded, leader_id, digest_id`

func scanItem(row interface{ Scan(...any) error }) (Item, error) {
	var it Item
	var published, seen, deadline int64
	var leader, digest sql.NullInt64
	err := row.Scan(&it.ID, &it.Key, &it.Source, &it.Kind, &it.Provider, &it.Subtype, &it.Title, &it.URL, &it.Body,
		&it.Action, &published, &seen, &deadline, &it.Level, &it.Reason, &it.levelFrom, &it.Seeded, &leader, &digest)
	it.Published, it.Seen, it.Deadline = at(published), at(seen), at(deadline)
	it.LeaderID, it.DigestID = leader.Int64, digest.Int64
	return it, err
}

// PutItem stores it, or updates the item with the same key. Another source
// reporting known news only fills in what was missing. It returns the stored
// item and whether it is new.
func (t *Tx) PutItem(it Item) (Item, bool, error) {
	old, err := scanItem(t.tx.QueryRowContext(t.ctx, "SELECT "+itemColumns+" FROM items WHERE key = ?", it.Key))
	if errors.Is(err, sql.ErrNoRows) {
		res, err := t.tx.ExecContext(t.ctx, `INSERT INTO items (key, source, kind, provider, subtype, title, url, body,
			action, published_at, seen_at, deadline, level, reason, level_from, seeded, leader_id)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			it.Key, it.Source, it.Kind, it.Provider, it.Subtype, it.Title, it.URL, it.Body, it.Action,
			unix(it.Published), unix(it.Seen), unix(it.Deadline), it.Level, it.Reason, it.Source, it.Seeded, null(it.LeaderID))
		if err != nil {
			return it, false, err
		}
		it.ID, err = res.LastInsertId()
		return it, true, err
	}
	if err != nil {
		return it, false, err
	}
	merged, own := old, old.Source == it.Source
	// Whoever reported it first may correct it, but what it leaves out may
	// have come from another source. Only one tracker knows terms and deadlines.
	if it.Body != "" && (own || old.Body == "") {
		merged.Body = it.Body
	}
	merged.Action = cmp.Or(it.Action, old.Action)
	if !it.Deadline.IsZero() {
		merged.Deadline = it.Deadline
	}
	if own {
		merged.Subtype, merged.Title, merged.URL = it.Subtype, it.Title, it.URL
	}
	// Of two trackers, the one that knows who a reset is for decides.
	scoped := it.Scope != "" || len(it.Offers) > 0
	if scoped || it.Source == old.levelFrom {
		merged.Level, merged.Reason, merged.levelFrom = it.Level, it.Reason, it.Source
	}
	if merged.Subtype == old.Subtype && merged.Title == old.Title && merged.URL == old.URL && merged.Body == old.Body &&
		merged.Action == old.Action && unix(merged.Deadline) == unix(old.Deadline) && merged.Level == old.Level &&
		merged.Reason == old.Reason && merged.levelFrom == old.levelFrom {
		return old, false, nil
	}
	_, err = t.tx.ExecContext(t.ctx, `UPDATE items SET subtype = ?, title = ?, url = ?, body = ?, action = ?,
		deadline = ?, level = ?, reason = ?, level_from = ? WHERE id = ?`,
		merged.Subtype, merged.Title, merged.URL, merged.Body, merged.Action,
		unix(merged.Deadline), merged.Level, merged.Reason, merged.levelFrom, merged.ID)
	return merged, false, err
}

// HasItem reports whether an item with this key is stored.
func (t *Tx) HasItem(key string) (bool, error) {
	var n int
	err := t.tx.QueryRowContext(t.ctx, "SELECT COUNT(*) FROM items WHERE key = ?", key).Scan(&n)
	return n > 0, err
}

// ResetsNear returns the stored urgent resets of the same type within window
// of it, any of which it may follow up.
func (t *Tx) ResetsNear(it Item, window time.Duration) ([]Item, error) {
	return query(t.ctx, t.tx, scanItem, "SELECT "+itemColumns+` FROM items
		WHERE kind = ? AND provider = ? AND subtype = ? AND level = ? AND leader_id IS NULL AND key != ?
		AND published_at BETWEEN ? AND ? ORDER BY published_at`,
		source.Reset, it.Provider, it.Subtype, Urgent, it.Key,
		unix(it.Published.Add(-window)), unix(it.Published.Add(window)))
}

// CloseMissing marks the items whose key starts with prefix and isn't in keep
// as gone, such as saved resets that were used.
func (t *Tx) CloseMissing(prefix string, keep []string, now time.Time) error {
	args := []any{unix(now), len(prefix), prefix}
	for _, k := range keep {
		args = append(args, k)
	}
	_, err := t.tx.ExecContext(t.ctx, `UPDATE items SET gone_at = ? WHERE gone_at IS NULL AND substr(key, 1, ?) = ?
		AND key NOT IN (`+strings.TrimSuffix(strings.Repeat("?,", len(keep)), ",")+")", args...)
	return err
}

// AddPing queues p unless one with its key exists.
func (t *Tx) AddPing(p Ping) error {
	_, err := t.tx.ExecContext(t.ctx, `INSERT INTO pings (key, channel, type, item_id, provider, title, body, action,
		deadline, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT(key) DO NOTHING`,
		p.Key, p.Channel, p.Type, null(p.ItemID), p.Provider, p.Title, p.Body, p.Action, unix(p.Deadline), unix(p.Created))
	return err
}

func (t *Tx) PutReading(r Reading) error {
	_, err := t.tx.ExecContext(t.ctx, "INSERT INTO readings (provider, window, used, resets_at, taken_at) VALUES (?, ?, ?, ?, ?)",
		r.Provider, r.Window, r.Used, unix(r.Resets), unix(r.Taken))
	return err
}

func (t *Tx) PruneReadings(before time.Time) error {
	_, err := t.tx.ExecContext(t.ctx, "DELETE FROM readings WHERE taken_at < ?", unix(before))
	return err
}

func (t *Tx) PutHealth(h Health) error {
	_, err := t.tx.ExecContext(t.ctx, `INSERT OR REPLACE INTO sources (name, etag, last_modified, next_at, ok_at,
		failing_since, fails, reported_at, last_error) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		h.Name, h.Validators.ETag, h.Validators.LastModified, unix(h.Next), unix(h.OK),
		unix(h.FailingSince), h.Fails, unix(h.Reported), h.LastError)
	return err
}

func (t *Tx) SetState(key, value string) error {
	_, err := t.tx.ExecContext(t.ctx, "INSERT OR REPLACE INTO state (key, value) VALUES (?, ?)", key, value)
	return err
}

// OpenDigest opens a digest covering every item stored so far. Older ones
// left open are dropped after a day.
func (t *Tx) OpenDigest(kind string, now time.Time) (Digest, error) {
	if _, err := t.tx.ExecContext(t.ctx, "DELETE FROM digests WHERE status = 'open' AND opened_at < ?",
		unix(now.AddDate(0, 0, -1))); err != nil {
		return Digest{}, err
	}
	d := Digest{Kind: kind, Status: "open", Opened: now}
	if err := t.tx.QueryRowContext(t.ctx, "SELECT COALESCE(MAX(id), 0) FROM items").Scan(&d.ThroughID); err != nil {
		return d, err
	}
	res, err := t.tx.ExecContext(t.ctx, "INSERT INTO digests (kind, status, through_id, opened_at) VALUES (?, 'open', ?, ?)",
		kind, d.ThroughID, unix(now))
	if err != nil {
		return d, err
	}
	d.ID, err = res.LastInsertId()
	return d, err
}

// CloseDigest marks d posted or skipped, and the items it was shown as covered.
// Other open digests were shown some of the same items, so they are void.
func (t *Tx) CloseDigest(d Digest, status, note string, now time.Time) error {
	if _, err := t.tx.ExecContext(t.ctx, "UPDATE digests SET status = ?, note = ?, closed_at = ? WHERE id = ?",
		status, note, unix(now), d.ID); err != nil {
		return err
	}
	if _, err := t.tx.ExecContext(t.ctx, "DELETE FROM digests WHERE status = 'open'"); err != nil {
		return err
	}
	_, err := t.tx.ExecContext(t.ctx, "UPDATE items SET digest_id = ? WHERE digest_id IS NULL AND id <= ?", d.ID, d.ThroughID)
	return err
}

func (s *Store) MarkSent(ctx context.Context, ids []int64, now time.Time) error {
	return s.markPings(ctx, "sent_at", ids, now)
}

func (s *Store) MarkDropped(ctx context.Context, ids []int64, now time.Time) error {
	return s.markPings(ctx, "dropped_at", ids, now)
}

func (s *Store) markPings(ctx context.Context, column string, ids []int64, now time.Time) error {
	return s.Update(ctx, func(t *Tx) error {
		for _, id := range ids {
			if _, err := t.tx.ExecContext(ctx, "UPDATE pings SET "+column+" = ? WHERE id = ?", unix(now), id); err != nil {
				return err
			}
		}
		return nil
	})
}

type querier interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func query[T any](ctx context.Context, db querier, scan func(interface{ Scan(...any) error }) (T, error), q string, args ...any) ([]T, error) {
	rows, err := db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []T
	for rows.Next() {
		v, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

const pingColumns = `p.id, p.key, p.channel, p.type, p.item_id, p.provider, p.title, p.body, p.action, p.deadline,
	p.created_at, p.sent_at, p.dropped_at`

func scanPing(row interface{ Scan(...any) error }) (Ping, error) {
	var p Ping
	var item, sent, dropped sql.NullInt64
	var deadline, created int64
	err := row.Scan(&p.ID, &p.Key, &p.Channel, &p.Type, &item, &p.Provider, &p.Title, &p.Body, &p.Action, &deadline, &created, &sent, &dropped)
	p.ItemID, p.Deadline, p.Created = item.Int64, at(deadline), at(created)
	p.Sent, p.Dropped = at(sent.Int64), at(dropped.Int64)
	return p, err
}

// Waiting returns the pings that haven't been sent, oldest first.
func (s *Store) Waiting(ctx context.Context, channel string) ([]Ping, error) {
	return query(ctx, s.db, scanPing, "SELECT "+pingColumns+` FROM pings p WHERE channel = ? AND sent_at IS NULL
		AND dropped_at IS NULL ORDER BY id`, channel)
}

// PingsSince returns every urgent ping created since from.
func (s *Store) PingsSince(ctx context.Context, from time.Time) ([]Ping, error) {
	return query(ctx, s.db, scanPing, "SELECT "+pingColumns+" FROM pings p WHERE channel = ? AND created_at >= ? ORDER BY created_at, id",
		ChannelUrgent, unix(from))
}

// Item returns one item by ID. Without a deadline of its own, it has the first
// of its follow-ups'.
func (s *Store) Item(ctx context.Context, id int64) (Item, error) {
	it, err := scanItem(s.db.QueryRowContext(ctx, "SELECT "+itemColumns+" FROM items WHERE id = ?", id))
	if err != nil || !it.Deadline.IsZero() {
		return it, err
	}
	var deadline int64
	err = s.db.QueryRowContext(ctx, `SELECT COALESCE(MIN(deadline), 0) FROM items
		WHERE leader_id = ? AND level = ? AND deadline > 0 AND gone_at IS NULL`, id, Urgent).Scan(&deadline)
	it.Deadline = at(deadline)
	return it, err
}

// A reset and its follow-ups are one group. group selects the IDs of the group
// that item i is in, and used holds when saved resets in it were on my account
// and none is left.
const (
	group = "SELECT g.id FROM items g WHERE COALESCE(g.leader_id, g.id) = COALESCE(i.leader_id, i.id)"
	used  = "EXISTS (" + group + " AND g.gone_at IS NOT NULL) AND NOT EXISTS (" + group + " AND g.gone_at IS NULL AND g.key LIKE 'credit:%')"
)

// Used reports whether the saved reset an item is about was used.
func (s *Store) Used(ctx context.Context, id int64) (bool, error) {
	var yes bool
	err := s.db.QueryRowContext(ctx, "SELECT "+used+" FROM items i WHERE i.id = ?", id).Scan(&yes)
	return yes, err
}

// Expiring returns offers for me that end within before of now and were not
// used. It leaves out groups that were pinged that close to their end, or less
// than recent ago. Ends in a group may be up to two hours apart, as each
// follow-up's is within an hour of its leader's.
func (s *Store) Expiring(ctx context.Context, now time.Time, before, recent time.Duration) ([]Item, error) {
	return query(ctx, s.db, scanItem, "SELECT "+itemColumns+` FROM items i WHERE level = ? AND kind != ?
		AND gone_at IS NULL AND NOT (`+used+`) AND deadline > ? AND deadline <= ?
		AND NOT EXISTS (SELECT 1 FROM pings p WHERE p.dropped_at IS NULL AND p.item_id IN (`+group+`)
			AND COALESCE(p.sent_at, ?) > MIN(?, i.deadline - ?))
		ORDER BY deadline`,
		Urgent, source.Promise, unix(now), unix(now.Add(before)), unix(now), unix(now.Add(-recent)), int64((before + 2*time.Hour).Seconds()))
}

// Fresh returns the items a digest up to through should consider: new ones that
// no digest has covered.
func (s *Store) Fresh(ctx context.Context, through int64) ([]Item, error) {
	return query(ctx, s.db, scanItem, "SELECT "+itemColumns+` FROM items WHERE digest_id IS NULL AND id <= ? AND seeded = 0
		ORDER BY published_at`, through)
}

// Between returns every item stored after the one with ID after, up to
// through, whether or not a digest covered it.
func (s *Store) Between(ctx context.Context, after, through int64) ([]Item, error) {
	return query(ctx, s.db, scanItem, "SELECT "+itemColumns+` FROM items WHERE id > ? AND id <= ? AND seeded = 0
		ORDER BY published_at`, after, through)
}

// Told returns the IDs of the items that were pinged, or will be when quiet
// hours end.
func (s *Store) Told(ctx context.Context) (map[int64]bool, error) {
	ids, err := query(ctx, s.db, func(row interface{ Scan(...any) error }) (id int64, err error) {
		return id, row.Scan(&id)
	}, "SELECT DISTINCT item_id FROM pings WHERE item_id IS NOT NULL AND dropped_at IS NULL")
	out := make(map[int64]bool, len(ids))
	for _, id := range ids {
		out[id] = true
	}
	return out, err
}

// HasURL reports whether a collected item has this address.
func (s *Store) HasURL(ctx context.Context, url string) (bool, error) {
	var n int
	err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM items WHERE url = ? AND url != ''", url).Scan(&n)
	return n > 0, err
}

// Latest returns the newest reading per window for provider taken up to when.
func (s *Store) Latest(ctx context.Context, provider string, when time.Time) ([]Reading, error) {
	return query(ctx, s.db, func(row interface{ Scan(...any) error }) (Reading, error) {
		var r Reading
		var resets, taken int64
		err := row.Scan(&r.Provider, &r.Window, &r.Used, &resets, &taken)
		r.Resets, r.Taken = at(resets), at(taken)
		return r, err
	}, `SELECT provider, window, used, resets_at, taken_at FROM readings r WHERE provider = ? AND taken_at = (
			SELECT MAX(taken_at) FROM readings WHERE provider = r.provider AND taken_at <= ?)
		ORDER BY window`, provider, unix(when))
}

// Sources returns the health of every source that was tried, by name.
func (s *Store) Sources(ctx context.Context) (map[string]Health, error) {
	list, err := query(ctx, s.db, func(row interface{ Scan(...any) error }) (Health, error) {
		var h Health
		var next, ok, since, reported int64
		err := row.Scan(&h.Name, &h.Validators.ETag, &h.Validators.LastModified, &next, &ok, &since, &h.Fails, &reported, &h.LastError)
		h.Next, h.OK, h.FailingSince, h.Reported = at(next), at(ok), at(since), at(reported)
		return h, err
	}, "SELECT name, etag, last_modified, next_at, ok_at, failing_since, fails, reported_at, last_error FROM sources")
	out := make(map[string]Health, len(list))
	for _, h := range list {
		out[h.Name] = h
	}
	return out, err
}

// State returns a stored value, or "" if there is none.
func (s *Store) State(ctx context.Context, key string) (string, error) {
	var v string
	err := s.db.QueryRowContext(ctx, "SELECT value FROM state WHERE key = ?", key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return v, err
}

// OpenDigest returns the open digest with this ID.
func (s *Store) OpenDigest(ctx context.Context, id int64) (Digest, bool, error) {
	return s.digest(ctx, "id = ? AND status = 'open'", id)
}

// LastDigest returns the newest digest matching the kind ("" for any) and one
// of the statuses.
func (s *Store) LastDigest(ctx context.Context, kind string, statuses ...string) (Digest, bool, error) {
	args := []any{kind, kind}
	for _, st := range statuses {
		args = append(args, st)
	}
	return s.digest(ctx, "(? = '' OR kind = ?) AND status IN ("+strings.TrimSuffix(strings.Repeat("?,", len(statuses)), ",")+")", args...)
}

func (s *Store) digest(ctx context.Context, where string, args ...any) (Digest, bool, error) {
	var d Digest
	var opened int64
	var closed sql.NullInt64
	err := s.db.QueryRowContext(ctx, `SELECT id, kind, status, through_id, opened_at, closed_at, note FROM digests
		WHERE `+where+" ORDER BY id DESC LIMIT 1", args...).
		Scan(&d.ID, &d.Kind, &d.Status, &d.ThroughID, &opened, &closed, &d.Note)
	if errors.Is(err, sql.ErrNoRows) {
		return d, false, nil
	}
	d.Opened, d.Closed = at(opened), at(closed.Int64)
	return d, err == nil, err
}
