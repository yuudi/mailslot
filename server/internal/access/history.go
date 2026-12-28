package access

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"

	"github.com/yuudi/mailslot/server/internal/model"
)

// Each page increments a stream revision. A member occupies the half-open
// interval [first,last) and an empty fingerprint denotes a pending snapshot ID.
// This keeps successive pages linear in the size of a snapshot, rather than
// copying the entire set of IDs for every cursor.
const historySchema = `
-- Existing messages predate every count-based cursor. Only later inserts
-- need a sequence, which must not be reused after deleting the newest row.
CREATE TABLE IF NOT EXISTS message_arrivals(
 seq INTEGER PRIMARY KEY AUTOINCREMENT,
 message TEXT NOT NULL UNIQUE REFERENCES messages(id) ON DELETE CASCADE
);
CREATE TRIGGER IF NOT EXISTS record_arrival AFTER INSERT ON messages BEGIN
 INSERT INTO message_arrivals(message) VALUES(new.id);
END;
CREATE TABLE IF NOT EXISTS streams(
 id TEXT PRIMARY KEY, token TEXT NOT NULL REFERENCES tokens(id) ON DELETE CASCADE,
 revision INTEGER NOT NULL, touched INTEGER NOT NULL
);
-- Keep the initial selection independent of current visibility so restoring
-- access can restore a selected message without admitting skipped history.
CREATE TABLE IF NOT EXISTS stream_initial(
 stream TEXT NOT NULL REFERENCES streams(id) ON DELETE CASCADE,
 message TEXT NOT NULL,
 PRIMARY KEY(stream,message)
);
CREATE TABLE IF NOT EXISTS members(
 stream TEXT NOT NULL REFERENCES streams(id) ON DELETE CASCADE,
 message TEXT NOT NULL, first INTEGER NOT NULL, last INTEGER,
 retired INTEGER, fingerprint TEXT NOT NULL,
 PRIMARY KEY(stream,message,first)
);
CREATE INDEX IF NOT EXISTS members_retired ON members(retired) WHERE retired IS NOT NULL;
CREATE INDEX IF NOT EXISTS streams_touched ON streams(touched);
`

const cleanupHistory = `
DELETE FROM cursors WHERE ts<=unixepoch()-5184000;
DELETE FROM streams WHERE touched<=unixepoch()-5184000;
DELETE FROM members WHERE retired<=unixepoch()-5184000;
`

type revision struct {
	Stream   string
	Number   int64
	Started  int64
	Since    int64
	AfterSeq *int64
}
type checkpoint struct {
	revision
	members map[string]string
	updates map[string]string
	pending int
	removed []string
}

func (s *Service) resume(ctx context.Context, p principal, cursor string) (checkpoint, error) {
	c := checkpoint{members: map[string]string{}, updates: map[string]string{}}
	c.Started = time.Now().Unix()
	if cursor == "" {
		return c, nil
	}
	if e := s.load(ctx, p, "changes", cursor, &c.revision); e != nil {
		return c, e
	}
	if c.Started <= time.Now().Unix()-5184000 || c.Stream == "" {
		return c, expired
	}
	rows, e := s.db.QueryContext(ctx, `SELECT message,fingerprint FROM members
 WHERE stream=? AND first<=? AND (last IS NULL OR last>?)`, c.Stream, c.Number, c.Number)
	if e != nil {
		return c, e
	}
	defer rows.Close()
	for rows.Next() {
		var id, fp string
		if e = rows.Scan(&id, &fp); e != nil {
			return c, e
		}
		c.members[id] = fp
		if fp == "" {
			c.pending++
		}
	}
	return c, rows.Err()
}

func (s *Service) advance(ctx context.Context, p principal, c checkpoint) (string, error) {
	tx, e := s.db.BeginTx(ctx, nil)
	if e != nil {
		return "", e
	}
	defer tx.Rollback()
	now := time.Now().Unix()
	var head int64
	if c.Stream != "" {
		e = tx.QueryRowContext(ctx, "SELECT revision FROM streams WHERE token=? AND id=?", p.id, c.Stream).Scan(&head)
		if e == sql.ErrNoRows {
			return "", expired
		}
		if e != nil {
			return "", e
		}
	}
	parent := c.Stream
	if c.Stream == "" || head != c.Number {
		// Replaying an old cursor creates an independent branch. No previously
		// issued cursor can be invalidated or advanced by another reader.
		c.Stream = model.ID()
		c.Number = 1
		if _, e = tx.ExecContext(ctx, "INSERT INTO streams VALUES(?,?,?,?)", c.Stream, p.id, c.Number, now); e != nil {
			return "", e
		}
		for _, id := range c.removed {
			delete(c.members, id)
		}
		for id, fp := range c.updates {
			c.members[id] = fp
		}
		c.updates = c.members
	} else {
		c.Number++
		if _, e = tx.ExecContext(ctx, "UPDATE streams SET revision=?,touched=? WHERE id=?", c.Number, now, c.Stream); e != nil {
			return "", e
		}
		end, e := tx.PrepareContext(ctx, "UPDATE members SET last=?,retired=? WHERE stream=? AND message=? AND last IS NULL")
		if e != nil {
			return "", e
		}
		defer end.Close()
		for id := range c.updates {
			if _, e = end.ExecContext(ctx, c.Number, now, c.Stream, id); e != nil {
				return "", e
			}
		}
		for _, id := range c.removed {
			if _, e = end.ExecContext(ctx, c.Number, now, c.Stream, id); e != nil {
				return "", e
			}
		}
	}
	insert, e := tx.PrepareContext(ctx, "INSERT INTO members(stream,message,first,fingerprint) VALUES(?,?,?,?)")
	if e != nil {
		return "", e
	}
	defer insert.Close()
	for id, fp := range c.updates {
		if _, e = insert.ExecContext(ctx, c.Stream, id, c.Number, fp); e != nil {
			return "", e
		}
	}
	if c.AfterSeq != nil && c.Stream != parent {
		if parent == "" {
			_, e = tx.ExecContext(ctx, "INSERT INTO stream_initial SELECT stream,message FROM members WHERE stream=?", c.Stream)
		} else {
			_, e = tx.ExecContext(ctx, "INSERT INTO stream_initial SELECT ?,message FROM stream_initial WHERE stream=?", c.Stream, parent)
		}
		if e != nil {
			return "", e
		}
	}
	id := model.ID()
	data, _ := json.Marshal(c.revision)
	if _, e = tx.ExecContext(ctx, "INSERT INTO cursors VALUES(?,?,?,'changes',?,?)", id, p.id, p.epoch, now, data); e != nil {
		return "", e
	}
	return id, tx.Commit()
}
