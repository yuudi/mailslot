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
 rule_set_id TEXT NOT NULL REFERENCES rule_sets(id) ON DELETE CASCADE,
 message_id TEXT NOT NULL REFERENCES messages(id) ON DELETE CASCADE,
 version INTEGER NOT NULL,
 generation BLOB NOT NULL DEFAULT (randomblob(16)),
 action TEXT,
 mailbox_visible INTEGER,
 PRIMARY KEY(rule_set_id,message_id)
);
CREATE INDEX IF NOT EXISTS visibility_dirty ON visibility(rule_set_id,message_id) WHERE action IS NULL;
CREATE INDEX IF NOT EXISTS visibility_message ON visibility(message_id);
CREATE INDEX IF NOT EXISTS visibility_mailbox ON visibility(rule_set_id,version,message_id) WHERE mailbox_visible=1;
CREATE TRIGGER IF NOT EXISTS visibility_new_rule_set AFTER INSERT ON rule_sets BEGIN
 INSERT INTO visibility(rule_set_id,message_id,version) SELECT new.id,id,new.version FROM messages;
END;
CREATE TRIGGER IF NOT EXISTS visibility_edit_rule_set AFTER UPDATE ON rule_sets BEGIN
 UPDATE visibility SET version=new.version,action=NULL,mailbox_visible=NULL,generation=randomblob(16) WHERE rule_set_id=new.id;
END;
CREATE TRIGGER IF NOT EXISTS visibility_new_message AFTER INSERT ON messages BEGIN
 INSERT INTO visibility(rule_set_id,message_id,version) SELECT id,new.id,version FROM rule_sets;
END;
CREATE TRIGGER IF NOT EXISTS visibility_edit_message AFTER UPDATE ON messages BEGIN
 UPDATE visibility SET action=NULL,mailbox_visible=NULL,generation=randomblob(16) WHERE message_id=new.id;
END;
CREATE TRIGGER IF NOT EXISTS visibility_edit_mailbox AFTER UPDATE OF address,scope,start_utc ON mailboxes
 WHEN old.address<>new.address OR old.scope<>new.scope OR old.start_utc<>new.start_utc
BEGIN
 UPDATE visibility SET action=NULL,mailbox_visible=NULL,generation=randomblob(16) WHERE message_id IN (SELECT id FROM messages WHERE mailbox_id=new.id);
END;
INSERT OR IGNORE INTO visibility(rule_set_id,message_id,version) SELECT r.id,m.id,r.version FROM rule_sets r CROSS JOIN messages m;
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
	rows, err := db.QueryContext(ctx, `SELECT v.rule_set_id,v.generation,r.data,m.data,b.address,b.scope,b.start_utc
 FROM visibility v JOIN rule_sets r ON r.id=v.rule_set_id JOIN messages m ON m.id=v.message_id
 JOIN mailboxes b ON b.id=m.mailbox_id
 WHERE v.action IS NULL ORDER BY v.rule_set_id,v.message_id LIMIT 64`)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	type result struct {
		ruleSet, id, kind string
		mailboxVisible    int
		generation        []byte
	}
	var batch []result
	var ruleSet RuleSet
	for rows.Next() {
		var v result
		var ruleSetData, messageData []byte
		var m model.Message
		var b model.Mailbox
		if err = rows.Scan(&v.ruleSet, &v.generation, &ruleSetData, &messageData, &b.Address, &b.Scope, &b.StartUTC); err != nil {
			return 0, err
		}
		if ruleSet.ID != v.ruleSet {
			ruleSet = RuleSet{}
			if err = json.Unmarshal(ruleSetData, &ruleSet); err != nil {
				return 0, err
			}
			if err = ruleSet.compile(); err != nil {
				return 0, err
			}
		}
		if err = json.Unmarshal(messageData, &m); err != nil {
			return 0, err
		}
		b.ID = m.MailboxID
		v.id = m.ID
		action := ruleSet.decide(m, b, nil)
		v.kind = action.Kind
		if action.shows("mailbox") && model.InScope(b, m) {
			v.mailboxVisible = 1
		}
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
	stmt, err := tx.PrepareContext(ctx, "UPDATE visibility SET action=?,mailbox_visible=? WHERE rule_set_id=? AND message_id=? AND generation=?")
	if err != nil {
		return 0, err
	}
	defer stmt.Close()
	for _, v := range batch {
		if _, err = stmt.ExecContext(ctx, v.kind, v.mailboxVisible, v.ruleSet, v.id, v.generation); err != nil {
			return 0, err
		}
	}
	return len(batch), tx.Commit()
}
