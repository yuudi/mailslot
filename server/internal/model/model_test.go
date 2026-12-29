package model

import (
	"encoding/base64"
	"encoding/json"
	"testing"
)

func TestOpenDB(t *testing.T) {
	dir := t.TempDir()
	key := make([]byte, 32)
	vault, e := NewVault(base64.StdEncoding.EncodeToString(key))
	if e != nil {
		t.Fatal(e)
	}
	db, e := OpenDB(dir, vault)
	if e != nil {
		t.Fatal(e)
	}
	var wal string
	if e = db.QueryRow("PRAGMA journal_mode").Scan(&wal); e != nil || wal != "wal" {
		t.Fatal(wal, e)
	}
	db.Close()
	key[3]++
	other, _ := NewVault(base64.StdEncoding.EncodeToString(key))
	if _, e = OpenDB(dir, other); e == nil {
		t.Fatal("accepted wrong key")
	}
	db, e = OpenDB(dir, vault)
	if e != nil {
		t.Fatal(e)
	}
	db.Close()
	if _, e = NewVault("bad"); e == nil {
		t.Fatal("accepted malformed key")
	}
	raw, _ := vault.Seal([]byte("test"))
	raw[len(raw)-1] ^= 1
	if _, e = vault.Open(raw); e == nil {
		t.Fatal("accepted modified credential")
	}
}
func TestPublish(t *testing.T) {
	v, _ := NewVault(base64.StdEncoding.EncodeToString(make([]byte, 32)))
	db, e := OpenDB(t.TempDir(), v)
	if e != nil {
		t.Fatal(e)
	}
	defer db.Close()
	if _, e = db.Exec("INSERT INTO mailboxes(id,address,provider) VALUES ('a','a@example.org','imap'),('b','b@example.org','imap')"); e != nil {
		t.Fatal(e)
	}
	a, _ := Lookup(db, "a")
	b, _ := Lookup(db, "b")
	m := Message{RemoteID: "same", Subject: "测试主题", Attachments: []Attachment{{Name: "A&B.pdf", RemoteID: "ref"}}, Text: "important"}
	get := func(id string) Message {
		var raw string
		var msg Message
		if e := db.QueryRow("SELECT data FROM messages WHERE mailbox_id=?", id).Scan(&raw); e != nil {
			t.Fatal(e)
		}
		if e := json.Unmarshal([]byte(raw), &msg); e != nil {
			t.Fatal(e)
		}
		var fields map[string]any
		if e := json.Unmarshal([]byte(raw), &fields); e != nil {
			t.Fatal(e)
		}
		if _, exists := fields["raw"]; exists {
			t.Fatalf("unexpected raw field in stored message: %s", raw)
		}
		return msg
	}
	check := func(q string, want int) {
		var got int
		if e := db.QueryRow("SELECT count(*) FROM messages_fts WHERE messages_fts MATCH ?", q).Scan(&got); e != nil || got != want {
			t.Fatal(q, got, e)
		}
	}
	for _, box := range []Mailbox{a, b, a} {
		if e = Publish(db, box, m); e != nil {
			t.Fatal(e)
		}
	}
	first := get("a")
	if first.ID == get("b").ID {
		t.Fatal("shared ID")
	}
	check("测试主", 2)
	check(`"A&B"`, 2)
	m.Text = "updated"
	if e = Publish(db, a, m); e != nil {
		t.Fatal(e)
	}
	check("important", 1)
	if updated := get("a"); updated.ID != first.ID || updated.Attachments[0].ID != first.Attachments[0].ID {
		t.Fatal("unstable IDs")
	}
	if _, e = db.Exec("UPDATE mailboxes SET version=2 WHERE id='a';DELETE FROM mailboxes WHERE id='b'"); e != nil {
		t.Fatal(e)
	}
	check("important", 0)
	for _, box := range []Mailbox{a, b} {
		if e = Publish(db, box, m); e != ErrStale {
			t.Fatal(e)
		}
	}
}
