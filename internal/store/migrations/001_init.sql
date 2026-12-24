CREATE TABLE digests (
    id         INTEGER PRIMARY KEY AUTOINCREMENT, -- never used twice, even after a deletion
    kind       TEXT NOT NULL,             -- daily, weekly
    status     TEXT NOT NULL,             -- open, posted, skipped
    through_id INTEGER NOT NULL,          -- last item it was shown
    opened_at  INTEGER NOT NULL,
    closed_at  INTEGER,
    note       TEXT NOT NULL DEFAULT ''   -- message ID, or why it was skipped
);

CREATE TABLE items (
    id           INTEGER PRIMARY KEY,
    key          TEXT NOT NULL UNIQUE,    -- the same news from two sources shares a key
    source       TEXT NOT NULL,
    kind         TEXT NOT NULL,
    provider     TEXT NOT NULL,
    subtype      TEXT NOT NULL,
    title        TEXT NOT NULL,
    url          TEXT NOT NULL,
    body         TEXT NOT NULL,
    action       TEXT NOT NULL,
    published_at INTEGER NOT NULL,
    seen_at      INTEGER NOT NULL,
    deadline     INTEGER NOT NULL DEFAULT 0,
    level        TEXT NOT NULL,           -- urgent, daily, weekly, drop
    reason       TEXT NOT NULL,           -- why it was dropped
    level_from   TEXT NOT NULL,           -- the source whose report decided the level
    seeded       INTEGER NOT NULL,        -- already out when its source was first read
    leader_id    INTEGER REFERENCES items(id), -- the item this one follows up
    gone_at      INTEGER,                 -- a saved reset that was used
    digest_id    INTEGER REFERENCES digests(id)
);
CREATE INDEX items_url ON items(url);
CREATE INDEX items_seen ON items(seen_at);
CREATE INDEX items_kind ON items(kind, provider, published_at);

-- Outbox: a post stays here until Discord accepted it.
CREATE TABLE pings (
    id         INTEGER PRIMARY KEY,
    key        TEXT NOT NULL UNIQUE,
    channel    TEXT NOT NULL,             -- urgent, digest
    type       TEXT NOT NULL,             -- new, expiry, signin, notice
    item_id    INTEGER REFERENCES items(id),
    provider   TEXT NOT NULL,
    title      TEXT NOT NULL,
    body       TEXT NOT NULL,
    action     TEXT NOT NULL,
    deadline   INTEGER NOT NULL DEFAULT 0,
    created_at INTEGER NOT NULL,
    sent_at    INTEGER,
    dropped_at INTEGER                    -- it was over, or no longer true, before it could be sent
);

CREATE TABLE readings (
    id        INTEGER PRIMARY KEY,
    provider  TEXT NOT NULL,
    window    TEXT NOT NULL,              -- 5h, week, or week:<model>
    used      REAL NOT NULL,              -- percent
    resets_at INTEGER NOT NULL DEFAULT 0,
    taken_at  INTEGER NOT NULL
);
CREATE INDEX readings_latest ON readings(provider, window, taken_at);

CREATE TABLE sources (
    name          TEXT PRIMARY KEY,
    etag          TEXT NOT NULL DEFAULT '',
    last_modified TEXT NOT NULL DEFAULT '',
    next_at       INTEGER NOT NULL DEFAULT 0,
    ok_at         INTEGER NOT NULL DEFAULT 0, -- 0: never read, so its next read is history
    failing_since INTEGER NOT NULL DEFAULT 0,
    fails         INTEGER NOT NULL DEFAULT 0,
    reported_at   INTEGER NOT NULL DEFAULT 0,
    last_error    TEXT NOT NULL DEFAULT ''
);

CREATE TABLE state (
    key   TEXT PRIMARY KEY,
    value TEXT NOT NULL
);
