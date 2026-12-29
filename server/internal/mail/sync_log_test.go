package mail

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/yuudi/mailslot/server/internal/model"
	"golang.org/x/oauth2"
	sqlite3 "modernc.org/sqlite/lib"
)

func TestInitialSyncDiagnostics(t *testing.T) {
	var logs bytes.Buffer
	p := syncProgress{logger: slog.New(slog.NewJSONHandler(&logs, nil)), initial: true, started: time.Now()}
	p.enter("list_deltas")
	p.updated = time.Now().Add(-time.Minute)
	p.report("delta_pages", 4)
	p.finish(&url.Error{Op: "Get", URL: "https://graph.microsoft.com/v1.0/me/?secret=private-query", Err: statusError(403)})
	p.finish(&oauth2.RetrieveError{Response: &http.Response{StatusCode: 400}, Body: []byte("private-response")})
	p.finish(nil)

	want := []string{`"phase":"list_deltas"`, `"delta_pages":4`, `"reason":"provider_http"`, `"http_status":403`, `"reason":"oauth_token"`, `"http_status":400`, "mailbox initial sync completed"}
	for _, marker := range want {
		if !strings.Contains(logs.String(), marker) {
			t.Errorf("missing log field %q", marker)
		}
	}
	if strings.Contains(logs.String(), "private-") {
		t.Fatal("sync logs included sensitive error details")
	}
}

func TestIMAPSyncDiagnostics(t *testing.T) {
	var logs bytes.Buffer
	p := syncProgress{logger: slog.New(slog.NewJSONHandler(&logs, nil)), started: time.Now()}
	p.enter("imap_scan")
	p.step("imap_gmail_login")
	p.finish(errors.New("private-account"))
	p.enter("imap_gmail_metadata")
	p.step("imap_gmail_fetch")
	p.finish(errGmailLabels)
	p.enter("fetch_messages")
	p.step("imap_fetch_structure")
	p.finish(&imap.Error{Type: imap.StatusResponseTypeNo, Code: "private-code", Text: "private-subject"})
	for _, marker := range []string{`"operation":"imap_gmail_login"`, `"reason":"imap_command_failed"`, `"phase":"imap_gmail_metadata"`, `"reason":"gmail_invalid_labels"`, `"operation":"imap_fetch_structure"`, `"reason":"imap_rejected"`} {
		if !strings.Contains(logs.String(), marker) {
			t.Errorf("missing log field %q", marker)
		}
	}
	if strings.Contains(logs.String(), "private-") {
		t.Fatal("IMAP logs included sensitive error details")
	}
}

func TestPublishFailureDiagnostics(t *testing.T) {
	s := service(t)
	box, err := model.Lookup(s.db, "m")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`CREATE TRIGGER fail_publish BEFORE INSERT ON messages
		BEGIN SELECT RAISE(ABORT, 'private-server-detail'); END`); err != nil {
		t.Fatal(err)
	}
	err = model.Publish(s.db, box, model.Message{RemoteID: "private-id", Subject: "private-subject"})
	if err == nil {
		t.Fatal("expected database error")
	}
	var logs bytes.Buffer
	p := syncProgress{logger: slog.New(slog.NewJSONHandler(&logs, nil)), started: time.Now()}
	p.enter("fetch_messages")
	p.step("publish_message")
	p.finish(err)
	for _, marker := range []string{`"operation":"publish_message"`, `"reason":"sqlite"`, fmt.Sprintf(`"sqlite_code":%d`, sqlite3.SQLITE_CONSTRAINT_TRIGGER)} {
		if !strings.Contains(logs.String(), marker) {
			t.Errorf("missing log field %q", marker)
		}
	}
	if strings.Contains(logs.String(), "private-") {
		t.Fatal("database errors leaked into sync logs")
	}
}
