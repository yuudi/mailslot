package mail

import (
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/yuudi/mailslot/server/internal/model"
	"golang.org/x/oauth2"
)

func TestGmailLabelReconciliationAndHistory(t *testing.T) {
	s := service(t)
	setConfig(t, s, `{"google":{"client_id":"app","client_secret":"secret"}}`)
	secret, err := s.vault.Seal([]byte(encode(oauth2.Token{AccessToken: "token"})))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec("UPDATE mailboxes SET provider='gmail',secret=?", secret); err != nil {
		t.Fatal(err)
	}
	box, err := model.Lookup(s.db, "m")
	if err != nil {
		t.Fatal(err)
	}

	catalog := `{"labels":[{"id":"INBOX","name":"Inbox"},{"id":"Label_1","name":"Original"}]}`
	initial := true
	interrupt := true
	historyID := "10"
	interruptHistory := false
	invalidHistory := false
	reads := map[string]int{}
	s.client.Transport = transport(func(r *http.Request) (string, int) {
		switch r.URL.Scheme + "://" + r.URL.Host + r.URL.Path {
		case userInfo:
			return `{"sub":"google"}`, 200
		case gmail + "profile":
			return `{"emailAddress":"m@example.org","historyId":"10"}`, 200
		case gmail + "labels":
			return catalog, 200
		case gmail + "messages":
			if !initial {
				t.Error("incremental sync listed all messages")
			}
			return `{"messages":[{"id":"stable"},{"id":"removed"}]}`, 200
		case gmail + "history":
			if got := r.URL.Query().Get("startHistoryId"); got != historyID {
				t.Errorf("history start = %q, want %q", got, historyID)
			}
			if invalidHistory {
				return `{"history":[{"labelsRemoved":[{}]}],"historyId":"999"}`, 200
			}
			if historyID == "10" {
				return `{"historyId":"11"}`, 200
			}
			if historyID == "11" && r.URL.Query().Get("pageToken") == "" {
				return `{
					"history":[{
						"messages":[{"id":"ordinary"}],
						"messagesAdded":[{"message":{"id":"added"}}],
						"messagesDeleted":[{"message":{"id":"removed"}}],
						"labelsAdded":[{"message":{"id":"labeled"}}],
						"labelsRemoved":[{"message":{"id":"unlabeled"}}]
					}],
					"nextPageToken":"next"
				}`, 200
			}
			if historyID == "11" {
				if interruptHistory {
					return "", 500
				}
				return `{"history":[{"messages":[{"id":"added"}],"labelsAdded":[{"message":{"id":"ordinary"}}]}],"historyId":"12"}`, 200
			}
			return `{"historyId":"13"}`, 200
		}
		if id, ok := strings.CutPrefix(r.URL.Path, "/gmail/v1/users/me/messages/"); ok {
			reads[id]++
			if id == "removed" {
				if !initial {
					return "", 404
				}
				if interrupt {
					return "", 500
				}
			}
			return fmt.Sprintf(`{"id":%q,"internalDate":"1000","labelIds":["INBOX","Label_1","UNREAD"],"payload":{"mimeType":"text/plain","headers":[{"name":"From","value":"sender@example.org"}],"body":{"data":"aGVsbG8"}}}`, id), 200
		}
		t.Errorf("unexpected request %s", r.URL)
		return "", 500
	})
	sync := func() {
		t.Helper()
		if err := s.syncBox(t.Context(), box); err != nil {
			t.Fatal(err)
		}
	}
	assertLabels := func(id string, want ...string) model.Message {
		t.Helper()
		m := storedMessage(t, s, id)
		if !reflect.DeepEqual(m.Labels, want) || m.Text != "hello" {
			t.Fatalf("%s labels = %v, text = %q, want %v and hello", id, m.Labels, m.Text, want)
		}
		return m
	}

	if err := s.syncBox(t.Context(), box); err == nil {
		t.Fatal("initial sync should stop after the first published message")
	}
	before := assertLabels("stable", "Inbox", "Original", "UNREAD")
	interrupt = false
	catalog = strings.ReplaceAll(catalog, "Original", "After resume")
	sync()
	assertLabels("stable", "Inbox", "After resume", "UNREAD")
	initial = false

	catalog = strings.ReplaceAll(catalog, "After resume", "Renamed")
	sync()
	after := assertLabels("stable", "Inbox", "Renamed", "UNREAD")
	if after.ID != before.ID || reads["stable"] != 1 {
		t.Fatalf("label-only changes reloaded message: id %s, reads %v", after.ID, reads)
	}
	var changes int
	if err := s.db.QueryRow("SELECT COUNT(*) FROM message_changes WHERE message=?", after.ID).Scan(&changes); err != nil || changes != 3 {
		t.Fatalf("stable change records: %d, %v", changes, err)
	}
	if strings.Contains(encode(after), "gmail_label_ids") {
		t.Fatal("Gmail label IDs leaked into public message JSON")
	}

	historyID = "11"
	catalog = strings.ReplaceAll(catalog, "Renamed", "Transient")
	interruptHistory = true
	if err := s.syncBox(t.Context(), box); err == nil {
		t.Fatal("incremental sync should stop after publishing the first page")
	}
	assertLabels("added", "Inbox", "Transient", "UNREAD")
	assertLabels("stable", "Inbox", "Transient", "UNREAD")
	catalog = strings.ReplaceAll(catalog, "Transient", "Renamed")
	interruptHistory = false
	for _, id := range []string{"ordinary", "added", "labeled", "unlabeled"} {
		reads[id] = 0
	}
	sync()
	assertLabels("stable", "Inbox", "Renamed", "UNREAD")
	for _, id := range []string{"ordinary", "added", "labeled", "unlabeled"} {
		assertLabels(id, "Inbox", "Renamed", "UNREAD")
		if reads[id] != 1 {
			t.Errorf("%s fetched %d times, want 1", id, reads[id])
		}
	}
	var remains bool
	if err := s.db.QueryRow("SELECT EXISTS(SELECT 1 FROM messages WHERE remote_id='removed')").Scan(&remains); err != nil || remains {
		t.Fatalf("history deletion: remains %v, error %v", remains, err)
	}

	historyID = "12"
	catalog = `{}`
	if err := s.syncBox(t.Context(), box); err == nil {
		t.Fatal("missing label catalog was treated as mass deletion")
	}
	assertLabels("stable", "Inbox", "Renamed", "UNREAD")
	catalog = `{"labels":[{"id":"INBOX","name":"Inbox"}]}`
	invalidHistory = true
	if err := s.syncBox(t.Context(), box); err == nil {
		t.Fatal("invalid history advanced the checkpoint")
	}
	invalidHistory = false
	sync()
	assertLabels("stable", "Inbox", "UNREAD")
	if reads["stable"] != 1 {
		t.Fatalf("label deletion reloaded message: %v", reads)
	}
}
