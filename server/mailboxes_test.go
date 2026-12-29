package main

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	mailsync "github.com/yuudi/mailslot/server/internal/mail"
	"github.com/yuudi/mailslot/server/internal/model"
)

func newMailboxTestAPI(t *testing.T) mailboxAPI {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "data")
	v, err := model.NewVault(base64.StdEncoding.EncodeToString(make([]byte, 32)))
	if err != nil {
		t.Fatal(err)
	}
	db, err := model.OpenDB(dir, v)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	syncer, err := mailsync.New(db, v, dir, "https://example.org")
	if err != nil {
		t.Fatal(err)
	}
	return mailboxAPI{db: db, vault: v, syncer: syncer, dir: dir}
}

func TestMailboxChangesCarrySyncProgress(t *testing.T) {
	for _, provider := range []string{"gmail", "graph"} {
		t.Run(provider, func(t *testing.T) {
			api := newMailboxTestAPI(t)
			db := api.db
			mux := http.NewServeMux()
			api.register(mux)
			exec := func(query string, args ...any) {
				t.Helper()
				if _, err := db.Exec(query, args...); err != nil {
					t.Fatal(err)
				}
			}
			lookup := func() model.Mailbox {
				t.Helper()
				b, err := model.Lookup(db, "box")
				if err != nil {
					t.Fatal(err)
				}
				return b
			}
			exec("INSERT INTO mailboxes(id,address,provider,version,complete) VALUES('box','user@example.org',?,2,1)", provider)
			for _, remoteID := range []string{"current", "stale"} {
				if err := model.Publish(db, lookup(), model.Message{RemoteID: remoteID, Folders: []string{"Inbox"}}); err != nil {
					t.Fatal(err)
				}
			}
			exec("INSERT INTO mail_progress VALUES('box',2,'checkpoint')")
			exec(`INSERT INTO mail_resume SELECT id,mailbox_id,CASE remote_id WHEN 'current' THEN 2 ELSE 1 END,remote_id,'origin' FROM messages`)

			const path = "/api/mailboxes/box"
			schedule := `{"provider":"` + provider + `","address":"user@example.org","interval":120`
			for _, step := range []struct {
				method, suffix, body, status string
				reuse                        bool
			}{
				{"PUT", "", schedule + `,"cooldown":30}`, "active", true},
				{"POST", "/pause", "", "paused", true},
				{"POST", "/resume", "", "active", true},
				{"POST", "/pause", "", "paused", true},
				{"PUT", "", schedule + `,"scope":"inbox","confirm":true}`, "paused", false},
				{"PUT", "", schedule + `,"scope":"inbox","cooldown":90}`, "paused", false},
				{"POST", "/archive", "", "archived", false},
				{"POST", "/restore", "", "restoring", false},
			} {
				old := lookup()
				if step.suffix == "/archive" {
					// Simulate a completed scan followed by saved intermediate progress.
					exec("UPDATE mail_progress SET version=? WHERE mailbox='box'", old.Version)
					exec("UPDATE mail_resume SET version=? WHERE mailbox='box' AND revision='current'", old.Version)
				}
				rec := httptest.NewRecorder()
				req := httptest.NewRequest(step.method, path+step.suffix, strings.NewReader(step.body))
				mux.ServeHTTP(rec, req)
				if rec.Code != http.StatusOK {
					t.Fatalf("%s %s returned %d: %s", step.method, step.suffix, rec.Code, rec.Body)
				}
				b := lookup()
				if b.Version != old.Version+1 || b.Status != step.status {
					t.Fatalf("unexpected version or status: %d, %s", b.Version, b.Status)
				}
				check := func(query string, expected int) {
					t.Helper()
					var got int
					if err := db.QueryRow(query, b.Version).Scan(&got); err != nil || got != expected {
						t.Fatalf("%s %s at version %d: got %d, want %d (%v)", step.method, step.suffix, b.Version, got, expected, err)
					}
				}
				expected := 0
				if step.reuse {
					expected = 1
				}
				check("SELECT count(*) FROM mail_progress WHERE mailbox='box' AND version=? AND checkpoint='checkpoint'", expected)
				check("SELECT count(*) FROM mail_resume WHERE mailbox='box' AND version=? AND revision='current' AND origin='origin'", expected)
				check("SELECT count(*) FROM mail_resume WHERE mailbox='box' AND version=? AND revision='stale'", 0)
				if err := model.Publish(db, old, model.Message{RemoteID: "late"}); err != model.ErrStale {
					t.Fatalf("old generation could still publish: %v", err)
				}
			}
		})
	}
}

type downloadRecorder struct {
	*httptest.ResponseRecorder
	writes int
}

func (r *downloadRecorder) Write(p []byte) (int, error) {
	r.writes++
	return r.ResponseRecorder.Write(p)
}

func TestAdminAttachmentStreamsFromCache(t *testing.T) {
	api := newMailboxTestAPI(t)
	mux := http.NewServeMux()
	api.register(mux)
	if _, err := api.db.Exec("INSERT INTO mailboxes(id,address,provider,status) VALUES('box','user@example.org','imap','archived')"); err != nil {
		t.Fatal(err)
	}
	const path = "/api/messages/letter/attachments/file"
	data := strings.Repeat("attachment", 100000)
	m := model.Message{ID: "letter", MailboxID: "box", RemoteID: "remote", Attachments: []model.Attachment{
		{ID: "file", RemoteID: "part", Name: "../page.html", Type: "text/html", Size: int64(len(data))},
	}}
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := api.db.Exec("INSERT INTO messages VALUES('letter','box','remote',1,?)", string(raw)); err != nil {
		t.Fatal(err)
	}
	if _, err := api.db.Exec("INSERT INTO mail_files VALUES('file','letter',?,1)", len(data)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(api.dir, "attachments", "file"), []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	for _, method := range []string{"GET", "HEAD"} {
		rec := &downloadRecorder{ResponseRecorder: httptest.NewRecorder()}
		mux.ServeHTTP(rec, httptest.NewRequest(method, path, nil))
		h := rec.Header()
		if rec.Code != 200 || h.Get("Content-Length") != strconv.Itoa(len(data)) || h.Get("Content-Type") != "application/octet-stream" ||
			h.Get("Content-Disposition") != "attachment; filename=page.html" {
			t.Fatalf("%s returned %d %v", method, rec.Code, h)
		}
		if method == "GET" && (rec.writes < 2 || rec.Body.String() != data) || method == "HEAD" && rec.writes != 0 {
			t.Fatalf("%s wrote %d bytes in %d writes", method, rec.Body.Len(), rec.writes)
		}
	}
}
