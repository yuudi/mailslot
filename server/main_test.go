package main

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yuudi/mailslot/server/internal/model"
)

func TestAdministration(t *testing.T) {
	c := config{dir: t.TempDir(), base: "https://example.org", password: "fixture"}
	v, _ := model.NewVault(base64.StdEncoding.EncodeToString(make([]byte, 32)))
	db, err := model.OpenDB(c.dir, v)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	h, _, err := routes(c, db, v)
	if err != nil {
		t.Fatal(err)
	}
	var cookie *http.Cookie
	csrf := ""
	call := func(method, path, body string, status int) string {
		r := httptest.NewRequest(method, "https://example.org"+path, strings.NewReader(body))
		if cookie != nil {
			r.AddCookie(cookie)
		}
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-CSRF-Token", csrf)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		if rec.Code != status {
			t.Fatalf("%s %s got %d expected %d: %s", method, path, rec.Code, status, rec.Body)
		}
		if path == "/api/login" && status == 200 {
			cookie = rec.Result().Cookies()[0]
			if !cookie.HttpOnly || !cookie.Secure || cookie.SameSite != http.SameSiteStrictMode {
				t.Fatal("unsafe session")
			}
		}
		return rec.Body.String()
	}
	call("GET", "/healthz", "", 200)
	call("GET", "/api/stats", "", 401)
	call("GET", "/api/mailboxes", "", 401)
	call("GET", "/api/messages?summary=true", "", 401)
	call("POST", "/mcp", "{}", 401)
	call("POST", "/api/login", `{"username":"admin","password":"wrong"}`, 401)
	login := call("POST", "/api/login", `{"username":"admin","password":"fixture"}`, 200)
	call("POST", "/api/mailboxes", "{}", 403)
	var session map[string]string
	json.Unmarshal([]byte(login), &session)
	csrf = session["csrf"]
	restarted, _, err := routes(c, db, v)
	if err != nil {
		t.Fatal(err)
	}
	oldSession := httptest.NewRequest("GET", c.base+"/api/session", nil)
	oldSession.AddCookie(cookie)
	res := httptest.NewRecorder()
	restarted.ServeHTTP(res, oldSession)
	if res.Code != http.StatusUnauthorized {
		t.Fatalf("restarted service accepted an old session: %d", res.Code)
	}
	for _, path := range []string{"rule-sets", "tokens", "settings", "stats", "messages", "mailboxes", "session"} {
		call("GET", "/api/"+path, "", 200)
	}
	raw := call("POST", "/api/mailboxes", `{"provider":"gmail","address":"user@example.org"}`, 200)
	var b model.Mailbox
	if json.Unmarshal([]byte(raw), &b) != nil || b.Status != "pending" {
		t.Fatal(raw)
	}
	path := "/api/mailboxes/" + b.ID
	mailboxCount := func(status string, expected int64) {
		t.Helper()
		raw := call("GET", "/api/mailboxes", "", 200)
		var boxes []struct {
			model.Mailbox
			MessageCount *int64 `json:"message_count"`
		}
		if err := json.Unmarshal([]byte(raw), &boxes); err != nil || len(boxes) != 1 || boxes[0].ID != b.ID ||
			boxes[0].Status != status || boxes[0].MessageCount == nil || *boxes[0].MessageCount != expected {
			t.Fatalf("mailbox count for %s: %s", status, raw)
		}
	}
	mailboxCount("pending", 0)
	// Simulate the provider finishing authorization without network calls.
	if _, err = db.Exec("UPDATE mailboxes SET status='paused',secret=x'FF'"); err != nil {
		t.Fatal(err)
	}
	b, _ = model.Lookup(db, b.ID)
	for i, ts := range []int64{1, 86400, 86401} {
		folders := []string{"Inbox"}
		if i == 2 {
			folders = []string{"Other"}
		}
		if err = model.Publish(db, b, model.Message{RemoteID: model.ID(), Text: "fixture", ReceivedAt: ts, Folders: folders, Labels: []string{"Inbox"}}); err != nil {
			t.Fatal(err)
		}
	}
	edit := `{"provider":"gmail","address":"user@example.org","start_date":"1970-01-02","start_utc":86400,"scope":"inbox"`
	if !strings.Contains(call("PUT", path, edit+"}", 409), `"count":2`) {
		t.Fatal("bad removal count")
	}
	count := func(n int) {
		var got int
		if err := db.QueryRow("SELECT count(*) FROM messages_fts").Scan(&got); err != nil || got != n {
			t.Fatal(got, err)
		}
	}
	count(3)
	mailboxCount("paused", 3)
	call("PUT", path, edit+`,"confirm":true}`, 200)
	count(1)
	if err = model.Publish(db, b, model.Message{RemoteID: "old"}); err != model.ErrStale {
		t.Fatal(err)
	}
	call("POST", path+"/archive", "", 200)
	count(1)
	mailboxCount("archived", 1)
	var wiped bool
	if err = db.QueryRow("SELECT secret IS NULL FROM mailboxes").Scan(&wiped); err != nil || !wiped {
		t.Fatal("credential retained", err)
	}
	// Restoring with inheritance must drop overrides without changing scope.
	ruleSet := `{"id":"default","name":"Default","all":false,"mailboxes":["` + b.ID + `"],"global":{"default":{"kind":"deny"}},"overrides":{"` + b.ID + `":{"default":{"kind":"allow"}}}}`
	call("PUT", "/api/rule-sets/default", ruleSet, 200)
	call("POST", path+"/restore", `{"reset_overrides":true}`, 200)
	restored, e := model.Lookup(db, b.ID)
	if e != nil || restored.Status != "restoring" {
		t.Fatal(restored, e)
	}
	if got := call("GET", "/api/rule-sets", "", 200); strings.Count(got, b.ID) != 1 || strings.Contains(got, "allow") {
		t.Fatal(got)
	}
	call("DELETE", path, "", 409)
	call("DELETE", path+"?confirm=true", "", 200)
	count(0)
	call("POST", "/api/logout", "", 200)
	call("GET", "/api/session", "", 401)
}
func TestConfig(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("ADMIN_PASSWORD", "")
	if _, e := readConfig(); e == nil {
		t.Fatal("missing password accepted")
	}
	t.Setenv("ADMIN_PASSWORD", "pass")
	t.Setenv("BASE_URL", "https://example.org/subpath")
	if _, e := readConfig(); e == nil {
		t.Fatal("invalid base URL accepted")
	}
}

func TestDotEnvPrecedence(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("ADMIN_PASSWORD", "")
	t.Setenv("BASE_URL", "https://override.example.org")
	t.Setenv("LISTEN_ADDR", "")
	if err := os.Unsetenv("LISTEN_ADDR"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(".env", []byte("ADMIN_PASSWORD=file\nBASE_URL=https://file.example.org\nLISTEN_ADDR=127.0.0.1:7777\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := readConfig(); err == nil {
		t.Fatal(".env replaced explicitly empty password")
	}
	t.Setenv("ADMIN_PASSWORD", "override")
	c, err := readConfig()
	if err != nil || c.password != "override" || c.base != "https://override.example.org" || c.addr != "127.0.0.1:7777" {
		t.Fatalf("incorrect configuration precedence: %v", err)
	}
}

func TestScopeRestoredFromBackup(t *testing.T) {
	dir := t.TempDir()
	backup := t.TempDir()
	v, err := model.NewVault(base64.StdEncoding.EncodeToString(make([]byte, 32)))
	if err != nil {
		t.Fatal(err)
	}
	db, err := model.OpenDB(dir, v)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	c := config{dir: dir, base: "http://localhost:8080"}
	_, syncer, err := routes(c, db, v)
	if err != nil {
		t.Fatal(err)
	}
	a := mailboxAPI{db: db, vault: v, syncer: syncer}
	const date = "2026-01-02"
	start := time.Date(2026, 1, 2, 0, 0, 0, 0, time.FixedZone("fixture UTC+14", 14*3600)).Unix()
	body, err := json.Marshal(model.Mailbox{Provider: "gmail", Address: "user@example.org", Scope: "all", Interval: 3600, StartDate: date, StartUTC: start})
	if err != nil {
		t.Fatal(err)
	}
	res := httptest.NewRecorder()
	a.save(res, httptest.NewRequest("POST", "/api/mailboxes", strings.NewReader(string(body))))
	if res.Code != http.StatusOK {
		t.Fatalf("save scope failed: %d %s", res.Code, res.Body)
	}
	var b model.Mailbox
	if err = json.Unmarshal(res.Body.Bytes(), &b); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec("UPDATE mailboxes SET status='active' WHERE id=?", b.ID); err != nil {
		t.Fatal(err)
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "mailslot.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(backup, "mailslot.db"), data, 0600); err != nil {
		t.Fatal(err)
	}
	restored, err := model.OpenDB(backup, v)
	if err != nil {
		t.Fatal(err)
	}
	defer restored.Close()
	b, err = model.Lookup(restored, b.ID)
	if err != nil || b.StartDate != date || b.StartUTC != start {
		t.Fatalf("saved start changed on restore: %v, %s, %d", err, b.StartDate, b.StartUTC)
	}
	for _, ts := range []int64{start - 1, start} {
		if err = model.Publish(restored, b, model.Message{RemoteID: model.ID(), ReceivedAt: ts}); err != nil {
			t.Fatal(err)
		}
	}
	var received int64
	if err = restored.QueryRow("SELECT sum(received_at) FROM messages").Scan(&received); err != nil || received != start {
		t.Fatalf("expected only the boundary message: %d, %v", received, err)
	}
}
