package model

import (
	"database/sql"
	"database/sql/driver"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"modernc.org/sqlite"
)

// Use the same Unicode lowercasing as the final substring check in access.
func init() {
	sqlite.MustRegisterDeterministicScalarFunction("mailslot_lower", 1, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		switch value := args[0].(type) {
		case string:
			return strings.ToLower(value), nil
		case nil:
			return nil, nil
		default:
			return nil, errors.New("mailslot_lower requires text")
		}
	})
}

const searchContent = `concat_ws(char(10),data->>'subject',data->>'from',
 (SELECT group_concat(value,char(10)) FROM json_each(data,'$.to')),
 (SELECT group_concat(value,char(10)) FROM json_each(data,'$.cc')),
 data->>'text',(SELECT group_concat(value->>'name',char(10)) FROM json_each(data,'$.attachments')))`

const schema = `
CREATE TABLE IF NOT EXISTS metadata(key TEXT PRIMARY KEY, value BLOB NOT NULL);
CREATE TABLE IF NOT EXISTS mailboxes(
 id TEXT PRIMARY KEY,address TEXT NOT NULL,provider TEXT NOT NULL,
 host TEXT NOT NULL DEFAULT '',port INTEGER NOT NULL DEFAULT 993,username TEXT NOT NULL DEFAULT '',
 start_date TEXT NOT NULL DEFAULT '',start_utc INTEGER NOT NULL DEFAULT 0,
 scope TEXT NOT NULL DEFAULT 'all',status TEXT NOT NULL DEFAULT 'active',
 last_error TEXT NOT NULL DEFAULT '',last_success INTEGER NOT NULL DEFAULT 0,
 version INTEGER NOT NULL DEFAULT 1,complete INTEGER NOT NULL DEFAULT 0,
 identity TEXT NOT NULL DEFAULT '',interval INTEGER NOT NULL DEFAULT 3600,
 cooldown INTEGER NOT NULL DEFAULT 60,secret BLOB
);
CREATE TABLE IF NOT EXISTS messages(
 id TEXT PRIMARY KEY, mailbox_id TEXT NOT NULL REFERENCES mailboxes(id) ON DELETE CASCADE,
 remote_id TEXT NOT NULL, received_at INTEGER NOT NULL,data TEXT NOT NULL CHECK(json_valid(data)),
 UNIQUE(mailbox_id,remote_id)
);
CREATE INDEX IF NOT EXISTS chronological ON messages(received_at DESC,id DESC);
CREATE VIRTUAL TABLE IF NOT EXISTS messages_fts USING fts5(id UNINDEXED,content,tokenize='trigram');
CREATE VIEW IF NOT EXISTS searchable AS SELECT rowid AS rid,id,
 ` + searchContent + ` AS content
 FROM messages;
CREATE TRIGGER IF NOT EXISTS index_insert AFTER INSERT ON messages BEGIN
 INSERT INTO messages_fts(rowid,id,content) SELECT rid,id,content FROM searchable WHERE rid=new.rowid;
END;
CREATE TRIGGER IF NOT EXISTS index_update AFTER UPDATE ON messages BEGIN
 DELETE FROM messages_fts WHERE rowid=old.rowid;
 INSERT INTO messages_fts(rowid,id,content) SELECT rid,id,content FROM searchable WHERE rid=new.rowid;
END;
CREATE TRIGGER IF NOT EXISTS index_delete AFTER DELETE ON messages BEGIN
 DELETE FROM messages_fts WHERE rowid=old.rowid;
END;
PRAGMA user_version=1;`

const migrateSearchV2 = `
DROP VIEW searchable;
CREATE VIEW searchable AS SELECT rowid AS rid,id,
 mailslot_lower(` + searchContent + `) AS content FROM messages;
DELETE FROM messages_fts;
INSERT INTO messages_fts(rowid,id,content) SELECT rid,id,content FROM searchable;
PRAGMA user_version=2;`

func OpenDB(dir string, v Vault) (db *sql.DB, err error) {
	abs, e := filepath.Abs(dir)
	if e != nil {
		return nil, e
	}
	for _, p := range []string{abs, filepath.Join(abs, "tmp"), filepath.Join(abs, "attachments")} {
		if e = os.MkdirAll(p, 0700); e != nil {
			return nil, e
		}
		if info, e := os.Stat(p); e != nil {
			return nil, e
		} else if info.Mode().Perm()&0077 != 0 {
			return nil, errors.New("data directories must be private (chmod 700)")
		}
	}
	path := filepath.Join(abs, "mailslot.db")
	f, e := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if e != nil {
		return nil, e
	}
	f.Close()
	if e = os.Chmod(path, 0600); e != nil {
		return nil, e
	}
	u := url.URL{Scheme: "file", Path: path}
	db, e = sql.Open("sqlite", u.String()+"?_pragma=busy_timeout(10000)&_pragma=foreign_keys(1)&_txlock=immediate")
	if e != nil {
		return nil, e
	}
	defer func(d *sql.DB) {
		if err != nil {
			d.Close()
		}
	}(db)
	db.SetMaxOpenConns(12)
	if _, e = db.Exec("PRAGMA journal_mode=WAL"); e != nil {
		return nil, e
	}
	tx, e := db.Begin()
	if e != nil {
		return nil, e
	}
	defer tx.Rollback()
	var version int
	if e = tx.QueryRow("PRAGMA user_version").Scan(&version); e != nil {
		return nil, e
	}
	if version > 2 {
		return nil, errors.New("database version is newer than this binary")
	}
	if version == 0 {
		if _, e = tx.Exec(schema); e != nil {
			return nil, e
		}
		key, e := v.Seal([]byte("mailslot/v1"))
		if e != nil {
			return nil, e
		}
		if _, e = tx.Exec("INSERT INTO metadata VALUES('key_check',?)", key); e != nil {
			return nil, e
		}
	}
	var encoded []byte
	if e = tx.QueryRow("SELECT value FROM metadata WHERE key='key_check'").Scan(&encoded); e != nil {
		return nil, e
	}
	if p, e := v.Open(encoded); e != nil || string(p) != "mailslot/v1" {
		return nil, errors.New("MASTER_KEY does not match database")
	}
	if version < 2 {
		if _, e = tx.Exec(migrateSearchV2); e != nil {
			return nil, e
		}
	}
	return db, tx.Commit()
}
