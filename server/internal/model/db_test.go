package model

import (
	"database/sql"
	"encoding/base64"
	"fmt"
	"os"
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
	check("PRAGMA user_version", schemaVersion)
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
	check("PRAGMA user_version", schemaVersion)
	check(match, 1, "ist")
	exec(`UPDATE messages SET data='{"subject":"İzmir"}' WHERE id='one'`)
	check(match, 0, "ist")
	check(match, 1, "izm")
	exec("DELETE FROM messages WHERE id='one'")
	check(match, 0, "izm")
}

func TestIncompatibleDatabaseSchema(t *testing.T) {
	vault, err := NewVault(base64.StdEncoding.EncodeToString(make([]byte, 32)))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		version int
	}{
		{"unversioned", 0},
		{"previous", schemaVersion - 1},
		{"future", schemaVersion + 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "data")
			if err := os.Mkdir(dir, 0700); err != nil {
				t.Fatal(err)
			}
			db, err := sql.Open("sqlite", filepath.Join(dir, "mailslot.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			_, err = db.Exec(fmt.Sprintf("CREATE TABLE existing(value TEXT); INSERT INTO existing VALUES('preserved'); PRAGMA user_version=%d", tc.version))
			if err != nil {
				t.Fatal(err)
			}
			opened, err := OpenDB(dir, vault)
			if err == nil {
				opened.Close()
				t.Fatal("opened an incompatible database")
			}
			if !strings.Contains(err.Error(), "incompatible database schema") {
				t.Fatal(err)
			}
			var value string
			if err := db.QueryRow("SELECT value FROM existing").Scan(&value); err != nil || value != "preserved" {
				t.Fatalf("original record = %q, error = %v", value, err)
			}
		})
	}
}

func TestMessageChangeLog(t *testing.T) {
	db := openTestDB(t)
	execDB(t, db, "INSERT INTO mailboxes(id,address,provider) VALUES('box','me@example.org','imap')")
	execDB(t, db, "INSERT INTO messages VALUES('one','box','1',1,'{}')")
	execDB(t, db, "UPDATE messages SET data='{\"subject\":\"updated\"}' WHERE id='one'")
	execDB(t, db, "INSERT INTO messages VALUES('two','box','2',2,'{}')")

	checkDBInt(t, db, "SELECT seq FROM message_arrivals WHERE message='one'", 1)
	checkDBInt(t, db, "SELECT seq FROM message_arrivals WHERE message='two'", 3)
	checkDBInt(t, db, "SELECT count(*) FROM message_changes WHERE changed_at > 0", 3)

	execDB(t, db, "DELETE FROM messages WHERE id='one'")
	execDB(t, db, "DELETE FROM mailboxes WHERE id='box'")
	checkDBInt(t, db, "SELECT count(*) FROM message_arrivals", 0)
	checkDBInt(t, db, "SELECT count(*) FROM message_changes WHERE seq IN (1,2,4) AND message='one'", 3)
	checkDBInt(t, db, "SELECT count(*) FROM message_changes WHERE seq IN (3,5) AND message='two'", 2)

	execDB(t, db, "DELETE FROM message_changes")
	execDB(t, db, "INSERT INTO mailboxes(id,address,provider) VALUES('box','me@example.org','imap')")
	execDB(t, db, "INSERT INTO messages VALUES('three','box','3',3,'{}')")
	checkDBInt(t, db, "SELECT seq FROM message_arrivals WHERE message='three'", 6)
}

func TestMailboxVisibilityVersion(t *testing.T) {
	db := openTestDB(t)
	execDB(t, db, "INSERT INTO mailboxes(id,address,provider) VALUES('box','me@example.org','imap')")

	const version = "SELECT mailbox_version FROM change_state WHERE id=1"
	checkDBInt(t, db, version, 0)
	checkDBInt(t, db, "SELECT floor FROM change_state WHERE id=1", 0)
	for _, tc := range []struct {
		set  string
		want int
	}{
		{"status='paused'", 0},
		{"last_error='some error', last_success=3", 0},
		{"address=address, scope=scope, start_utc=start_utc", 0},
		{"address='other@example.org'", 1},
		{"scope='inbox'", 2},
		{"start_utc=12", 3},
		{"status='failed'", 4},
		{"status='disabled'", 4},
		{"status='active'", 5},
	} {
		execDB(t, db, "UPDATE mailboxes SET "+tc.set+" WHERE id='box'")
		checkDBInt(t, db, version, tc.want)
	}
}

func openTestDB(t *testing.T) *sql.DB {
	t.Helper()
	vault, err := NewVault(base64.StdEncoding.EncodeToString(make([]byte, 32)))
	if err != nil {
		t.Fatal(err)
	}
	db, err := OpenDB(filepath.Join(t.TempDir(), "data"), vault)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func execDB(t *testing.T, db *sql.DB, query string) {
	t.Helper()
	if _, err := db.Exec(query); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

func checkDBInt(t *testing.T, db *sql.DB, query string, want int) {
	t.Helper()
	var got int
	if err := db.QueryRow(query).Scan(&got); err != nil || got != want {
		t.Fatalf("%s returned %d, want %d (error %v)", query, got, want, err)
	}
}
