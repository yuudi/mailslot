package main

import (
	"encoding/base64"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/yuudi/mailslot/server/internal/access"
	"github.com/yuudi/mailslot/server/internal/model"
)

func TestJSONStdoutOmitsMCPSecrets(t *testing.T) {
	const child = "MAILSLOT_TEST_LOG_CHILD"
	const search = "private-search-marker"
	const argument = "private-cursor-marker"
	const body = "private-message-body-marker"
	const rejected = "private-rejected-token-marker"
	const diagnostic = "private-http-diagnostic-marker"
	if os.Getenv(child) == "1" {
		slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, nil)))
		v, err := model.NewVault(base64.StdEncoding.EncodeToString(make([]byte, 32)))
		if err != nil {
			t.Fatal(err)
		}
		db, err := model.OpenDB(t.TempDir(), v)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		s, err := access.New(db, nil)
		if err != nil {
			t.Fatal(err)
		}
		router := http.NewServeMux()
		s.Register(router, router)
		call := func(method, path, payload, bearer string, status int) string {
			t.Helper()
			r := httptest.NewRequest(method, "http://localhost"+path, strings.NewReader(payload))
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set("Accept", "application/json, text/event-stream")
			r.Header.Set("Authorization", "Bearer "+bearer)
			w := httptest.NewRecorder()
			router.ServeHTTP(w, r)
			if w.Code != status {
				t.Fatalf("%s returned %d, want %d", path, w.Code, status)
			}
			return w.Body.String()
		}
		call("PUT", "/api/rule-sets/default", `{"name":"Default","all":true,"global":{"default":{"kind":"allow"}}}`, "", 200)
		raw := call("POST", "/api/tokens", `{"name":"log-fixture","rule_set_id":"default"}`, "", 200)
		var auth struct{ Token string }
		if err := json.Unmarshal([]byte(raw), &auth); err != nil || auth.Token == "" {
			t.Fatal("missing fixture token")
		}
		if _, err := db.Exec("INSERT INTO mailboxes(id,address,provider,status) VALUES('box','test@example.org','imap','paused')"); err != nil {
			t.Fatal(err)
		}
		box, err := model.Lookup(db, "box")
		if err != nil {
			t.Fatal(err)
		}
		if err := model.Publish(db, box, model.Message{RemoteID: "sample", Text: body + " " + search}); err != nil {
			t.Fatal(err)
		}

		request := func(tool, args, token string, status int) string {
			return call("POST", "/mcp", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"`+tool+`","arguments":`+args+`}}`, token, status)
		}
		if result := request("search_emails", `{"query":"`+search+`"}`, auth.Token, 200); !strings.Contains(result, body) {
			t.Fatal("search response did not contain fixture body")
		}
		if result := request("search_emails", `{"cursor":"`+argument+`"}`, auth.Token, 200); !strings.Contains(result, "cursor_expired") {
			t.Fatal("invalid cursor was not rejected")
		}
		request("search_emails", `{"query":"`+search+`"}`, rejected, 401)
		safeLog{}.Write([]byte(diagnostic))
		// Pass the generated secret to the parent over a separate file so it
		// need never appear in stdout, even if a test assertion fails.
		if err := os.WriteFile(os.Getenv("MAILSLOT_TEST_TOKEN_FILE"), []byte(auth.Token), 0600); err != nil {
			t.Fatal(err)
		}
		return
	}

	tokenPath := t.TempDir() + "/token"
	cmd := exec.Command(os.Args[0], "-test.run=^TestJSONStdoutOmitsMCPSecrets$")
	cmd.Env = append(os.Environ(), child+"=1", "MAILSLOT_TEST_TOKEN_FILE="+tokenPath)
	stdout, err := cmd.Output()
	if err != nil {
		t.Fatal("log fixture failed", err, string(stdout))
	}
	token, err := os.ReadFile(tokenPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{string(token), search, argument, body, rejected, diagnostic} {
		if strings.Contains(string(stdout), secret) {
			t.Fatal("JSON stdout contained a sensitive fixture value")
		}
	}
	var success, expired, genericError bool
	for _, line := range strings.Split(strings.TrimSpace(string(stdout)), "\n") {
		if line == "PASS" {
			continue
		}
		var record map[string]any
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatal("expected structured JSON on stdout", err)
		}
		switch record["msg"] {
		case "mcp":
			if record["tool"] != "search_emails" || record["token"] != "log-fixture" || record["rule_set"] != "Default" {
				t.Fatal("missing MCP log metadata", record)
			}
			success = success || record["status"] == "success"
			expired = expired || record["status"] == "cursor_expired"
		case "HTTP server error":
			genericError = true
		}
	}
	if !success || !expired || !genericError {
		t.Fatal("missing expected stdout log records", success, expired, genericError)
	}
}
