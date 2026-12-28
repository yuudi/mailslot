package model

import (
	"database/sql"
	"encoding/base64"
	"os"
	"path/filepath"
	"testing"
)

func TestSearchIndexMigration(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "data")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	vault, err := NewVault(base64.StdEncoding.EncodeToString(make([]byte, 32)))
	if err != nil {
		t.Fatal(err)
	}
	key, err := vault.Seal([]byte("mailslot/v1"))
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", filepath.Join(dir, "mailslot.db"))
	if err != nil {
		t.Fatal(err)
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.Exec(query, args...); err != nil {
			t.Fatal(err)
		}
	}
	check := func(query string, want int, args ...any) {
		t.Helper()
		var got int
		if err := db.QueryRow(query, args...).Scan(&got); err != nil || got != want {
			t.Fatalf("%s %v returned %d, want %d (error %v)", query, args, got, want, err)
		}
	}
	const match = "SELECT count(*) FROM messages_fts WHERE messages_fts MATCH ?"
	exec(schema)
	exec("INSERT INTO metadata VALUES('key_check',?)", key)
	exec("INSERT INTO mailboxes(id,address,provider) VALUES('box','me@example.org','imap')")
	exec(`INSERT INTO messages(id,mailbox_id,remote_id,received_at,data)
		VALUES('one','box','one',1,'{"subject":"İstanbul"}')`)
	check(match, 0, "ist")
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	db, err = OpenDB(dir, vault)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	check("PRAGMA user_version", 2)
	check(match, 1, "ist")
	exec(`UPDATE messages SET data='{"subject":"İzmir"}' WHERE id='one'`)
	check(match, 0, "ist")
	check(match, 1, "izm")
	exec("DELETE FROM messages WHERE id='one'")
	check(match, 0, "izm")
}
