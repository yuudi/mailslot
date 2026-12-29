package mail

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
	"github.com/emersion/go-imap/v2/imapserver"
	"github.com/emersion/go-imap/v2/imapserver/imapmemserver"
	"github.com/yuudi/mailslot/server/internal/model"
	"golang.org/x/oauth2"
)

func TestIMAPReadOnly(t *testing.T) {
	mem := imapmemserver.New()
	user := imapmemserver.NewUser("user", "password")
	if e := user.Create("INBOX", nil); e != nil {
		t.Fatal(e)
	}
	mem.AddUser(user)
	const raw = `From: Test <user@example.org>
To: dest@example.org
Subject: Test
MIME-Version: 1.0
Content-Type: multipart/mixed; boundary=x

--x
Content-Type: text/plain; charset=utf-8

hello
--x
Content-Type: application/octet-stream
Content-Disposition: attachment; filename=test.bin
Content-Transfer-Encoding: base64

c2VjcmV0
--x--
`
	now := time.Now().Truncate(time.Second)
	for _, d := range []time.Duration{-time.Second, 0, time.Second} {
		if _, e := user.Append("INBOX", strings.NewReader(strings.ReplaceAll(raw, "\n", "\r\n")), &imap.AppendOptions{Time: now.Add(d)}); e != nil {
			t.Fatal(e)
		}
	}
	server := imapserver.New(&imapserver.Options{InsecureAuth: true, NewSession: func(*imapserver.Conn) (imapserver.Session, *imapserver.GreetingData, error) {
		return mem.NewSession(), nil, nil
	}})
	listener, e := net.Listen("tcp", "127.0.0.1:0")
	if e != nil {
		t.Fatal(e)
	}
	go server.Serve(listener)
	defer server.Close()
	conn, e := net.Dial("tcp", listener.Addr().String())
	if e != nil {
		t.Fatal(e)
	}
	c := imapclient.New(conn, nil)
	defer c.Close()
	if e = c.Login("user", "password").Wait(); e != nil {
		t.Fatal(e)
	}
	box := model.Mailbox{Provider: "imap", Scope: "inbox", StartUTC: now.Unix()}
	p := imapProvider{box: box, c: c}
	var messages []model.Message
	st := scan{box: box, seen: map[string]bool{}, publish: func(m model.Message) error { messages = append(messages, m); return nil }}
	if _, e = p.Sync(t.Context(), &st); e != nil {
		t.Fatal(e)
	}
	if len(messages) != 2 || messages[0].ReceivedAt != now.Unix()+1 || messages[1].ReceivedAt != now.Unix() {
		t.Fatalf("unexpected range/order %+v", messages)
	}
	m := messages[0]
	if m.From != "user@example.org" || strings.TrimSpace(m.Text) != "hello" || len(m.Attachments) != 1 || m.Attachments[0].Name != "test.bin" {
		t.Fatalf("bad message %+v", m)
	}
	var out strings.Builder
	if e = p.Download(t.Context(), m.RemoteID, m.Attachments[0].RemoteID, &out); e != nil || out.String() != "secret" {
		t.Fatalf("download %q: %v", out.String(), e)
	}
	flags, e := c.Fetch(imap.SeqSetNum(1, 2, 3), &imap.FetchOptions{Flags: true}).Collect()
	if e != nil {
		t.Fatal(e)
	}
	for _, msg := range flags {
		if len(msg.Flags) > 0 {
			t.Fatal("read changes flags", msg.Flags)
		}
	}
	st.known = st.seen
	st.seen = map[string]bool{}
	if _, e = p.Sync(t.Context(), &st); e != nil || len(messages) != 2 {
		t.Fatal("not idempotent", e)
	}
	t.Run("changed UIDVALIDITY", func(t *testing.T) {
		var old imapRef
		if err := json.Unmarshal([]byte(m.RemoteID), &old); err != nil {
			t.Fatal(err)
		}
		if err := c.Unselect().Wait(); err != nil {
			t.Fatal(err)
		}
		if err := user.Delete("INBOX"); err != nil {
			t.Fatal(err)
		}
		if err := user.Create("INBOX", nil); err != nil {
			t.Fatal(err)
		}
		// Reuse the original numeric UID with different content.
		for range int(old.UID) {
			body := strings.Replace(raw, "Subject: Test", "Subject: Replacement", 1)
			if _, err := user.Append("INBOX", strings.NewReader(strings.ReplaceAll(body, "\n", "\r\n")), &imap.AppendOptions{Time: now}); err != nil {
				t.Fatal(err)
			}
		}
		st.known, st.seen = st.seen, map[string]bool{}
		messages = nil
		if _, err := p.Sync(t.Context(), &st); err != nil {
			t.Fatal(err)
		}
		if st.seen[m.RemoteID] {
			t.Fatal("old generation still counted in mirror")
		}
		for _, msg := range messages {
			var ref imapRef
			if err := json.Unmarshal([]byte(msg.RemoteID), &ref); err != nil {
				t.Fatal(err)
			}
			if ref.UID == old.UID && ref.Validity != old.Validity && msg.Subject == "Replacement" {
				return
			}
		}
		t.Fatal("reused UID was not fetched in the new generation")
	})
	t.Run("Gmail labels", func(t *testing.T) {
		const all = "[Gmail]/所有邮件"
		if err := user.Create(all, nil); err != nil {
			t.Fatal(err)
		}
		appended, err := user.Append(all, strings.NewReader(strings.ReplaceAll(raw, "\n", "\r\n")), &imap.AppendOptions{Time: now})
		if err != nil {
			t.Fatal(err)
		}
		gmail := imapProvider{box: model.Mailbox{Provider: "gmail_imap", Scope: "all"}, c: c}
		stored := map[string]model.Message{}
		st := scan{box: gmail.box, known: map[string]bool{}, seen: map[string]bool{},
			publish: func(msg model.Message) error { stored[msg.RemoteID] = msg; return nil },
			load:    func(key string) (model.Message, error) { return stored[key], nil },
		}
		const id = "18123456789012345678"
		for _, inbox := range []bool{true, false} {
			labels := `"&XeVPXA-" "R&-D" "项目" "Sales & Support"`
			want := []string{"工作", "R&D", "项目", "Sales & Support"}
			if inbox {
				labels += ` \Inbox`
				want = append(want, "Inbox")
			}
			metadata := func(context.Context, model.Mailbox) (net.Conn, error) {
				return gmailMetadataConn(t, appended.UIDValidity, "* 1 FETCH (UID 1 X-GM-MSGID "+id+" X-GM-LABELS ("+labels+"))\r\n"), nil
			}
			if err := gmail.syncFolders(t.Context(), &st, []string{all}, metadata); err != nil {
				t.Fatal(err)
			}
			msg := stored[id]
			if len(stored) != 1 || !st.seen[id] || !slices.Equal(msg.Labels, want) || strings.TrimSpace(msg.Text) != "hello" || slices.Contains(msg.Folders, "Inbox") != inbox {
				t.Fatalf("incorrect Gmail membership after updating labels: %+v", msg)
			}
			st.known, st.seen = st.seen, map[string]bool{}
		}
	})
}
func TestGraphDelta(t *testing.T) {
	box := model.Mailbox{Provider: "graph", Scope: "inbox"}
	client := &http.Client{Transport: transport(func(r *http.Request) (string, int) {
		if !strings.Contains(r.Header.Get("Prefer"), "ImmutableId") || r.Method != "GET" {
			t.Error("not read-only with stable ids")
		}
		switch r.URL.Path {
		case "/v1.0/me/mailFolders/inbox":
			return `{"id":"in"}`, 200
		case "/v1.0/me/mailFolders/in/messages/delta":
			if !strings.Contains(r.Header.Get("Prefer"), "odata.maxpagesize=100") {
				t.Error("missing Graph delta page size")
			}
			if r.URL.Query().Has("$skiptoken") {
				return `{"value":[],"@odata.deltaLink":"https://graph.microsoft.com/v1.0/me/update"}`, 200
			}
			if r.URL.Query().Get("$top") != "100" {
				t.Error("missing initial Graph delta page size")
			}
			return `{"value":[{"id":"a","receivedDateTime":"2025-01-01T00:00:00Z","from":{"emailAddress":{"address":"from@example.org"}},"body":{"contentType":"html","content":"<p>Hi</p>"}}],"@odata.nextLink":"https://graph.microsoft.com/v1.0/me/mailFolders/in/messages/delta?$skiptoken=page2"}`, 200
		case "/v1.0/me/messages/a":
			return `{"id":"a","parentFolderId":"in","receivedDateTime":"2025-01-01T00:00:00Z","from":{"emailAddress":{"address":"from@example.org"}},"body":{"contentType":"html","content":"<p>Hi</p>"}}`, 200
		case "/v1.0/me/messages/a/attachments":
			if strings.Contains(r.URL.Query().Get("$select"), "contentBytes") {
				t.Error("download during sync")
			}
			return `{"value":[{"id":"k","size":3,"@odata.type":"#microsoft.graph.referenceAttachment"}]}`, 200
		case "/v1.0/me/update":
			return `{"value":[{"id":"a","@removed":{"reason":"deleted"}}],"@odata.deltaLink":"https://graph.microsoft.com/v1.0/me/next"}`, 200
		default:
			t.Errorf("wrong endpoint %s", r.URL)
			return "", 404
		}
	})}
	p := cloud{box: box, client: client, token: oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "at"})}
	var got model.Message
	st := scan{box: box, seen: map[string]bool{}, publish: func(m model.Message) error { got = m; return nil }}
	cp, e := p.Sync(t.Context(), &st)
	if e != nil || got.Text != "Hi" || len(got.Attachments) != 1 || !got.Attachments[0].Reference {
		t.Fatal(got, e)
	}
	st.checkpoint = cp
	st.known = st.seen
	st.seen = map[string]bool{}
	if _, e = p.Sync(t.Context(), &st); e != nil || st.seen["a"] {
		t.Fatal("delta missed removal", e)
	}
}

func TestGraphDeltaConflictingPages(t *testing.T) {
	const live = `{"id":"a","receivedDateTime":"2025-01-01T00:00:00Z","changeKey":"v1"}`
	const removed = `{"id":"a","@removed":{"reason":"deleted"}}`
	const current = `{"id":"a","parentFolderId":"in","receivedDateTime":"2025-01-01T00:00:00Z","subject":"current"}`
	for _, tc := range []struct {
		name, first, second, detail string
		status                      int
		keep                        bool
	}{
		{"returned to inbox", live, removed, current, 200, true},
		{"removal first", removed, live, current, 200, true},
		{"repeated live record", live, live, current, 200, true},
		{"moved away", removed, live, strings.Replace(current, `"in"`, `"out"`, 1), 200, false},
		{"now a draft", live, removed, strings.Replace(current, `"subject"`, `"isDraft":true,"subject"`, 1), 200, false},
		{"deleted", live, removed, "", 404, false},
		{"retry", live, removed, "", 503, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reads := 0
			client := &http.Client{Transport: transport(func(r *http.Request) (string, int) {
				switch r.URL.Path {
				case "/v1.0/me/first":
					return `{"value":[` + tc.first + `],"@odata.nextLink":"` + graph + `second"}`, 200
				case "/v1.0/me/second":
					return `{"value":[` + tc.second + `],"@odata.deltaLink":"` + graph + `next"}`, 200
				case "/v1.0/me/messages/a":
					reads++
					return tc.detail, tc.status
				case "/v1.0/me/messages/a/attachments":
					return `{"value":[]}`, 200
				default:
					t.Fatalf("unexpected endpoint %s", r.URL)
					return "", 500
				}
			})}
			box := model.Mailbox{Provider: "graph", Scope: "inbox"}
			p := cloud{box: box, client: client, names: map[string]string{"in": "Inbox"}, token: oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "at"})}
			var got model.Message
			st := scan{
				box: box, known: map[string]bool{"a": true}, seen: map[string]bool{},
				checkpoint: encode(map[string]folderCheckpoint{"in": {graph + "first", "Inbox"}}),
				publish:    func(m model.Message) error { got = m; return nil },
			}
			if tc.second == live {
				st.resume = map[string]string{"a": encode([]string{"in", "Inbox", "v1"})}
			}
			cp, err := p.graphSync(t.Context(), &st, []string{"in"})
			if reads != 1 {
				t.Fatalf("expected one current-state read, got %d", reads)
			}
			if tc.status == 503 {
				if err == nil || cp != "" {
					t.Fatalf("failed read advanced checkpoint: %q, %v", cp, err)
				}
				return
			}
			if err != nil || !strings.Contains(cp, graph+"next") || st.seen["a"] != tc.keep || (got.Subject == "current") != tc.keep {
				t.Fatalf("checkpoint=%q seen=%v message=%+v err=%v", cp, st.seen, got, err)
			}
		})
	}
}
