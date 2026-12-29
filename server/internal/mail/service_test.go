package mail

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
	"github.com/emersion/go-imap/v2/imapserver"
	"github.com/emersion/go-imap/v2/imapserver/imapmemserver"
	"github.com/yuudi/mailslot/server/internal/model"
	"golang.org/x/oauth2"
)

func service(t *testing.T) *Service {
	t.Helper()
	dir := t.TempDir()
	os.Chmod(dir, 0700)
	vault, e := model.NewVault(base64.StdEncoding.EncodeToString(make([]byte, 32)))
	if e != nil {
		t.Fatal(e)
	}
	db, e := model.OpenDB(dir, vault)
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { db.Close() })
	s, e := New(db, vault, dir, "https://localhost")
	if e != nil {
		t.Fatal(e)
	}
	secret, _ := vault.Seal([]byte("pass"))
	if _, e = db.Exec("INSERT INTO mailboxes(id,address,provider,secret) VALUES('m','m@example.org','imap',?)", secret); e != nil {
		t.Fatal(e)
	}
	return s
}

type fake struct {
	calls, downloads atomic.Int32
	sync             func(*scan) error
}

func (f *fake) Connect(context.Context, model.Mailbox, []byte) (MailProvider, error) { return f, nil }
func (f *fake) Test(context.Context) (string, error)                                 { return "remote-identity", nil }
func (f *fake) Folders(context.Context) ([]string, error)                            { return []string{"INBOX"}, nil }
func (f *fake) Close() error                                                         { return nil }
func (f *fake) Sync(ctx context.Context, st *scan) (string, error) {
	f.calls.Add(1)
	return "cp", f.sync(st)
}
func (f *fake) Download(ctx context.Context, id, key string, w io.Writer) error {
	f.downloads.Add(1)
	_, e := io.WriteString(w, "1234")
	return e
}
func storedMessage(t *testing.T, s *Service, key string) model.Message {
	t.Helper()
	var data []byte
	if e := s.db.QueryRow("SELECT data FROM messages WHERE remote_id=?", key).Scan(&data); e != nil {
		t.Fatal(e)
	}
	var m model.Message
	if e := json.Unmarshal(data, &m); e != nil {
		t.Fatal(e)
	}
	return m
}
func TestSyncLifecycle(t *testing.T) {
	s := service(t)
	started, finish := make(chan struct{}), make(chan struct{})
	f := &fake{sync: func(st *scan) error {
		close(started)
		<-finish
		return st.emit(model.Message{RemoteID: "one", ReceivedAt: 3, HTML: "<div>消息</div><blockquote>quote</blockquote>"})
	}}
	s.auth = f
	done := s.schedule("m", false, true)
	<-started
	if done == nil || done != s.schedule("m", true, false) {
		t.Fatal("simultaneous refresh not shared")
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Millisecond)
	defer cancel()
	s.Refresh(ctx, []string{"m"}, false)
	close(finish)
	<-done
	m := storedMessage(t, s, "one")
	if m.Text != "消息\nquote" {
		t.Errorf("quote missing: %q", m.Text)
	}
	s.Refresh(t.Context(), []string{"m"}, false)
	if f.calls.Load() != 1 {
		t.Fatal("cooldown ignored")
	}
	f.sync = func(st *scan) error {
		if st.checkpoint != "cp" {
			t.Error("resume checkpoint missing")
		}
		return errors.New("interrupted")
	}
	s.Refresh(t.Context(), []string{"m"}, true)
	if storedMessage(t, s, "one").ID != m.ID {
		t.Fatal("failed sync removed mail")
	}
	s.db.Exec("UPDATE mailboxes SET status='paused', version=version+1")
	f.sync = func(st *scan) error { return nil }
	s.Refresh(t.Context(), []string{"m"}, false)
	if f.calls.Load() != 2 {
		t.Fatal("paused sync")
	}
	s.Refresh(t.Context(), []string{"m"}, true)
	var n int
	if e := s.db.QueryRow("SELECT count(*) FROM messages").Scan(&n); e != nil || n != 0 {
		t.Fatal("mirror failed")
	}
	b, _ := model.Lookup(s.db, "m")
	if b.Status != "paused" {
		t.Fatal("manual sync resumed mailbox")
	}
	f.sync = func(st *scan) error {
		s.db.Exec("UPDATE mailboxes SET status='archived',version=version+1,secret=NULL")
		return st.emit(model.Message{RemoteID: "late"})
	}
	s.Refresh(t.Context(), []string{"m"}, true)
	if e := s.db.QueryRow("SELECT count(*) FROM messages").Scan(&n); e != nil || n != 0 {
		t.Fatal("stale publication")
	}
}

func TestRefreshSharesWaitBudget(t *testing.T) {
	s := service(t)
	if _, err := s.db.Exec(`INSERT INTO mailboxes(id,address,provider,secret)
 SELECT 'other','other@example.org',provider,secret FROM mailboxes WHERE id='m'`); err != nil {
		t.Fatal(err)
	}
	started := make(chan string, 2)
	finish := make(chan struct{})
	var jobs []chan struct{}
	t.Cleanup(func() {
		close(finish)
		for _, done := range jobs {
			<-done
		}
	})
	s.auth = &fake{sync: func(st *scan) error {
		started <- st.box.ID
		<-finish
		return st.emit(model.Message{RemoteID: st.box.ID})
	}}
	returned := make(chan struct{})
	start := time.Now()
	go func() {
		s.Refresh(t.Context(), []string{"m", "other"}, false)
		close(returned)
	}()
	startDeadline := time.After(2 * time.Second)
	for range 2 {
		select {
		case id := <-started:
			jobs = append(jobs, s.schedule(id, false, false))
		case <-startDeadline:
			t.Fatal("mailbox refreshes did not start concurrently")
		}
	}
	select {
	case <-returned:
		if time.Since(start) < 5*time.Second {
			t.Fatal("refresh returned before its wait budget elapsed")
		}
	case <-time.After(time.Until(start.Add(7 * time.Second))):
		t.Fatal("refresh waited longer than the shared budget")
	}
	for _, done := range jobs {
		select {
		case <-done:
			t.Fatal("refresh stopped a background job")
		default:
		}
	}
}

func TestRestoreWithWrongIdentityKeepsMailboxClosed(t *testing.T) {
	s := service(t)
	b, err := model.Lookup(s.db, "m")
	if err != nil {
		t.Fatal(err)
	}
	if err = model.Publish(s.db, b, model.Message{RemoteID: "existing"}); err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec("UPDATE mailboxes SET status='restoring',identity='original',version=version+1 WHERE id='m'"); err != nil {
		t.Fatal(err)
	}
	f := new(fake)
	s.auth = f
	if done := s.schedule("m", true, false); done != nil {
		<-done
	} else {
		t.Fatal("restore was not attempted")
	}
	b, err = model.Lookup(s.db, "m")
	if err != nil || b.Status != "restoring" || b.Complete || b.Identity != "original" || f.calls.Load() != 0 {
		t.Fatalf("restore continued after the wrong identity: %+v (%v)", b, err)
	}
	storedMessage(t, s, "existing")
}
func setConfig(t *testing.T, s *Service, body string) {
	t.Helper()
	w := httptest.NewRecorder()
	s.putSettings(w, httptest.NewRequest("PUT", "/api/settings", strings.NewReader(body)))
	if w.Code != 200 || strings.Contains(w.Body.String(), "sensitive") {
		t.Fatalf("invalid settings response %s", w.Body)
	}
}
func TestCache(t *testing.T) {
	s := service(t)
	f := &fake{sync: func(*scan) error { return errors.New("interrupted") }}
	s.auth = f
	b, _ := model.Lookup(s.db, "m")
	if e := model.Publish(s.db, b, model.Message{RemoteID: "x", Attachments: []model.Attachment{{RemoteID: "part"}, {RemoteID: "other"}, {RemoteID: "too-big", Size: 10}}}); e != nil {
		t.Fatal(e)
	}
	m := storedMessage(t, s, "x")
	setConfig(t, s, `{"max_attachment":3,"max_cache":4}`)
	get := func(i int) error { _, _, e := s.AttachmentRange(t.Context(), m, m.Attachments[i], 0, 4); return e }
	if get(0) == nil || get(2) == nil || f.downloads.Load() != 1 {
		t.Fatal("size bypass")
	}
	setConfig(t, s, `{"max_attachment":5}`)
	for _, i := range []int{0, 0, 1} {
		if e := get(i); e != nil {
			t.Fatal(e)
		}
	}
	if f.downloads.Load() != 3 {
		t.Fatal("didn't reuse")
	}
	s.Refresh(t.Context(), []string{"m"}, true)
	if get(1) != nil || f.downloads.Load() != 3 {
		t.Fatal("failed sync discarded a cached attachment")
	}
	if _, e := os.Stat(filepath.Join(s.dir, "attachments", m.Attachments[0].ID)); !os.IsNotExist(e) {
		t.Fatal("LRU failed")
	}
	s.db.Exec("UPDATE mailboxes SET status='archived',secret=NULL,version=version+1")
	secret, err := s.vault.Seal([]byte("pass"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec(`INSERT INTO mailboxes(id,address,provider,secret) VALUES('active','active@example.org','imap',?)`, secret); err != nil {
		t.Fatal(err)
	}
	active, err := model.Lookup(s.db, "active")
	if err != nil {
		t.Fatal(err)
	}
	if err = model.Publish(s.db, active, model.Message{RemoteID: "active", Attachments: []model.Attachment{{RemoteID: "part"}}}); err != nil {
		t.Fatal(err)
	}
	activeMail := storedMessage(t, s, "active")
	if _, _, err = s.AttachmentRange(t.Context(), activeMail, activeMail.Attachments[0], 0, 4); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{m.Attachments[1].ID, activeMail.Attachments[0].ID} {
		if _, err = os.Stat(filepath.Join(s.dir, "attachments", id)); err != nil {
			t.Fatal(err)
		}
	}
	s.cleanup(true)
	if get(0) == nil || get(1) != nil || f.downloads.Load() != 4 {
		t.Fatal("archived cache/download policy")
	}
	if _, err = os.Stat(filepath.Join(s.dir, "attachments", activeMail.Attachments[0].ID)); !os.IsNotExist(err) {
		t.Fatal("active cache clear retained attachment", err)
	}
	s.db.Exec("DELETE FROM mailboxes")
	s.cleanup(false)
	files, _ := os.ReadDir(filepath.Join(s.dir, "attachments"))
	if len(files) != 0 {
		t.Fatal("orphan retained")
	}
}

type transport func(*http.Request) (string, int)

func (fn transport) RoundTrip(r *http.Request) (*http.Response, error) {
	data, status := fn(r)
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(data)), Header: http.Header{"Content-Type": []string{"application/json"}}}, nil
}
func TestOAuthAndHistory(t *testing.T) {
	s := service(t)
	s.db.Exec("UPDATE mailboxes SET provider='gmail',status='pending',secret=NULL")
	setConfig(t, s, `{"google":{"client_id":"myapp","client_secret":"sensitive"}}`)
	api, public := http.NewServeMux(), http.NewServeMux()
	s.Register(api, public)
	w := httptest.NewRecorder()
	api.ServeHTTP(w, httptest.NewRequest("POST", "/api/oauth/m", nil))
	var link map[string]string
	json.Unmarshal(w.Body.Bytes(), &link)
	u, e := url.Parse(link["url"])
	if e != nil || u.Query().Get("state") == "" || !strings.Contains(u.Query().Get("scope"), "openid") {
		t.Fatal(w.Body)
	}
	var reads atomic.Int32
	s.client.Transport = transport(func(r *http.Request) (string, int) {
		if r.URL.Host == "oauth2.googleapis.com" {
			if r.FormValue("code_verifier") == "" && r.FormValue("refresh_token") != "rt" {
				t.Error("missing PKCE or refresh token")
			}
			return `{"access_token":"at","refresh_token":"rt","expires_in":3600,"token_type":"Bearer"}`, 200
		}
		if r.Header.Get("Authorization") != "Bearer at" || r.Method != "GET" {
			t.Error("invalid auth or write")
		}
		switch r.URL.Scheme + "://" + r.URL.Host + r.URL.Path {
		case userInfo:
			return `{"sub":"google-1"}`, 200
		case gmail + "profile":
			return `{"emailAddress":"m@example.org","historyId":"41"}`, 200
		case gmail + "labels":
			return `{"labels":[{"id":"INBOX","name":"Inbox"}]}`, 200
		case gmail + "messages":
			return `{"messages":[{"id":"42"}]}`, 200
		case gmail + "messages/42":
			if reads.Add(1) > 1 {
				return "", 404
			}
			return `{"id":"42","internalDate":"35000","labelIds":["INBOX"],"payload":{"mimeType":"multipart/mixed","headers":[{"name":"From","value":"sender@example.com"}],"parts":[{"mimeType":"text/plain","body":{"data":"aGVsbG8="}},{"mimeType":"application/pdf","filename":"file","body":{"attachmentId":"pdf","size":33}}]}}`, 200
		case gmail + "history":
			if r.URL.Query().Get("startHistoryId") != "41" {
				t.Error("wrong checkpoint")
			}
			return `{"history":[{"messages":[{"id":"42"}]}],"historyId":"43"}`, 200
		default:
			t.Errorf("unexpected request: %s", r.URL.Path)
			return "", 500
		}
	})
	callback := func() int {
		w = httptest.NewRecorder()
		public.ServeHTTP(w, httptest.NewRequest("GET", "/oauth/google?code=x&state="+u.Query().Get("state"), nil))
		return w.Code
	}
	if callback() != 303 || callback() != 400 {
		t.Fatal("callback failed or replayed")
	}
	s.Refresh(t.Context(), []string{"m"}, false)
	m := storedMessage(t, s, "42")
	if m.Text != "hello" || m.ReceivedAt != 35 || len(m.Attachments) != 1 || m.ParseError {
		t.Fatalf("bad message %+v", m)
	}
	b, _ := model.Lookup(s.db, "m")
	if b.Status != "active" || b.Identity != "google-1" {
		t.Fatal("identity not persisted")
	}
	expired, _ := s.vault.Seal([]byte(encode(oauth2.Token{RefreshToken: "rt"})))
	s.db.Exec("UPDATE mailboxes SET secret=?", expired)
	s.Refresh(t.Context(), []string{"m"}, true)
	var n int
	if e := s.db.QueryRow("SELECT count(*) FROM messages").Scan(&n); e != nil || n != 0 {
		t.Fatal("history deletion failed")
	}
	b.Identity = "different"
	if s.attach(t.Context(), authorization{box: b}, &oauth2.Token{AccessToken: "at", RefreshToken: "rt"}) != oauthAccountDiffers {
		t.Fatal("restored wrong principal")
	}
}

func TestMicrosoftDefaultApplication(t *testing.T) {
	original := microsoftClientID
	t.Cleanup(func() { microsoftClientID = original })
	microsoftClientID = ""
	s := service(t)
	setConfig(t, s, `{"max_attachment":1024}`)
	if _, _, err := s.oauthConfig("graph"); err == nil {
		t.Fatal("build without a client ID enabled Microsoft OAuth")
	}
	if _, err := s.db.Exec("UPDATE mailboxes SET provider='graph' WHERE id='m'"); err != nil {
		t.Fatal(err)
	}
	microsoftClientID = "built-in"
	checkApp := func(id, secret string, device bool) {
		t.Helper()
		app, gotDevice, err := s.oauthConfig("graph")
		if err != nil || app.ClientID != id || app.ClientSecret != secret || gotDevice != device {
			t.Fatal("unexpected effective Microsoft application", err)
		}
	}
	checkApp("built-in", "", true)
	w := httptest.NewRecorder()
	s.getSettings(w, httptest.NewRequest("GET", "/api/settings", nil))
	var cfg settings
	if err := json.Unmarshal(w.Body.Bytes(), &cfg); err != nil || !cfg.Microsoft.Configured || cfg.Microsoft.ClientID != "" || cfg.Microsoft.DefaultClientID != "built-in" {
		t.Fatalf("unexpected settings response %s", w.Body)
	}
	setConfig(t, s, w.Body.String())
	stored, err := s.settings()
	if err != nil || stored.Microsoft.ClientID != "" || stored.Microsoft.DefaultClientID != "" {
		t.Fatal("settings save persisted the built-in ID", err)
	}
	var hasSecret bool
	if err = s.db.QueryRow("SELECT secret IS NOT NULL FROM mailboxes WHERE id='m'").Scan(&hasSecret); err != nil || !hasSecret {
		t.Fatal("settings save cleared the mailbox credentials", err)
	}
	setConfig(t, s, `{"microsoft":{"client_id":"own-device","device":true}}`)
	checkApp("own-device", "", true)
	var lastError string
	if err = s.db.QueryRow("SELECT secret IS NOT NULL,last_error FROM mailboxes WHERE id='m'").Scan(&hasSecret, &lastError); err != nil || hasSecret || lastError != "reauthorize" {
		t.Fatal("switching applications did not clear the mailbox credentials", err)
	}
	setConfig(t, s, `{"microsoft":{"client_id":"own-web","client_secret":"sensitive","device":false}}`)
	checkApp("own-web", "sensitive", false)
	setConfig(t, s, `{"microsoft":{"client_id":"","device":false}}`)
	if _, _, err := s.oauthConfig("graph"); err == nil {
		t.Fatal("Microsoft Web OAuth used the public client ID")
	}
	setConfig(t, s, `{"microsoft":{"client_id":"own-device","device":true}}`)
	if _, err := s.db.Exec("UPDATE mailboxes SET secret=?,last_error='' WHERE id='m'", []byte("token")); err != nil {
		t.Fatal(err)
	}
	setConfig(t, s, `{"microsoft":{"client_id":"","device":true}}`)
	checkApp("built-in", "", true)
	if err = s.db.QueryRow("SELECT secret IS NOT NULL,last_error FROM mailboxes WHERE id='m'").Scan(&hasSecret, &lastError); err != nil || hasSecret || lastError != "reauthorize" {
		t.Fatal("restoring the built-in application did not clear the mailbox credentials", err)
	}
}

func TestMicrosoftWebOAuthDiagnostics(t *testing.T) {
	s := service(t)
	if _, err := s.db.Exec("UPDATE mailboxes SET provider='graph',status='pending',secret=NULL"); err != nil {
		t.Fatal(err)
	}
	setConfig(t, s, `{"microsoft":{"client_id":"app","client_secret":"private-secret","device":false}}`)
	api, public := http.NewServeMux(), http.NewServeMux()
	s.Register(api, public)
	const callback = "/oauth/microsoft"
	for _, tc := range []struct {
		name, params, body, profile string
		status                      int
		want                        oauthFailure
	}{
		{name: "device portal error", params: "?error=invalid_request&error_description=private-description", want: oauthUnexpected},
		{name: "missing state", params: "?code=private-code", want: oauthMissingState},
		{name: "wrong state", params: "?code=private-code&state=bad-state", want: oauthInvalidState},
		{name: "duplicate state", params: "?code=private-code&state={state}&state=bad-state", want: oauthInvalidState},
		{name: "provider error", params: "?error=invalid_request&error_description=private-description&code=private-code&state={state}", want: oauthProviderError},
		{name: "missing code", params: "?state={state}", want: oauthMissingCode},
		{name: "duplicate code", params: "?state={state}&code=private-code&code=private-code", want: oauthMissingCode},
		{name: "token rejected", params: "?state={state}&code=private-code", body: `{"error":"invalid_grant","error_description":"private-description"}`, status: 400, want: oauthGrantRejected},
		{name: "unknown provider code", params: "?state={state}&code=private-code", body: `{"error":"private-error"}`, status: 400, want: oauthExchangeFailed},
		{name: "missing refresh token", params: "?state={state}&code=private-code", body: `{"access_token":"private-token"}`, status: 200, want: oauthNoRefreshToken},
		{name: "wrong account", params: "?state={state}&code=private-code", body: `{"access_token":"private-token","refresh_token":"private-refresh"}`, profile: `{"id":"wrong-id","mail":"other@example.org"}`, status: 200, want: oauthAccountDiffers},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			api.ServeHTTP(w, httptest.NewRequest("POST", "/api/oauth/m", nil))
			var link map[string]string
			if err := json.Unmarshal(w.Body.Bytes(), &link); err != nil || w.Code != 200 {
				t.Fatalf("start Web OAuth: %d, %v", w.Code, err)
			}
			u, err := url.Parse(link["url"])
			if err != nil || u.Query().Get("state") == "" || u.Query().Get("response_type") != "code" || u.Query().Get("response_mode") != "query" || u.Query().Get("code_challenge") == "" {
				t.Fatal("missing Web OAuth parameters")
			}
			tokenRequests := 0
			s.client.Transport = transport(func(r *http.Request) (string, int) {
				switch r.URL.Path {
				case "/common/oauth2/v2.0/token":
					tokenRequests++
					if r.FormValue("code_verifier") == "" || r.FormValue("redirect_uri") != s.base+callback {
						t.Error("missing PKCE verifier or redirect URI")
					}
					return tc.body, tc.status
				case "/v1.0/me/":
					return tc.profile, 200
				default:
					t.Error("unexpected OAuth request")
					return "", 500
				}
			})
			w = httptest.NewRecorder()
			public.ServeHTTP(w, httptest.NewRequest("GET", callback+strings.ReplaceAll(tc.params, "{state}", u.Query().Get("state")), nil))
			var data map[string]string
			if err := json.Unmarshal(w.Body.Bytes(), &data); err != nil || w.Code != http.StatusBadRequest || data["error"] != string(tc.want) || data["message"] == "" {
				t.Fatalf("invalid callback response: %d %s", w.Code, w.Body)
			}
			if w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Referrer-Policy") != "no-referrer" || strings.Contains(w.Body.String(), "private-") {
				t.Fatal("unsafe callback response")
			}
			if (tc.status == 0 && tokenRequests != 0) || (tc.status != 0 && tokenRequests != 1) {
				t.Fatalf("unexpected token requests: %d", tokenRequests)
			}
			if tc.want == oauthGrantRejected && data["provider_error"] != "invalid_grant" {
				t.Fatal("missing safe provider error")
			}
		})
	}
}

func TestDeviceCodeFlow(t *testing.T) {
	t.Run("common", func(t *testing.T) {
		testDeviceCodeFlow(t, "/common", "", "https://login.microsoft.com/device", false)
	})
	t.Run("personal", func(t *testing.T) {
		testDeviceCodeFlow(t, "/consumers", "?account=personal", "https://www.microsoft.com/link", false)
	})
	t.Run("denied", func(t *testing.T) {
		testDeviceCodeFlow(t, "/consumers", "?account=personal", "https://www.microsoft.com/link", true)
	})
}

func testDeviceCodeFlow(t *testing.T, tenant, query, verificationURL string, denied bool) {
	s := service(t)
	s.db.Exec("UPDATE mailboxes SET provider='graph',status='paused',secret=NULL")
	setConfig(t, s, `{"microsoft":{"client_id":"app","client_secret":"web-secret","device":true}}`)
	allowToken := make(chan struct{})
	s.client.Transport = transport(func(r *http.Request) (string, int) {
		switch r.URL.Path {
		case tenant + "/oauth2/v2.0/devicecode":
			if err := r.ParseForm(); err != nil {
				t.Error(err)
			}
			if r.Method != http.MethodPost || r.URL.Host != "login.microsoftonline.com" ||
				r.PostForm.Get("client_id") != "app" || !strings.Contains(r.PostForm.Get("scope"), "Mail.Read") ||
				r.PostForm.Has("client_secret") || r.PostForm.Has("redirect_uri") || r.PostForm.Has("response_type") {
				t.Error("unexpected device authorization request")
			}
			return `{"device_code":"private","user_code":"USER","verification_uri":` + encode(verificationURL) + `,"expires_in":100,"interval":1}`, 200
		case tenant + "/oauth2/v2.0/token":
			if err := r.ParseForm(); err != nil {
				t.Error(err)
			}
			if r.Method != http.MethodPost || r.URL.Host != "login.microsoftonline.com" || r.PostForm.Get("client_id") != "app" ||
				r.PostForm.Has("client_secret") || r.PostForm.Has("redirect_uri") || r.PostForm.Has("response_type") {
				t.Error("unexpected device token request")
			}
			if r.PostForm.Get("grant_type") == "refresh_token" {
				if r.PostForm.Get("refresh_token") != "rt" {
					t.Error("unexpected refresh token")
				}
				return `{"access_token":"new-at","refresh_token":"new-rt","expires_in":3600}`, 200
			}
			if r.PostForm.Get("grant_type") != "urn:ietf:params:oauth:grant-type:device_code" || r.PostForm.Get("device_code") != "private" {
				t.Error("unexpected device grant")
			}
			<-allowToken
			if denied {
				return `{"error":"authorization_declined","error_description":"private-provider-detail"}`, http.StatusBadRequest
			}
			return `{"access_token":"at","refresh_token":"rt","expires_in":3600}`, 200
		case "/v1.0/me/":
			return `{"id":"ms-1","mail":"m@example.org"}`, 200
		default:
			t.Error("wrong endpoint", r.URL.Path)
			return "", 500
		}
	})
	api := http.NewServeMux()
	s.Register(api, http.NewServeMux())
	w := httptest.NewRecorder()
	api.ServeHTTP(w, httptest.NewRequest("POST", "/api/oauth/m?account=arbitrary", nil))
	if w.Code != http.StatusBadRequest {
		t.Fatal(w.Body)
	}
	w = httptest.NewRecorder()
	api.ServeHTTP(w, httptest.NewRequest("POST", "/api/oauth/m"+query, nil))
	var response map[string]string
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil || w.Code != http.StatusOK ||
		len(response) != 3 || response["url"] != verificationURL || response["code"] != "USER" || response["attempt_id"] == "" {
		close(allowToken)
		t.Fatal(w.Body)
	}
	statusURL := "/api/oauth/device/" + response["attempt_id"]
	w = httptest.NewRecorder()
	api.ServeHTTP(w, httptest.NewRequest("GET", statusURL, nil))
	close(allowToken)
	if w.Code != http.StatusOK || strings.TrimSpace(w.Body.String()) != `{"status":"pending"}` {
		t.Fatal(w.Body)
	}
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		w = httptest.NewRecorder()
		api.ServeHTTP(w, httptest.NewRequest("GET", statusURL, nil))
		var status map[string]string
		if err := json.Unmarshal(w.Body.Bytes(), &status); err != nil || w.Code != http.StatusOK {
			t.Fatal(w.Body)
		}
		if status["status"] == "pending" {
			time.Sleep(20 * time.Millisecond)
			continue
		}
		if denied {
			if status["status"] != "failed" || status["error"] != string(oauthDenied) || strings.Contains(w.Body.String(), "private-provider-detail") {
				t.Fatal(w.Body)
			}
			return
		}
		b, e := model.Lookup(s.db, "m")
		if e != nil {
			t.Fatal(e)
		}
		if status["status"] != "succeeded" || b.Identity != "ms-1" || b.Status != "paused" {
			t.Fatalf("unexpected authorization result: %s", w.Body)
		}
		testDeviceRefresh(t, s, b, tenant == "/consumers")
		return
	}
	t.Fatal("device flow failed")
}

func testDeviceRefresh(t *testing.T, s *Service, b model.Mailbox, personal bool) {
	t.Helper()
	read := func() storedOAuthToken {
		t.Helper()
		var encrypted []byte
		if err := s.db.QueryRow("SELECT secret FROM mailboxes WHERE id=?", b.ID).Scan(&encrypted); err != nil {
			t.Fatal(err)
		}
		raw, err := s.vault.Open(encrypted)
		if err != nil {
			t.Fatal(err)
		}
		var token storedOAuthToken
		if err := json.Unmarshal(raw, &token); err != nil {
			t.Fatal(err)
		}
		return token
	}
	token := read()
	if token.MicrosoftPersonal != personal || token.RefreshToken != "rt" {
		t.Fatal("device token did not preserve the authorization account type")
	}
	token.Expiry = time.Now().Add(-time.Hour)
	serialized := encode(token)
	if !personal {
		// Old credentials were written as a flat OAuth token with no account field.
		serialized = encode(token.Token)
	}
	sealed, err := s.vault.Seal([]byte(serialized))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("UPDATE mailboxes SET secret=? WHERE id=?", sealed, b.ID); err != nil {
		t.Fatal(err)
	}
	provider, err := (connector{s}).Connect(t.Context(), b, sealed)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := provider.(*cloud).token.Token(); err != nil {
		t.Fatal(err)
	}
	if refreshed := read(); refreshed.AccessToken != "new-at" || refreshed.RefreshToken != "new-rt" || refreshed.MicrosoftPersonal != personal {
		t.Fatal("rotated token did not preserve the authorization account type")
	}
}

func TestResume(t *testing.T) {
	s := service(t)
	s.db.Exec("UPDATE mailboxes SET provider='gmail'")
	b, _ := model.Lookup(s.db, "m")
	if e := model.Publish(s.db, b, model.Message{RemoteID: "one"}); e != nil {
		t.Fatal(e)
	}
	st := scan{box: b}
	if e := st.loadProgress(s.db); e != nil {
		t.Fatal(e)
	}
	if e := st.progress("one", "full", "50"); e != nil {
		t.Fatal(e)
	}
	resumed := scan{box: b, seen: map[string]bool{}}
	if e := resumed.loadProgress(s.db); e != nil {
		t.Fatal(e)
	}
	p := cloud{box: b, profile: "55", token: oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "x"}), client: &http.Client{Transport: transport(func(r *http.Request) (string, int) {
		if r.URL.Path != "/gmail/v1/users/me/messages" {
			t.Errorf("re-downloaded completed message %s", r.URL.Path)
			return "", 500
		}
		return `{"messages":[{"id":"one"}]}`, 200
	})}}
	if cp, e := p.gmailFullSync(t.Context(), &resumed); e != nil || cp != "50" || !resumed.seen["one"] {
		t.Fatal(cp, e)
	}
	resumed.box.Version++
	if e := resumed.loadProgress(s.db); e != nil || len(resumed.resume) != 0 {
		t.Fatal("old generation reused", e)
	}
}

func TestKeyedLockCleanup(t *testing.T) {
	s := service(t)
	var wg sync.WaitGroup
	var active atomic.Int32
	for i := range 20 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			unlock := s.lock("file:shared")
			if active.Add(1) != 1 {
				t.Error("concurrent holders on same key")
			}
			time.Sleep(time.Millisecond)
			active.Add(-1)
			unlock()

			other := s.lock("file:unique-" + string(rune('a'+i)))
			other()
		}(i)
	}
	wg.Wait()
	s.locksMu.Lock()
	remaining := len(s.locks)
	s.locksMu.Unlock()
	if remaining != 0 {
		t.Fatalf("expected 0 retained locks, got %d", remaining)
	}
}

func TestOversizedBodiesFailClosed(t *testing.T) {
	origBody, origRaw := maxBodyBytes, maxRawBodyBytes
	maxBodyBytes, maxRawBodyBytes = 64, 128
	t.Cleanup(func() {
		maxBodyBytes, maxRawBodyBytes = origBody, origRaw
	})

	t.Run("gmail inline and external", func(t *testing.T) {
		box := model.Mailbox{ID: "m", Provider: "gmail", Scope: "all"}
		inline := base64.RawURLEncoding.EncodeToString([]byte(strings.Repeat("a", 80)))
		external := base64.RawURLEncoding.EncodeToString([]byte(strings.Repeat("b", 80)))
		var fetchedExternal bool
		client := &http.Client{Transport: transport(func(r *http.Request) (string, int) {
			switch r.URL.Path {
			case "/gmail/v1/users/me/messages/inline":
				return `{"id":"inline","internalDate":"1000","labelIds":["INBOX"],"payload":{"mimeType":"text/plain","headers":[{"name":"From","value":"a@example.org"}],"body":{"data":"` + inline + `"}}}`, 200
			case "/gmail/v1/users/me/messages/ext":
				return `{"id":"ext","internalDate":"1000","labelIds":["INBOX"],"payload":{"mimeType":"text/plain","headers":[{"name":"From","value":"a@example.org"}],"body":{"attachmentId":"att1","size":0}}}`, 200
			case "/gmail/v1/users/me/messages/ext/attachments/att1":
				fetchedExternal = true
				return `{"size":80,"data":"` + external + `"}`, 200
			default:
				return "", 404
			}
		})}
		p := cloud{box: box, client: client, names: map[string]string{"INBOX": "Inbox"}, token: oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "at"})}
		for _, id := range []string{"inline", "ext"} {
			var got model.Message
			st := scan{box: box, seen: map[string]bool{}, publish: func(m model.Message) error { got = m; return nil }}
			if err := p.gmailRead(t.Context(), &st, id); err != nil {
				t.Fatalf("%s: %v", id, err)
			}
			if !got.ParseError || got.Text != "" || got.HTML != "" {
				t.Fatalf("%s: expected ParseError with empty body, got %+v", id, got)
			}
		}
		if !fetchedExternal {
			t.Fatal("expected external attachment body read attempt")
		}
	})

	t.Run("graph", func(t *testing.T) {
		box := model.Mailbox{ID: "m", Provider: "graph", Scope: "inbox"}
		big := "<p>" + strings.Repeat("x", 80) + "</p>"
		client := &http.Client{Transport: transport(func(r *http.Request) (string, int) {
			switch r.URL.Path {
			case "/v1.0/me/messages/big":
				return `{"id":"big","parentFolderId":"in","receivedDateTime":"2025-01-01T00:00:00Z","from":{"emailAddress":{"address":"a@example.org"}},"body":{"contentType":"html","content":"` + big + `"}}`, 200
			case "/v1.0/me/messages/big/attachments":
				return `{"value":[]}`, 200
			default:
				return "", 404
			}
		})}
		p := cloud{box: box, client: client, names: map[string]string{"in": "Inbox"}, token: oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "at"})}
		var got model.Message
		st := scan{box: box, seen: map[string]bool{}, publish: func(m model.Message) error { got = m; return nil }}
		if err := p.graphRead(t.Context(), &st, "big"); err != nil {
			t.Fatal(err)
		}
		if !got.ParseError || got.HTML != "" || got.Text != "" {
			t.Fatalf("expected ParseError with empty body, got %+v", got)
		}
	})

	t.Run("imap", func(t *testing.T) {
		mem := imapmemserver.New()
		user := imapmemserver.NewUser("user", "password")
		if err := user.Create("INBOX", nil); err != nil {
			t.Fatal(err)
		}
		mem.AddUser(user)
		raw := "From: user@example.org\r\nSubject: big\r\nContent-Type: text/plain\r\n\r\n" + strings.Repeat("z", 200) + "\r\n"
		now := time.Now().Truncate(time.Second)
		if _, err := user.Append("INBOX", strings.NewReader(raw), &imap.AppendOptions{Time: now}); err != nil {
			t.Fatal(err)
		}
		srv := imapserver.New(&imapserver.Options{InsecureAuth: true, NewSession: func(*imapserver.Conn) (imapserver.Session, *imapserver.GreetingData, error) {
			return mem.NewSession(), nil, nil
		}})
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		go srv.Serve(l)
		defer srv.Close()
		conn, err := net.Dial("tcp", l.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		c := imapclient.New(conn, nil)
		defer c.Close()
		if err := c.Login("user", "password").Wait(); err != nil {
			t.Fatal(err)
		}
		box := model.Mailbox{Provider: "imap", Scope: "inbox"}
		p := imapProvider{box: box, c: c}
		var got model.Message
		st := scan{box: box, seen: map[string]bool{}, publish: func(m model.Message) error { got = m; return nil }}
		if _, err := p.Sync(t.Context(), &st); err != nil {
			t.Fatal(err)
		}
		if !got.ParseError || got.Text != "" || got.HTML != "" {
			t.Fatalf("expected ParseError with empty body, got %+v", got)
		}
	})
}
