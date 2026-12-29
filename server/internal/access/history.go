package access

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"

	"github.com/yuudi/mailslot/server/internal/model"
)

// A member is the last fingerprint sent to this client, valid for the
// half-open interval [first,last). Pending IDs are never considered sent.
const historySchema = `
CREATE TABLE IF NOT EXISTS streams(
 id TEXT PRIMARY KEY, token TEXT NOT NULL REFERENCES tokens(id) ON DELETE CASCADE,
 revision INTEGER NOT NULL, touched INTEGER NOT NULL
);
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
-- Immutable queues can be shared by all cursors replaying a page. IDs must
-- survive a message deletion so clients that saw it can receive a removal.
CREATE TABLE IF NOT EXISTS change_items(
 batch TEXT NOT NULL, pos INTEGER NOT NULL, message TEXT NOT NULL, created INTEGER NOT NULL,
 PRIMARY KEY(batch,pos)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS change_items_created ON change_items(created);
`

const cleanupHistory = `
DELETE FROM cursors WHERE ts<=unixepoch()-5184000;
DELETE FROM streams WHERE touched<=unixepoch()-5184000;
DELETE FROM members WHERE retired<=unixepoch()-5184000;
DELETE FROM change_items WHERE created<=unixepoch()-5184000;
UPDATE change_state SET floor=max(floor,coalesce(
 (SELECT max(seq) FROM message_changes WHERE changed_at<=unixepoch()-5184000),0));
DELETE FROM message_changes WHERE seq<=(SELECT floor FROM change_state);
`

type revision struct {
	Stream          string
	Number, Started int64
	Since           int64
	AfterSeq        *int64
	// While Batch is set, Seq is the upper bound of the in-progress
	// round. Only start scanning beyond it after draining that queue.
	Seq, RuleVersion, MailboxVersion int64
	Batch                            string
	Next                             int
	Snapshot                         bool
}

type checkpoint struct {
	revision
	initial, pending []string
	updates          map[string]string
	removed          []string
	upserts          []object
	minSeq           int64
}

func (s *Service) resume(ctx context.Context, p principal, cursor string) (checkpoint, error) {
	c := checkpoint{updates: map[string]string{}, removed: []string{}, upserts: []object{}}
	if cursor != "" {
		if err := s.load(ctx, p, "changes", cursor, &c.revision); err != nil {
			return c, err
		}
		c.minSeq = c.Seq
		if c.Started <= time.Now().Unix()-5184000 || c.Stream == "" {
			return c, expired
		}
	}
	return c, nil
}

// Only replay needs a copy of the historical membership. Normal pagination
// reads and updates individual members by (stream,message).
func (c *checkpoint) fork(ctx context.Context, tx *sql.Tx, token string, now int64) error {
	parent, number := c.Stream, c.Number
	c.Stream, c.Number = model.ID(), 0
	if _, err := tx.ExecContext(ctx, "INSERT INTO streams VALUES(?,?,0,?)", c.Stream, token, now); err != nil {
		return err
	}
	if parent == "" {
		if len(c.initial) == 0 {
			return nil
		}
		ids, _ := json.Marshal(c.initial)
		_, err := tx.ExecContext(ctx, "INSERT INTO stream_initial SELECT ?,value FROM json_each(?)", c.Stream, string(ids))
		return err
	}
	if c.AfterSeq != nil {
		if _, err := tx.ExecContext(ctx, "INSERT INTO stream_initial SELECT ?,message FROM stream_initial WHERE stream=?", c.Stream, parent); err != nil {
			return err
		}
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO members(stream,message,first,fingerprint)
 SELECT ?,message,0,fingerprint FROM members WHERE stream=? AND first<=? AND (last IS NULL OR last>?)`, c.Stream, parent, number, number)
	return err
}

func (s *Service) advance(ctx context.Context, p principal, c checkpoint) (string, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	now := time.Now().Unix()
	var head int64
	if c.Stream != "" {
		// Cleanup may have run between reading the log and committing this page.
		err = tx.QueryRowContext(ctx, `SELECT revision FROM streams
 WHERE token=? AND id=? AND (SELECT floor FROM change_state)<=?`, p.id, c.Stream, c.minSeq).Scan(&head)
		if err == sql.ErrNoRows {
			return "", expired
		}
		if err != nil {
			return "", err
		}
	}
	if c.Stream == "" || head != c.Number {
		if err := c.fork(ctx, tx, p.id, now); err != nil {
			return "", err
		}
	}
	c.Number++
	if _, err := tx.ExecContext(ctx, "UPDATE streams SET revision=?,touched=? WHERE id=?", c.Number, now, c.Stream); err != nil {
		return "", err
	}
	if len(c.pending) > 0 {
		c.Batch = model.ID()
		ids, _ := json.Marshal(c.pending)
		if _, err := tx.ExecContext(ctx, "INSERT INTO change_items SELECT ?,key,value,? FROM json_each(?)", c.Batch, now, string(ids)); err != nil {
			return "", err
		}
	}
	if len(c.updates)+len(c.removed) > 0 {
		updates, _ := json.Marshal(c.updates)
		removed, _ := json.Marshal(c.removed)
		if _, err := tx.ExecContext(ctx, `UPDATE members SET last=?,retired=?
 WHERE stream=? AND last IS NULL AND message IN (SELECT key FROM json_each(?) UNION ALL SELECT value FROM json_each(?))`,
			c.Number, now, c.Stream, string(updates), string(removed)); err != nil {
			return "", err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO members(stream,message,first,fingerprint)
 SELECT ?,key,?,value FROM json_each(?)`, c.Stream, c.Number, string(updates)); err != nil {
			return "", err
		}
	}
	id := model.ID()
	data, _ := json.Marshal(c.revision)
	if _, err := tx.ExecContext(ctx, "INSERT INTO cursors VALUES(?,?,?,'changes',?,?)", id, p.id, p.epoch, now, data); err != nil {
		return "", err
	}
	return id, tx.Commit()
}
