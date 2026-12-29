package model

import (
	"database/sql"
	"encoding/base64"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

func TestSearchIndexReopen(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "data")
	vault, err := NewVault(base64.StdEncoding.EncodeToString(make([]byte, 32)))
	if err != nil {
		t.Fatal(err)
	}
	db, err := OpenDB(dir, vault)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { db.Close() }()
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
	check("PRAGMA user_version", 3)
	exec("INSERT INTO mailboxes(id,address,provider) VALUES('box','me@example.org','imap')")
	exec(`INSERT INTO messages(id,mailbox_id,remote_id,received_at,data)
		VALUES('one','box','one',1,'{"subject":"İstanbul"}')`)
	check(match, 1, "ist")
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	db, err = OpenDB(dir, vault)
	if err != nil {
		t.Fatal(err)
	}
	check("PRAGMA user_version", 3)
	check(match, 1, "ist")
	exec(`UPDATE messages SET data='{"subject":"İzmir"}' WHERE id='one'`)
	check(match, 0, "ist")
	check(match, 1, "izm")
	exec("DELETE FROM messages WHERE id='one'")
	check(match, 0, "izm")
}

func TestIncompatibleDatabaseVersion(t *testing.T) {
	vault, err := NewVault(base64.StdEncoding.EncodeToString(make([]byte, 32)))
	if err != nil {
		t.Fatal(err)
	}
	for _, version := range []int{1, 2, 4} {
		t.Run(fmt.Sprint(version), func(t *testing.T) {
			dir := t.TempDir()
			db, err := sql.Open("sqlite", filepath.Join(dir, "mailslot.db"))
			if err != nil {
				t.Fatal(err)
			}
			_, err = db.Exec(fmt.Sprintf("PRAGMA user_version=%d", version))
			db.Close()
			if err != nil {
				t.Fatal(err)
			}
			db, err = OpenDB(dir, vault)
			if err == nil {
				db.Close()
				t.Fatal("opened an incompatible database")
			}
			if !strings.Contains(err.Error(), fmt.Sprintf("incompatible database schema version %d", version)) {
				t.Fatal(err)
			}
		})
	}
}
