package access

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/yuudi/mailslot/server/internal/model"
)

type fakeSync struct {
	refresh, downloads int
	attachmentErr      error
}

func (f *fakeSync) Refresh(context.Context, []string, bool) { f.refresh++ }
func (f *fakeSync) AttachmentStatus(context.Context, model.Message, model.Attachment) error {
	return f.attachmentErr
}
func (f *fakeSync) AttachmentRange(_ context.Context, _ model.Message, _ model.Attachment, offset, limit int) ([]byte, int64, error) {
	f.downloads++
	if f.attachmentErr != nil {
		return nil, 0, f.attachmentErr
	}
	const data = "abcde"
	if offset > len(data) {
		return nil, 0, model.ErrAttachmentOffset
	}
	return []byte(data[offset:min(offset+limit, len(data))]), int64(len(data)), nil
}

type fixture struct {
	t     *testing.T
	s     *Service
	h     http.Handler
	f     *fakeSync
	b     model.Mailbox
	token string
}

func setup(t *testing.T) *fixture {
	v, e := model.NewVault(base64.StdEncoding.EncodeToString(make([]byte, 32)))
	if e != nil {
		t.Fatal(e)
	}
	db, e := model.OpenDB(t.TempDir()+"/data", v)
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { db.Close() })
	f := &fakeSync{}
	s, e := New(db, f)
	if e != nil {
		t.Fatal(e)
	}
	mux := http.NewServeMux()
	s.Register(mux, mux)
	if _, e = db.Exec("INSERT INTO mailboxes(id,address,provider) VALUES('box','me@example.org','imap')"); e != nil {
		t.Fatal(e)
	}
	b, e := model.Lookup(db, "box")
	if e != nil {
		t.Fatal(e)
	}
	x := &fixture{t, s, mux, f, b, ""}
	x.token = x.createToken("default")
	return x
}
func (x *fixture) createToken(ruleSet string) string {
	return x.api("POST", "/api/tokens", object{"name": "test", "rule_set_id": ruleSet}).(object)["token"].(string)
}
func (x *fixture) api(method, path string, body any) any {
	x.t.Helper()
	data, _ := json.Marshal(body)
	w := httptest.NewRecorder()
	x.h.ServeHTTP(w, httptest.NewRequest(method, path, bytes.NewReader(data)))
	var result any
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &result) != nil {
		x.t.Fatalf("%s %s %d %s", method, path, w.Code, w.Body.String())
	}
	return result
}
func (x *fixture) set(action Action) {
	x.api("PUT", "/api/rule-sets/default", RuleSet{Name: "Default", All: true, Global: RuleGroup{Default: action}})
}
func (x *fixture) put(m model.Message) model.Message {
	x.t.Helper()
	if e := model.Publish(x.s.db, x.b, m); e != nil {
		x.t.Fatal(e)
	}
	var data []byte
	if e := x.s.db.QueryRow("SELECT data FROM messages WHERE remote_id=?", m.RemoteID).Scan(&data); e != nil {
		x.t.Fatal(e)
	}
	if e := json.Unmarshal(data, &m); e != nil {
		x.t.Fatal(e)
	}
	return m
}
func (x *fixture) rpc(method string, params object, code int) object {
	x.t.Helper()
	data, _ := json.Marshal(object{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	r := httptest.NewRequest("POST", "http://localhost/mcp", bytes.NewReader(data))
	r.Header.Set("Accept", "application/json, text/event-stream")
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Authorization", "Bearer "+x.token)
	w := httptest.NewRecorder()
	x.h.ServeHTTP(w, r)
	if w.Code != code {
		x.t.Fatalf("%d: %s", w.Code, w.Body.String())
	}
	if code != 200 {
		return nil
	}
	var v object
	if e := json.Unmarshal(w.Body.Bytes(), &v); e != nil || v["error"] != nil {
		x.t.Fatal(w.Body.String())
	}
	return v["result"].(object)
}
func (x *fixture) call(name string, args object) object {
	x.t.Helper()
	r := x.rpc("tools/call", object{"name": name, "arguments": args}, 200)
	if r["isError"] == true {
		x.t.Fatal(r)
	}
	return r["structuredContent"].(object)
}
func (x *fixture) fail(name string, args object, reason string) {
	x.t.Helper()
	r := x.rpc("tools/call", object{"name": name, "arguments": args}, 200)
	if r["isError"] != true || r["content"].([]any)[0].(object)["text"] != reason {
		x.t.Fatal(r)
	}
}

func TestDraftMessageSummary(t *testing.T) {
	x := setup(t)
	old := x.put(model.Message{RemoteID: "old", Subject: "İstanbul receipt", ReceivedAt: 10})
	newest := x.put(model.Message{
		RemoteID: "newest", Subject: "Other subject", From: "name@example.org",
		To: []string{"İSTANBUL"}, Text: "body", ReceivedAt: 20, ParseError: true,
	})
	if _, e := x.s.db.Exec("UPDATE mailboxes SET status='archived' WHERE id=?", x.b.ID); e != nil {
		t.Fatal(e)
	}
	const list = "/api/messages?summary=true&mailbox_id=box&rule_set_id=unsaved&limit=1"
	for _, tc := range []struct {
		query string
		total float64
		id    string
	}{
		{"", 2, newest.ID},
		{"&page=2", 2, old.ID},
		{"&page=3", 2, ""},
		{"&q=" + url.QueryEscape("İST"), 2, newest.ID},
		{"&q=" + url.QueryEscape("st") + "&page=2", 2, old.ID},
		{"&q=body", 1, newest.ID},
		{"&q=no-match", 0, ""},
	} {
		result := x.api("GET", list+tc.query, nil).(object)
		items := result["items"].([]any)
		if result["total"] != tc.total || len(result) != 2 {
			t.Fatalf("summary %q: %v", tc.query, result)
		}
		if tc.id == "" {
			if len(items) != 0 {
				t.Fatalf("expected empty summary %q: %v", tc.query, items)
			}
			continue
		}
		if len(items) != 1 {
			t.Fatalf("expected one message for %q: %v", tc.query, items)
		}
		item := items[0].(object)
		if item["id"] != tc.id || len(item) != 6 || item["mailbox_id"] != x.b.ID {
			t.Fatalf("metadata for %q: %v", tc.query, item)
		}
		if tc.id == newest.ID && (item["subject"] != newest.Subject || item["from"] != newest.From ||
			item["parse_error"] != newest.ParseError || item["received_at"] != float64(newest.ReceivedAt)) {
			t.Fatal(item)
		}
	}
	empty := x.api("GET", "/api/messages?summary=true&mailbox_id=missing", nil).(object)
	if empty["total"] != float64(0) || len(empty["items"].([]any)) != 0 {
		t.Fatal(empty)
	}
}

func TestPreviewUnsavedRuleSet(t *testing.T) {
	x := setup(t)
	m := x.put(model.Message{RemoteID: "preview", Subject: "draft match", Text: "body"})
	draft := RuleSet{
		Mailboxes: []string{x.b.ID}, PerMailbox: true,
		Global: RuleGroup{Rules: []Rule{{
			Name: "Draft", Enabled: true, Mode: "and", Action: Action{Kind: "allow"},
			Conditions: []Condition{{Field: "subject", Op: "regex", Value: "^draft"}},
		}}},
	}
	result := x.api("POST", "/api/preview", object{"id": m.ID, "rule_set": draft}).(object)
	trace := result["trace"].([]any)
	if result["decision"] != "allow" || result["visible"].(object)["body"] != m.Text ||
		len(trace) != 1 || trace[0].(object)["result"] != "match" {
		t.Fatal(result)
	}
	if saved := x.api("GET", "/api/messages/"+m.ID, nil).(object); saved["decision"] != "deny" {
		t.Fatal(saved)
	}
	draft.Name = "Draft"
	saved := x.api("POST", "/api/rule-sets", draft).(object)
	if saved["per_mailbox"] != true || len(saved["overrides"].(object)) != 0 {
		t.Fatal(saved)
	}
	draft.PerMailbox = false
	draft.Overrides = map[string]RuleGroup{x.b.ID: {}}
	saved = x.api("PUT", "/api/rule-sets/"+saved["id"].(string), draft).(object)
	if saved["per_mailbox"] != true || len(saved["overrides"].(object)) != 1 {
		t.Fatal(saved)
	}
	result = x.api("POST", "/api/preview", object{"id": m.ID, "rule_set": draft}).(object)
	if result["decision"] != "deny" {
		t.Fatal(result)
	}
}

func TestPreviewMailboxVisibility(t *testing.T) {
	x := setup(t)
	m := x.put(model.Message{RemoteID: "preview", ReceivedAt: 10, Subject: "receipt", Text: "local body"})
	rules := RuleSet{Name: "Default", All: true, Global: RuleGroup{Rules: []Rule{{
		Name: "Receipts", Enabled: true, Mode: "and", Action: Action{Kind: "allow"},
		Conditions: []Condition{{Field: "subject", Op: "exact", Value: m.Subject}},
	}}}}
	x.api("PUT", "/api/rule-sets/default", rules)
	for _, tc := range []struct {
		status, scope, blocked string
	}{
		{"archived", "all", "archived"},
		{"restoring", "all", "restoring"},
		{"pending", "all", "pending"},
		{"active", "inbox", "out_of_scope"},
		{"paused", "all", ""},
		{"active", "all", ""},
	} {
		t.Run(tc.status+"_"+tc.scope, func(t *testing.T) {
			if _, err := x.s.db.Exec("UPDATE mailboxes SET status=?,scope=? WHERE id=?", tc.status, tc.scope, x.b.ID); err != nil {
				t.Fatal(err)
			}
			decision, count := "deny", float64(0)
			if tc.blocked == "" {
				decision, count = "allow", 1
			}
			list := x.api("GET", "/api/messages", nil).(object)
			if list["visible"] != count || list["items"].([]any)[0].(object)["decision"] != decision {
				t.Fatal(list)
			}
			for _, detail := range []object{
				x.api("GET", "/api/messages/"+m.ID, nil).(object),
				x.api("POST", "/api/preview", object{"id": m.ID, "rule_set": rules}).(object),
			} {
				if detail["message"].(object)["text"] != m.Text || detail["trace"].([]any)[0].(object)["result"] != "match" ||
					detail["decision"] != decision || detail["blocked_by"] != tc.blocked || (detail["visible"] == nil) != (count == 0) {
					t.Fatal(detail)
				}
			}
		})
	}
}

func TestCursorReadErrorPreservesClientState(t *testing.T) {
	x := setup(t)
	x.set(Action{Kind: "allow"})
	x.put(model.Message{RemoteID: "a"})
	x.put(model.Message{RemoteID: "b"})
	cursors := map[string]object{}
	for _, tool := range []string{"list_emails", "search_emails", "get_email_changes"} {
		args := object{"limit": 1}
		if tool == "get_email_changes" {
			args["since"] = "1970-01-01"
		}
		cursors[tool] = object{"cursor": x.call(tool, args)["next_cursor"]}
	}
	// Simulate a storage failure without breaking authentication or losing cursors.
	if _, err := x.s.db.Exec("ALTER TABLE cursors RENAME TO offline"); err != nil {
		t.Fatal(err)
	}
	for tool, args := range cursors {
		x.fail(tool, args, "internal_error")
	}
	if _, err := x.s.db.Exec("ALTER TABLE offline RENAME TO cursors"); err != nil {
		t.Fatal(err)
	}
	for tool, args := range cursors {
		x.call(tool, args)
		x.fail(tool, object{"cursor": "missing"}, "cursor_expired")
	}
}

func TestMCP(t *testing.T) {
	x := setup(t)
	m := x.put(model.Message{RemoteID: "one", Subject: "secret subject", Text: "中文邮件 abc", HTML: "<p>你好世界</p>", ReceivedAt: 23, Attachments: []model.Attachment{{Name: "abc", RemoteID: "ref"}}})
	if tools := x.rpc("tools/list", object{}, 200)["tools"].([]any); len(tools) != 6 {
		t.Fatal(tools)
	}
	x.fail("get_email", object{"id": m.ID}, "not_found")
	x.fail("get_email", object{"id": "missing"}, "not_found")
	if x.f.refresh != 0 {
		t.Fatal("unauthorized refresh")
	}
	x.set(Action{Kind: "partial"})
	x.fail("get_attachment", object{"id": m.ID, "attachment_id": m.Attachments[0].ID}, "not_found")
	if x.f.refresh != 0 || x.f.downloads != 0 {
		t.Fatal("partial attachment fetched")
	}
	if v := x.call("get_email", object{"id": m.ID}); len(v) != 2 || v["received_at"] != date(23) {
		t.Fatal(v)
	}
	if v := x.call("list_mailboxes", object{}); len(v["mailboxes"].([]any)) > 0 {
		t.Fatal(v)
	}
	for _, q := range []object{{"query": "secret"}, {"query": "abc"}, {"has_attachment": true}, {"has_attachment": false}, {"mailbox_id": "box"}, {"query": "邮件"}} {
		if v := x.call("search_emails", q); len(v["emails"].([]any)) != 0 {
			t.Fatal(v)
		}
	}
	x.set(Action{Kind: "allow"})
	for _, word := range []string{"中文邮件", "中文", "SECRET"} {
		if v := x.call("search_emails", object{"query": word, "snippet_length": 0}); len(v["emails"].([]any)) != 1 || v["emails"].([]any)[0].(object)["snippet"] != nil {
			t.Fatal(v)
		}
	}
	if v := x.call("get_email", object{"id": m.ID, "offset": 1, "limit": 2}); v["body"] != "好世" || v["next_offset"] != float64(3) {
		t.Fatal(v)
	}
	if v := x.call("get_email", object{"id": m.ID, "format": "html"}); v["body"] != m.HTML {
		t.Fatal(v)
	}
	if v := x.call("get_attachment", object{"id": m.ID, "attachment_id": m.Attachments[0].ID, "offset": 1, "limit": 2}); v["data"] != "YmM=" {
		t.Fatal(v)
	}
}
func TestChanges(t *testing.T) {
	x := setup(t)
	x.set(Action{Kind: "partial", Fields: []string{"subject"}})
	m := x.put(model.Message{RemoteID: "one", Subject: "s", ReceivedAt: 3})
	x.put(model.Message{RemoteID: "two", ReceivedAt: 2})
	v := x.call("get_email_changes", object{"since": "1970-01-01", "limit": 1})
	if v["has_more"] != true || v["snapshot"] != true {
		t.Fatal(v)
	}
	x.put(model.Message{RemoteID: "three", ReceivedAt: 5})
	next := func(n int) {
		v = x.call("get_email_changes", object{"cursor": v["next_cursor"]})
		if len(v["upserts"].([]any)) != n {
			t.Fatal(v)
		}
	}
	next(1)
	if v["snapshot"] != true {
		t.Fatal(v)
	}
	next(1)
	if v["snapshot"] != false {
		t.Fatal(v)
	}
	m.Text = "changed"
	x.put(m)
	next(0)
	x.set(Action{Kind: "partial"})
	next(3)
	for _, u := range v["upserts"].([]any) {
		if len(u.(object)) != 2 {
			t.Fatal(v)
		}
	}
	if _, e := x.s.db.Exec("UPDATE mailboxes SET status='archived'"); e != nil {
		t.Fatal(e)
	}
	next(0)
	if len(v["removed"].([]any)) != 3 {
		t.Fatal(v)
	}
	next(0)
	if len(v["removed"].([]any)) != 0 {
		t.Fatal(v)
	}
}
func TestTokenIsolation(t *testing.T) {
	x := setup(t)
	x.set(Action{Kind: "allow"})
	for _, id := range []string{"one", "two", "three"} {
		x.put(model.Message{RemoteID: id, Text: "test"})
	}
	v := x.call("search_emails", object{"query": "test", "limit": 1})
	c := object{"cursor": v["next_cursor"]}
	if n := x.call("search_emails", c); n["has_more"] != true || n["emails"].([]any)[0].(object)["id"] == v["emails"].([]any)[0].(object)["id"] {
		t.Fatal(n)
	}
	x.fail("get_email_changes", c, "cursor_expired")
	x.token = x.createToken("default")
	x.fail("search_emails", c, "cursor_expired")
	id := x.api("GET", "/api/tokens", nil).([]any)[0].(object)["id"].(string)
	clone := x.api("POST", "/api/rule-sets/default/duplicate", object{"name": "copy"}).(object)
	if clone["token_count"] != float64(0) {
		t.Fatal(clone)
	}
	change := x.call("get_email_changes", object{"since": "1970-01-01"})
	x.api("PUT", "/api/tokens/"+id, object{"rule_set_id": clone["id"]})
	x.fail("get_email_changes", object{"cursor": change["next_cursor"]}, "cursor_expired")
	x.api("DELETE", "/api/rule-sets/"+clone["id"].(string)+"?confirm=true", nil)
	x.rpc("tools/list", object{}, 401)
	x.token = strings.Repeat("x", 32)
	x.rpc("tools/list", object{}, 401)
}
func TestUncertainty(t *testing.T) {
	m := model.Message{ParseError: true}
	b := model.Mailbox{ID: "box"}
	for _, tc := range []struct{ mode, box, want string }{{"and", "other", "allow"}, {"and", "box", "deny"}, {"or", "other", "deny"}, {"or", "box", "partial"}} {
		r := RuleSet{All: true, Global: RuleGroup{Default: Action{Kind: "allow"}, Rules: []Rule{{Name: "rule", Mode: tc.mode, Enabled: true, Action: Action{Kind: "partial"}, Conditions: []Condition{{Field: "text", Op: "regex", Value: "secret"}, {Field: "mailbox", Op: "exact", Value: tc.box}}}}}}
		if e := r.compile(); e != nil {
			t.Fatal(e)
		}
		if a := r.decide(m, b, nil); a.Kind != tc.want {
			t.Fatal(tc, a)
		}
		r.Overrides[b.ID] = RuleGroup{Default: deny}
		if a := r.decide(m, b, nil); a.Kind != "deny" {
			t.Fatal(a)
		}
		r.Global.Rules[0].Conditions[0].Value = "["
		if r.compile() == nil {
			t.Fatal("invalid regex accepted")
		}
	}
}

func TestVisibilityInvalidation(t *testing.T) {
	x := setup(t)
	m := x.put(model.Message{RemoteID: "one", Text: "secret"})
	verify := func(n int) {
		t.Helper()
		list := x.call("list_emails", object{})
		if len(list["emails"].([]any)) != n {
			t.Fatal(list)
		}
	}
	index := func() {
		t.Helper()
		if n, e := indexBatch(t.Context(), x.s.db); e != nil || n != 1 {
			t.Fatal(n, e)
		}
	}
	index()
	verify(0)
	x.api("PUT", "/api/rule-sets/default", RuleSet{Name: "Default", All: true, Global: RuleGroup{Default: Action{Kind: "allow"}, Rules: []Rule{{Enabled: true, Mode: "and", Action: deny, Conditions: []Condition{{Field: "text", Op: "contains", Value: "secret"}}}}}})
	index()
	verify(0)
	m.Text = "safe"
	x.put(m)
	verify(1)
	index()
	verify(1)
	x.set(deny)
	verify(0)
	index()
	verify(0)
}

func TestInFlightRevocation(t *testing.T) {
	for _, update := range []string{
		"UPDATE mailboxes SET status='archived'",
		"DELETE FROM messages",
		"UPDATE messages SET data=json_set(data,'$.subject','edited')",
		"UPDATE rule_sets SET version=version+1",
		"UPDATE tokens SET revoked=1",
	} {
		t.Run(update, func(t *testing.T) {
			x := setup(t)
			x.set(Action{Kind: "allow"})
			x.put(model.Message{RemoteID: "one", Text: "body"})
			p, err := x.s.authenticate(t.Context(), x.token)
			if err != nil {
				t.Fatal(err)
			}
			p.reads = map[string]string{}
			if _, err = x.s.list(t.Context(), p, listing{}, "list"); err != nil {
				t.Fatal(err)
			}
			if len(p.reads) != 1 || !x.s.valid(t.Context(), p) {
				t.Fatal("missing read set")
			}
			if _, err = x.s.db.Exec(update); err != nil {
				t.Fatal(err)
			}
			if x.s.valid(t.Context(), p) {
				t.Fatal("stale response survived revocation")
			}
		})
	}
}

func TestCursorExpiryAndPausedAccess(t *testing.T) {
	x := setup(t)
	x.set(Action{Kind: "allow"})
	m := x.put(model.Message{RemoteID: "one", Text: "正文"})
	if _, e := x.s.db.Exec("UPDATE mailboxes SET status='paused'"); e != nil {
		t.Fatal(e)
	}
	if v := x.call("get_email", object{"id": m.ID}); v["body"] != m.Text || v["format"] != "text" {
		t.Fatal(v)
	}
	changes := x.call("get_email_changes", object{"since": "1970-01-01"})
	if _, e := x.s.db.Exec("UPDATE cursors SET ts=unixepoch()-5184000"); e != nil {
		t.Fatal(e)
	}
	x.fail("get_email_changes", object{"cursor": changes["next_cursor"]}, "cursor_expired")
	x.token = x.api("POST", "/api/tokens", object{"rule_set_id": "default", "name": "expired", "expires_at": 1}).(object)["token"].(string)
	x.rpc("tools/list", object{}, 401)
	if x.f.refresh != 0 {
		t.Fatal("paused or unauthorized account refreshed")
	}
}

func TestOrderAddressAndQuotes(t *testing.T) {
	first := Rule{Enabled: true, Mode: "or", Action: Action{Kind: "partial"}, Conditions: []Condition{{Field: "text", Op: "regex", Value: "OTP|验证码"}}}
	second := Rule{Enabled: true, Mode: "and", Action: Action{Kind: "allow"}, Conditions: []Condition{{Field: "from", Op: "domain", Value: "EXAMPLE.org"}}}
	r := RuleSet{All: true, Global: RuleGroup{Rules: []Rule{first, second}}}
	if err := r.compile(); err != nil {
		t.Fatal(err)
	}
	m := model.Message{From: "Sender <sender@example.org>", Text: "Re: test\n> 验证码 1234"}
	b := model.Mailbox{ID: "box"}
	if a := r.decide(m, b, nil); a.Kind != "partial" {
		t.Fatal(a)
	}
	r.Global.Rules[0].Enabled = false
	if a := r.decide(m, b, nil); a.Kind != "allow" {
		t.Fatal(a)
	}
	m.From = "test@example.org.invalid"
	if a := r.decide(m, b, nil); a.Kind != "deny" {
		t.Fatal(a)
	}
}

func TestHistoryBranches(t *testing.T) {
	x := setup(t)
	x.set(Action{Kind: "allow"})
	a := x.put(model.Message{RemoteID: "A", ReceivedAt: 2})
	b := x.put(model.Message{RemoteID: "B", ReceivedAt: 1})
	start := x.call("get_email_changes", object{"since": "1970-01-01", "limit": 1})["next_cursor"]
	completed := x.call("get_email_changes", object{"cursor": start})["next_cursor"]
	if _, e := x.s.db.Exec("DELETE FROM messages WHERE id=?", b.ID); e != nil {
		t.Fatal(e)
	}
	branch := x.call("get_email_changes", object{"cursor": start})
	if len(branch["removed"].([]any)) != 0 || len(branch["upserts"].([]any)) != 0 {
		t.Fatal(branch)
	}
	if v := x.call("get_email_changes", object{"cursor": completed}); len(v["removed"].([]any)) != 1 || v["removed"].([]any)[0] != b.ID {
		t.Fatal(v)
	}
	if v := x.call("get_email_changes", object{"cursor": branch["next_cursor"]}); len(v["removed"].([]any)) != 0 {
		t.Fatal(v)
	}
	a.Text = "new"
	x.put(a)
	if v := x.call("get_email_changes", object{"cursor": completed}); len(v["upserts"].([]any)) != 1 || len(v["removed"].([]any)) != 1 {
		t.Fatal(v)
	}
}

func TestResetOverrides(t *testing.T) {
	x := setup(t)
	x.api("PUT", "/api/rule-sets/default", RuleSet{Name: "Default", Mailboxes: []string{"box"}, Overrides: map[string]RuleGroup{"box": {Default: Action{Kind: "allow"}}}})
	tx, e := x.s.db.Begin()
	if e != nil {
		t.Fatal(e)
	}
	defer tx.Rollback()
	if e = x.s.ResetOverrides(tx, "box"); e != nil {
		t.Fatal(e)
	}
	if e = tx.Commit(); e != nil {
		t.Fatal(e)
	}
	if r, e := x.s.ruleSet("default"); e != nil || len(r.Overrides) > 0 || !r.includes("box") {
		t.Fatal(r, e)
	}
}

func TestProxyHost(t *testing.T) {
	x := setup(t)
	s, err := New(x.s.db, x.f, "https://mail.example.org")
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(s.handler())
	defer server.Close()
	for _, tc := range []struct {
		host, origin string
		want         int
	}{
		{"mail.example.org", "https://mail.example.org", 200},
		{"mail.example.org", "https://untrusted.example.org", 403},
		{"other.example.org", "", 403},
		{"localhost", "", 200},
	} {
		req, err := http.NewRequest("POST", server.URL+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`))
		if err != nil {
			t.Fatal(err)
		}
		req.Host = tc.host
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+x.token)
		if tc.origin != "" {
			req.Header.Set("Origin", tc.origin)
		}
		resp, err := server.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != tc.want {
			t.Errorf("%v: got %d", tc, resp.StatusCode)
		}
	}
}
