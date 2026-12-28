package mail

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yuudi/mailslot/server/internal/model"
	"golang.org/x/oauth2"
)

type coexistenceConnector struct{ cloud connector }

func (c coexistenceConnector) Connect(ctx context.Context, b model.Mailbox, secret []byte) (MailProvider, error) {
	switch b.Provider {
	case "gmail_imap", "imap":
		if string(secret) != b.ID+"-password" {
			return nil, fmt.Errorf("wrong IMAP credential for %s", b.ID)
		}
		return &fake{sync: func(st *scan) error {
			return st.emit(model.Message{RemoteID: "shared", Subject: b.ID, Folders: []string{"Inbox"}})
		}}, nil
	default:
		return c.cloud.Connect(ctx, b, secret)
	}
}

func TestProviderCoexistenceAndSharedOAuthApplication(t *testing.T) {
	s := service(t)
	s.auth = coexistenceConnector{cloud: connector{s}}
	setConfig(t, s, `{"google":{"client_id":"google-app","client_secret":"google-secret"},"microsoft":{"client_id":"ms-app","client_secret":"ms-secret","device":false}}`)
	if _, err := s.db.Exec("DELETE FROM mailboxes"); err != nil {
		t.Fatal(err)
	}
	for _, box := range []struct{ id, provider string }{
		{"gmail-one", "gmail"}, {"gmail-two", "gmail"}, {"outlook", "graph"},
		{"gmail-imap", "gmail_imap"}, {"custom-imap", "imap"},
	} {
		status := "pending"
		var secret []byte
		if box.provider == "imap" || box.provider == "gmail_imap" {
			status = "active"
			var err error
			secret, err = s.vault.Seal([]byte(box.id + "-password"))
			if err != nil {
				t.Fatal(err)
			}
		}
		if _, err := s.db.Exec("INSERT INTO mailboxes(id,address,provider,status,scope,secret) VALUES(?,?,?,?,'inbox',?)", box.id, box.id+"@example.org", box.provider, status, secret); err != nil {
			t.Fatal(err)
		}
	}

	var mu sync.Mutex
	refreshes := map[string]int{}
	histories := map[string]int{}
	s.client.Transport = transport(func(r *http.Request) (string, int) {
		if r.URL.Host == "oauth2.googleapis.com" || r.URL.Host == "login.microsoftonline.com" {
			if r.Method != "POST" {
				t.Errorf("unexpected method %s on token endpoint", r.Method)
				return "", 405
			}
			app, path := "google", "/oauth/google"
			if r.URL.Host == "login.microsoftonline.com" {
				app, path = "ms", "/oauth/microsoft"
			}
			if r.FormValue("client_id") != app+"-app" || r.FormValue("client_secret") != app+"-secret" {
				t.Error("token exchange used the wrong application")
				return "", 400
			}
			switch r.FormValue("grant_type") {
			case "authorization_code":
				id := r.FormValue("code")
				if r.FormValue("code_verifier") == "" || r.FormValue("redirect_uri") != s.base+path ||
					(app == "google" && id != "gmail-one" && id != "gmail-two") || (app == "ms" && id != "outlook") {
					t.Error("incorrect authorization exchange parameters")
					return "", 400
				}
				return fmt.Sprintf(`{"access_token":"access-%s","refresh_token":"refresh-%s","expires_in":3600,"token_type":"Bearer"}`, id, id), 200
			case "refresh_token":
				id := r.FormValue("refresh_token")
				mu.Lock()
				refreshes[id]++
				mu.Unlock()
				if app != "google" || id != "refresh-gmail-one" {
					t.Errorf("unexpected refresh for %s", id)
					return "", 400
				}
				return `{"access_token":"rotated-gmail-one","refresh_token":"replacement-gmail-one","expires_in":3600,"token_type":"Bearer"}`, 200
			}
		}

		if r.Method != "GET" {
			t.Errorf("unexpected cloud method %s", r.Method)
			return "", 405
		}
		bearer := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		id := strings.TrimPrefix(strings.TrimPrefix(bearer, "access-"), "rotated-")
		endpoint := r.URL.Scheme + "://" + r.URL.Host + r.URL.Path
		if r.URL.Host == "graph.microsoft.com" {
			if bearer != "access-outlook" || !strings.Contains(r.Header.Get("Prefer"), "ImmutableId") {
				t.Error("wrong Graph account or missing immutable IDs")
				return "", 401
			}
			switch endpoint {
			case graph:
				return `{"id":"outlook-principal","mail":"outlook@example.org"}`, 200
			case graph + "mailFolders/inbox":
				return `{"id":"in"}`, 200
			case graph + "mailFolders/in/messages/delta":
				return `{"value":[{"id":"shared","receivedDateTime":"2025-01-01T00:00:00Z"}],"@odata.deltaLink":"https://graph.microsoft.com/v1.0/me/delta"}`, 200
			case graph + "messages/shared":
				return `{"id":"shared","subject":"outlook","parentFolderId":"in","receivedDateTime":"2025-01-01T00:00:00Z","from":{"emailAddress":{"address":"sender@example.org"}}}`, 200
			case graph + "messages/shared/attachments":
				return `{"value":[]}`, 200
			}
		} else {
			if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") || id != "gmail-one" && id != "gmail-two" {
				t.Error("wrong Google account credentials")
				return "", 401
			}
			switch endpoint {
			case userInfo:
				return fmt.Sprintf(`{"sub":"%s-principal"}`, id), 200
			case gmail + "profile":
				return fmt.Sprintf(`{"emailAddress":"%s@example.org","historyId":"1"}`, id), 200
			case gmail + "labels":
				return `{"labels":[{"id":"INBOX","name":"Inbox"}]}`, 200
			case gmail + "messages":
				return `{"messages":[{"id":"shared"}]}`, 200
			case gmail + "messages/shared":
				return fmt.Sprintf(`{"id":"shared","internalDate":"10000","labelIds":["INBOX"],"payload":{"mimeType":"text/plain","headers":[{"name":"From","value":"sender@example.org"},{"name":"Subject","value":"%s"}],"body":{"data":"aGVsbG8="}}}`, id), 200
			case gmail + "history":
				mu.Lock()
				histories[bearer]++
				mu.Unlock()
				return `{"historyId":"2"}`, 200
			}
		}
		t.Errorf("unexpected provider endpoint %s", r.URL.Path)
		return "", 404
	})

	api, public := http.NewServeMux(), http.NewServeMux()
	s.Register(api, public)
	begin := func(id, application string) *url.URL {
		t.Helper()
		w := httptest.NewRecorder()
		api.ServeHTTP(w, httptest.NewRequest("POST", "/api/oauth/"+id, nil))
		var response map[string]string
		if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil || w.Code != http.StatusOK {
			t.Fatalf("authorization start %s: %d, %v", id, w.Code, err)
		}
		u, err := url.Parse(response["url"])
		if err != nil || u.Query().Get("client_id") != application || u.Query().Get("state") == "" || u.Query().Get("code_challenge") == "" {
			t.Fatalf("incorrect authorization redirect for %s: %v", id, err)
		}
		return u
	}
	callback := func(provider, state, code string, want int) {
		t.Helper()
		w := httptest.NewRecorder()
		query := url.Values{"state": {state}, "code": {code}}
		public.ServeHTTP(w, httptest.NewRequest("GET", "/oauth/"+provider+"?"+query.Encode(), nil))
		if w.Code != want {
			t.Fatalf("authorization callback %s: got %d, want %d", provider, w.Code, want)
		}
	}
	one := begin("gmail-one", "google-app").Query()
	two := begin("gmail-two", "google-app").Query()
	if one.Get("state") == two.Get("state") || one.Get("code_challenge") == two.Get("code_challenge") {
		t.Fatal("shared OAuth application reused account state or PKCE")
	}
	// Another account's code and an otherwise valid state must never bind.
	callback("google", one.Get("state"), "gmail-two", http.StatusBadRequest)
	one = begin("gmail-one", "google-app").Query()
	callback("google", two.Get("state"), "gmail-two", http.StatusSeeOther)
	callback("google", one.Get("state"), "gmail-one", http.StatusSeeOther)
	callback("microsoft", begin("outlook", "ms-app").Query().Get("state"), "outlook", http.StatusSeeOther)
	ids := []string{"gmail-one", "gmail-two", "outlook", "gmail-imap", "custom-imap"}
	s.Refresh(t.Context(), ids, false)

	readToken := func(id string) (oauth2.Token, []byte) {
		t.Helper()
		var token oauth2.Token
		var sealed []byte
		if err := s.db.QueryRow("SELECT secret FROM mailboxes WHERE id=?", id).Scan(&sealed); err != nil {
			t.Fatal(err)
		}
		data, err := s.vault.Open(sealed)
		if err != nil {
			t.Fatal(err)
		}
		if err = json.Unmarshal(data, &token); err != nil {
			t.Fatal(err)
		}
		return token, sealed
	}
	seen := map[string]bool{}
	for _, id := range ids {
		box, err := model.Lookup(s.db, id)
		if err != nil || !box.Complete || box.Status != "active" || box.LastError != "" {
			t.Fatalf("incomplete mailbox %s: %+v, %v", id, box, err)
		}
		var publicID, subject string
		err = s.db.QueryRow("SELECT id,data->>'subject' FROM messages WHERE mailbox_id=? AND remote_id='shared'", id).Scan(&publicID, &subject)
		if err != nil || subject != id || seen[publicID] {
			t.Fatalf("accounts failed to retain independent copies: %s, %s, %v", id, subject, err)
		}
		seen[publicID] = true
	}
	originalOne, _ := readToken("gmail-one")
	originalTwo, sealedTwo := readToken("gmail-two")
	if originalOne.RefreshToken != "refresh-gmail-one" || originalTwo.RefreshToken != "refresh-gmail-two" {
		t.Fatal("shared OAuth application stored the wrong account credentials")
	}
	originalOne.Expiry = time.Now().Add(-time.Hour)
	expired, err := s.vault.Seal([]byte(encode(originalOne)))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec("UPDATE mailboxes SET secret=? WHERE id='gmail-one'", expired); err != nil {
		t.Fatal(err)
	}
	s.Refresh(t.Context(), []string{"gmail-one", "gmail-two"}, true)
	nextOne, _ := readToken("gmail-one")
	nextTwo, nextSealedTwo := readToken("gmail-two")
	if nextOne.AccessToken != "rotated-gmail-one" || nextOne.RefreshToken != "replacement-gmail-one" ||
		nextTwo.RefreshToken != originalTwo.RefreshToken || string(sealedTwo) != string(nextSealedTwo) {
		t.Fatal("refresh did not rotate only the expired account")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(refreshes) != 1 || refreshes["refresh-gmail-one"] != 1 ||
		histories["rotated-gmail-one"] != 1 || histories["access-gmail-two"] != 1 {
		t.Fatalf("unexpected OAuth refresh or sync calls: %v, %v", refreshes, histories)
	}
}
