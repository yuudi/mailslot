package access

import (
	"context"
	"database/sql"
	"encoding/json"
	"log/slog"
	"time"

	"github.com/yuudi/mailslot/server/internal/model"
)

// A NULL action means "evaluate now", never a permission grant. Updates
// invalidate cached decisions in the same transaction as the source edit.
// The random generation lets the worker compute regexes outside a write
// transaction and discard its results if a concurrent edit superseded them.
const visibilitySchema = `
CREATE TABLE IF NOT EXISTS visibility(
 role_id TEXT NOT NULL REFERENCES roles(id) ON DELETE CASCADE,
 message_id TEXT NOT NULL REFERENCES messages(id) ON DELETE CASCADE,
 version INTEGER NOT NULL,
 generation BLOB NOT NULL DEFAULT (randomblob(16)),
 action TEXT,
 PRIMARY KEY(role_id,message_id)
);
CREATE INDEX IF NOT EXISTS visibility_dirty ON visibility(role_id,message_id) WHERE action IS NULL;
CREATE INDEX IF NOT EXISTS visibility_message ON visibility(message_id);
CREATE TRIGGER IF NOT EXISTS visibility_new_role AFTER INSERT ON roles BEGIN
 INSERT INTO visibility(role_id,message_id,version) SELECT new.id,id,new.version FROM messages;
END;
CREATE TRIGGER IF NOT EXISTS visibility_edit_role AFTER UPDATE ON roles BEGIN
 UPDATE visibility SET version=new.version,action=NULL,generation=randomblob(16) WHERE role_id=new.id;
END;
CREATE TRIGGER IF NOT EXISTS visibility_new_message AFTER INSERT ON messages BEGIN
 INSERT INTO visibility(role_id,message_id,version) SELECT id,new.id,version FROM roles;
END;
CREATE TRIGGER IF NOT EXISTS visibility_edit_message AFTER UPDATE ON messages BEGIN
 UPDATE visibility SET action=NULL,generation=randomblob(16) WHERE message_id=new.id;
END;
CREATE TRIGGER IF NOT EXISTS visibility_edit_address AFTER UPDATE OF address ON mailboxes WHEN old.address<>new.address BEGIN
 UPDATE visibility SET action=NULL,generation=randomblob(16) WHERE message_id IN (SELECT id FROM messages WHERE mailbox_id=new.id);
END;
INSERT OR IGNORE INTO visibility(role_id,message_id,version)
 SELECT r.id,m.id,r.version FROM roles r CROSS JOIN messages m
 WHERE NOT EXISTS (SELECT 1 FROM metadata WHERE key='visibility_v1');
INSERT OR IGNORE INTO metadata(key,value) VALUES('visibility_v1',1);
`

func Run(ctx context.Context, db *sql.DB) {
	wait := time.NewTimer(0)
	defer wait.Stop()
	cleanup := time.NewTicker(time.Hour)
	defer cleanup.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-cleanup.C:
			if _, err := db.ExecContext(ctx, cleanupHistory+cleanupOAuth); err != nil && ctx.Err() == nil {
				slog.Warn("access cleanup failed")
			}
		case <-wait.C:
			n, err := indexBatch(ctx, db)
			delay := 5 * time.Second
			if err != nil && ctx.Err() == nil {
				slog.Warn("visibility update failed")
			} else if n > 0 {
				delay = 20 * time.Millisecond
			}
			wait.Reset(delay)
		}
	}
}

func indexBatch(ctx context.Context, db *sql.DB) (int, error) {
	rows, err := db.QueryContext(ctx, `SELECT v.role_id,v.generation,r.data,m.data,b.address
 FROM visibility v JOIN roles r ON r.id=v.role_id JOIN messages m ON m.id=v.message_id
 JOIN mailboxes b ON b.id=m.mailbox_id
 WHERE v.action IS NULL ORDER BY v.role_id,v.message_id LIMIT 64`)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	type result struct {
		role, id, kind string
		generation     []byte
	}
	var batch []result
	var role Role
	for rows.Next() {
		var v result
		var roleData, messageData []byte
		var m model.Message
		var b model.Mailbox
		if err = rows.Scan(&v.role, &v.generation, &roleData, &messageData, &b.Address); err != nil {
			return 0, err
		}
		if role.ID != v.role {
			role = Role{}
			if err = json.Unmarshal(roleData, &role); err != nil {
				return 0, err
			}
			if err = role.compile(); err != nil {
				return 0, err
			}
		}
		if err = json.Unmarshal(messageData, &m); err != nil {
			return 0, err
		}
		b.ID = m.MailboxID
		v.id = m.ID
		v.kind = role.decide(m, b, nil).Kind
		batch = append(batch, v)
	}
	if err = rows.Err(); err != nil || len(batch) == 0 {
		return 0, err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	stmt, err := tx.PrepareContext(ctx, "UPDATE visibility SET action=? WHERE role_id=? AND message_id=? AND generation=?")
	if err != nil {
		return 0, err
	}
	defer stmt.Close()
	for _, v := range batch {
		if _, err = stmt.ExecContext(ctx, v.kind, v.role, v.id, v.generation); err != nil {
			return 0, err
		}
	}
	return len(batch), tx.Commit()
}
