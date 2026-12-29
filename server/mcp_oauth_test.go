package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/oauthex"
	"github.com/yuudi/mailslot/server/internal/model"
	"golang.org/x/oauth2"
)

const (
	oauthBase     = "https://example.org"
	oauthResource = oauthBase + "/mcp"
	oauthRedirect = "http://127.0.0.1:34567/callback?existing=1"
	oauthVerifier = "abcdefghijklmnopqrstuvwxyz-ABCDEFGHIJKLMNOPQRSTUVWXYZ"
	oauthState    = "test-state"
)

type oauthFixture struct {
	t       *testing.T
	handler http.Handler
	db      *sql.DB
	config  config
	vault   model.Vault
	cookie  *http.Cookie
	csrf    string
}

func newOAuthFixture(t *testing.T) *oauthFixture {
	t.Helper()
	c := config{dir: t.TempDir(), base: oauthBase, password: "fixture"}
	v, err := model.NewVault(base64.StdEncoding.EncodeToString(make([]byte, 32)))
	if err != nil {
		t.Fatal(err)
	}
	db, err := model.OpenDB(c.dir, v)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	handler, _, err := routes(c, db, v)
	if err != nil {
		t.Fatal(err)
	}
	f := &oauthFixture{t: t, handler: handler, db: db, config: c, vault: v}
	login := f.send("POST", "/api/login", `{"username":"admin","password":"fixture"}`, "application/json", false, false, "")
	oauthStatus(t, login, 200)
	cookies := login.Result().Cookies()
	if len(cookies) != 1 {
		t.Fatal("login did not issue a session cookie")
	}
	f.cookie = cookies[0]
	f.csrf = oauthJSON[struct{ CSRF string }](t, login).CSRF
	if f.csrf == "" {
		t.Fatal("login did not issue a CSRF token")
	}
	return f
}

func (f *oauthFixture) send(method, path, body, contentType string, session, csrf bool, bearer string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, oauthBase+path, strings.NewReader(body))
	req.Header.Set("Content-Type", contentType)
	if path == "/mcp" {
		req.Header.Set("Accept", "application/json, text/event-stream")
	}
	if session {
		req.AddCookie(f.cookie)
	}
	if csrf {
		req.Header.Set("X-CSRF-Token", f.csrf)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	res := httptest.NewRecorder()
	f.handler.ServeHTTP(res, req)
	return res
}

func oauthStatus(t *testing.T, res *httptest.ResponseRecorder, status int) {
	t.Helper()
	if res.Code != status {
		t.Fatalf("HTTP %d, want %d: %s", res.Code, status, res.Body)
	}
}

func oauthJSON[T any](t *testing.T, res *httptest.ResponseRecorder) T {
	t.Helper()
	var out T
	if err := json.Unmarshal(res.Body.Bytes(), &out); err != nil {
		t.Fatalf("invalid response JSON: %v (%s)", err, res.Body)
	}
	return out
}

func (f *oauthFixture) admin(method, path, body string, status int) *httptest.ResponseRecorder {
	f.t.Helper()
	res := f.send(method, path, body, "application/json", true, true, "")
	oauthStatus(f.t, res, status)
	return res
}

func (f *oauthFixture) form(path string, values url.Values, status int) *httptest.ResponseRecorder {
	f.t.Helper()
	res := f.send("POST", path, values.Encode(), "application/x-www-form-urlencoded", false, false, "")
	oauthStatus(f.t, res, status)
	return res
}

func oauthLocation(t *testing.T, location string) *url.URL {
	t.Helper()
	u, err := url.Parse(location)
	if err != nil || !u.IsAbs() {
		t.Fatalf("invalid absolute redirect: %q (%v)", location, err)
	}
	return u
}

func (f *oauthFixture) register(name string) string {
	f.t.Helper()
	data, err := json.Marshal(map[string]any{
		"client_name": name, "redirect_uris": []string{oauthRedirect},
		"grant_types":    []string{"authorization_code", "refresh_token"},
		"response_types": []string{"code"}, "token_endpoint_auth_method": "none",
	})
	if err != nil {
		f.t.Fatal(err)
	}
	res := f.send("POST", "/oauth/register", string(data), "application/json", false, false, "")
	oauthStatus(f.t, res, 201)
	body := oauthJSON[struct {
		ID           string   `json:"client_id"`
		Secret       string   `json:"client_secret"`
		AuthMethod   string   `json:"token_endpoint_auth_method"`
		RedirectURIs []string `json:"redirect_uris"`
		GrantTypes   []string `json:"grant_types"`
	}](f.t, res)
	if body.ID == "" || body.Secret != "" || body.AuthMethod != "none" ||
		!slices.Equal(body.RedirectURIs, []string{oauthRedirect}) ||
		!slices.Contains(body.GrantTypes, "authorization_code") || !slices.Contains(body.GrantTypes, "refresh_token") {
		f.t.Fatalf("unexpected registration metadata: %s", res.Body)
	}
	return body.ID
}

func oauthAuthorization(client string) url.Values {
	digest := sha256.Sum256([]byte(oauthVerifier))
	return url.Values{
		"client_id": {client}, "redirect_uri": {oauthRedirect}, "response_type": {"code"},
		"state": {oauthState}, "code_challenge_method": {"S256"},
		"code_challenge": {base64.RawURLEncoding.EncodeToString(digest[:])},
		"resource":       {oauthResource}, "scope": {"mcp:read"},
	}
}

func (f *oauthFixture) authorize(params url.Values) *httptest.ResponseRecorder {
	return f.send("GET", "/oauth/authorize?"+params.Encode(), "", "", false, false, "")
}

func (f *oauthFixture) requestPath(client string) string {
	f.t.Helper()
	res := f.authorize(oauthAuthorization(client))
	if res.Code < 300 || res.Code >= 400 {
		f.t.Fatalf("authorization did not redirect to consent: %d %s", res.Code, res.Body)
	}
	u := oauthLocation(f.t, res.Header().Get("Location"))
	fragment, ok := strings.CutPrefix(u.Fragment, "oauth?")
	params, err := url.ParseQuery(fragment)
	if u.Scheme+"://"+u.Host != oauthBase || u.Path != "/" || u.RawQuery != "" || !ok || err != nil || params.Get("request") == "" {
		f.t.Fatalf("invalid consent redirect: %s", u)
	}
	return "/api/mcp-oauth/requests/" + url.PathEscape(params.Get("request"))
}

type oauthRuleSet struct {
	ID      string `json:"id"`
	Version int64  `json:"version"`
}

func (f *oauthFixture) ruleSet(id string) oauthRuleSet {
	f.t.Helper()
	res := f.admin("GET", "/api/rule-sets", "", 200)
	for _, ruleSet := range oauthJSON[[]oauthRuleSet](f.t, res) {
		if ruleSet.ID == id {
			if ruleSet.Version <= 0 {
				f.t.Fatalf("missing version for rule set %s", id)
			}
			return ruleSet
		}
	}
	f.t.Fatalf("missing rule set %s", id)
	return oauthRuleSet{}
}

func oauthBody(t *testing.T, payload any) string {
	t.Helper()
	data, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func (f *oauthFixture) consent(path string, approve bool, ruleSet oauthRuleSet) url.Values {
	f.t.Helper()
	res := f.admin("POST", path, oauthBody(f.t, map[string]any{
		"approve": approve, "rule_set_id": ruleSet.ID, "rule_set_version": ruleSet.Version,
	}), 200)
	result := oauthJSON[struct {
		Redirect string `json:"redirect_uri"`
	}](f.t, res)
	u := oauthLocation(f.t, result.Redirect)
	query := u.Query()
	if u.Scheme != "http" || u.Host != "127.0.0.1:34567" || u.Path != "/callback" ||
		query.Get("existing") != "1" || query.Get("state") != oauthState || query.Get("iss") != oauthBase {
		f.t.Fatalf("unexpected OAuth callback: %s", u)
	}
	switch {
	case approve && (query.Get("code") == "" || query.Has("error")):
		f.t.Fatal("approval did not return an authorization code")
	case !approve && (query.Get("error") != "access_denied" || query.Has("code")):
		f.t.Fatal("denial did not return access_denied")
	}
	return query
}

func oauthExchange(client, code string) url.Values {
	return url.Values{
		"grant_type": {"authorization_code"}, "client_id": {client}, "code": {code},
		"redirect_uri": {oauthRedirect}, "code_verifier": {oauthVerifier}, "resource": {oauthResource},
	}
}

func oauthRefresh(client, refresh string) url.Values {
	return url.Values{
		"grant_type": {"refresh_token"}, "client_id": {client},
		"refresh_token": {refresh}, "resource": {oauthResource},
	}
}

type oauthTokens struct {
	Access  string `json:"access_token"`
	Refresh string `json:"refresh_token"`
	Type    string `json:"token_type"`
	Expires int64  `json:"expires_in"`
}

func (f *oauthFixture) token(values url.Values) oauthTokens {
	f.t.Helper()
	res := f.form("/oauth/token", values, 200)
	tokens := oauthJSON[oauthTokens](f.t, res)
	if tokens.Access == "" || tokens.Refresh == "" || !strings.EqualFold(tokens.Type, "bearer") || tokens.Expires <= 0 {
		f.t.Fatal("incomplete token response")
	}
	if !strings.Contains(res.Header().Get("Cache-Control"), "no-store") {
		f.t.Fatal("token response can be cached")
	}
	return tokens
}

func (f *oauthFixture) mcp(bearer, method, params string, status int) *httptest.ResponseRecorder {
	f.t.Helper()
	res := f.send("POST", "/mcp", `{"jsonrpc":"2.0","id":1,"method":"`+method+`","params":`+params+"}", "application/json", false, false, bearer)
	oauthStatus(f.t, res, status)
	return res
}

func TestMCPOAuthDiscovery(t *testing.T) {
	f := newOAuthFixture(t)
	res := f.mcp("", "tools/list", "{}", 401)
	const resourceMetadataPath = "/.well-known/oauth-protected-resource/mcp"
	challenge := res.Header().Get("WWW-Authenticate")
	if !strings.HasPrefix(challenge, "Bearer") || !strings.Contains(challenge, `resource_metadata="`+oauthBase+resourceMetadataPath+`"`) {
		t.Fatalf("unexpected authentication challenge: %s", challenge)
	}
	res = f.send("GET", resourceMetadataPath, "", "", false, false, "")
	oauthStatus(t, res, 200)
	meta := oauthJSON[struct {
		Resource string   `json:"resource"`
		Servers  []string `json:"authorization_servers"`
		Scopes   []string `json:"scopes_supported"`
	}](t, res)
	if meta.Resource != oauthResource || !slices.Contains(meta.Servers, oauthBase) || !slices.Contains(meta.Scopes, "mcp:read") {
		t.Fatalf("wrong protected resource metadata: %s", res.Body)
	}
	res = f.send("GET", "/.well-known/oauth-authorization-server", "", "", false, false, "")
	oauthStatus(t, res, 200)
	issuer := oauthJSON[struct {
		Issuer      string   `json:"issuer"`
		Authorize   string   `json:"authorization_endpoint"`
		Token       string   `json:"token_endpoint"`
		Register    string   `json:"registration_endpoint"`
		Revoke      string   `json:"revocation_endpoint"`
		Challengers []string `json:"code_challenge_methods_supported"`
		GrantTypes  []string `json:"grant_types_supported"`
		AuthMethods []string `json:"token_endpoint_auth_methods_supported"`
	}](t, res)
	if issuer.Issuer != oauthBase || issuer.Authorize != oauthBase+"/oauth/authorize" ||
		issuer.Token != oauthBase+"/oauth/token" || issuer.Register != oauthBase+"/oauth/register" ||
		issuer.Revoke != oauthBase+"/oauth/revoke" || !slices.Equal(issuer.Challengers, []string{"S256"}) ||
		!slices.Equal(issuer.AuthMethods, []string{"none"}) || !slices.Contains(issuer.GrantTypes, "authorization_code") ||
		!slices.Contains(issuer.GrantTypes, "refresh_token") {
		t.Fatalf("wrong authorization server metadata: %s", res.Body)
	}
}

func TestMCPOAuthRejectsUnsafeRegistrationAndAuthorization(t *testing.T) {
	f := newOAuthFixture(t)
	for _, tc := range []struct {
		name     string
		redirect string
		method   string
	}{
		{"plain HTTP", "http://client.example.org/callback", "none"},
		{"loopback lookalike", "http://127.0.0.1.evil.example/callback", "none"},
		{"fragment in redirect", "https://client.example.org/callback#fragment", "none"},
		{"userinfo", "https://trusted.example@other.example/callback", "none"},
		{"ambiguous query", "https://example.org/callback?code=1", "none"},
		{"invalid port", "http://localhost:65536/callback", "none"},
		{"confidential client", "https://client.example.org/callback", "client_secret_basic"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := oauthBody(t, map[string]any{
				"client_name": "Unsafe", "redirect_uris": []string{tc.redirect},
				"token_endpoint_auth_method": tc.method,
				"grant_types":                []string{"authorization_code", "refresh_token"}, "response_types": []string{"code"},
			})
			res := f.send("POST", "/oauth/register", body, "application/json", false, false, "")
			oauthStatus(t, res, 400)
		})
	}
	client := f.register("Security fixture")
	for _, tc := range []struct {
		name, field, value string
		unsafeRedirect     bool
	}{
		{"unknown client", "client_id", "unknown", true},
		{"unregistered redirect", "redirect_uri", "https://evil.example/callback", true},
		{"missing resource", "resource", "", false},
		{"foreign resource", "resource", "https://evil.example/mcp", false},
		{"plain PKCE", "code_challenge_method", "plain", false},
		{"missing challenge", "code_challenge", "", false},
		{"unsupported scope", "scope", "mcp:write", false},
		{"implicit grant", "response_type", "token", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			params := oauthAuthorization(client)
			if tc.value == "" {
				params.Del(tc.field)
			} else {
				params.Set(tc.field, tc.value)
			}
			res := f.authorize(params)
			if res.Code == 400 && res.Header().Get("Location") == "" {
				return
			}
			if tc.unsafeRedirect || res.Code < 300 || res.Code >= 400 {
				t.Fatalf("invalid authorization returned %d with Location %q", res.Code, res.Header().Get("Location"))
			}
			u := oauthLocation(t, res.Header().Get("Location"))
			if !strings.HasPrefix(u.String(), oauthRedirect+"&") || u.Query().Get("error") == "" || u.Query().Get("state") != oauthState {
				t.Fatalf("expected an OAuth error at the registered callback, got %s", u)
			}
		})
	}
}

func TestMCPOAuthConsentAndExchange(t *testing.T) {
	f := newOAuthFixture(t)
	client := f.register("Example")
	path := f.requestPath(client)
	oauthStatus(t, f.send("GET", path, "", "", false, false, ""), 401)
	oauthStatus(t, f.send("POST", path, `{"approve":true}`, "application/json", true, false, ""), 403)
	details := oauthJSON[map[string]any](t, f.admin("GET", path, "", 200))
	if details["client_id"] != client || details["client_name"] != "Example" || details["redirect_uri"] != oauthRedirect || details["resource"] != oauthResource || details["scope"] != "mcp:read" {
		t.Fatal(details)
	}
	f.consent(path, false, oauthRuleSet{})
	f.admin("POST", path, `{"approve":false}`, 404)
	ruleSet := f.ruleSet("default")
	code := f.consent(f.requestPath(client), true, ruleSet).Get("code")
	for k, v := range map[string]string{
		"client_id": f.register("Other"), "code_verifier": strings.Repeat("a", 43), "redirect_uri": "http://localhost:5678/cb",
		"resource": "https://other.example/mcp", "scope": "mcp:write",
	} {
		request := oauthExchange(client, code)
		request.Set(k, v)
		f.form("/oauth/token", request, 400)
	}
	request := oauthExchange(client, code)
	request.Add("client_id", client)
	f.form("/oauth/token", request, 400)
	tok := f.token(oauthExchange(client, code))
	f.form("/oauth/token", oauthExchange(client, code), 400)
	f.mcp(tok.Refresh, "tools/list", "{}", 401)
	f.mcp(tok.Access, "tools/list", "{}", 200)
	f.admin("DELETE", "/api/mcp-oauth/grants/"+f.grantID(), "", 200)
	f.mcp(tok.Access, "tools/list", "{}", 401)
	f.form("/oauth/token", oauthRefresh(client, tok.Refresh), 400)

	// Editing the rule set between review, approval and redemption must fail closed.
	pending := f.requestPath(client)
	code = f.consent(f.requestPath(client), true, ruleSet).Get("code")
	f.admin("PUT", "/api/rule-sets/default", `{"name":"Edited"}`, 200)
	f.admin("POST", pending, `{"approve":true,"rule_set_id":"default","rule_set_version":1}`, 404)
	f.form("/oauth/token", oauthExchange(client, code), 400)
}

func (f *oauthFixture) grantID() string {
	f.t.Helper()
	grants := oauthJSON[[]map[string]any](f.t, f.admin("GET", "/api/mcp-oauth/grants", "", 200))
	if len(grants) != 1 || grants[0]["status"] != "active" {
		f.t.Fatal(grants)
	}
	return grants[0]["id"].(string)
}

func (f *oauthFixture) issue(client string) oauthTokens {
	f.t.Helper()
	code := f.consent(f.requestPath(client), true, f.ruleSet("default")).Get("code")
	return f.token(oauthExchange(client, code))
}

func TestMCPOAuthGrantAndCursors(t *testing.T) {
	f := newOAuthFixture(t)
	if _, err := f.db.Exec(`INSERT INTO mailboxes(id,address,provider,status) VALUES('box','me@example.org','imap','paused')`); err != nil {
		t.Fatal(err)
	}
	box, err := model.Lookup(f.db, "box")
	if err != nil {
		t.Fatal(err)
	}
	if err = model.Publish(f.db, box, model.Message{RemoteID: "one", ReceivedAt: 23, Subject: "visible", Text: "private body"}); err != nil {
		t.Fatal(err)
	}
	client := f.register("Reader")
	tok := f.issue(client)
	id := f.grantID()
	if body := f.admin("GET", "/api/tokens", "", 200).Body.String(); strings.TrimSpace(body) != "[]" {
		t.Fatal(body)
	}
	f.admin("PUT", "/api/tokens/"+id, `{"rule_set_id":"default"}`, 404)
	f.admin("DELETE", "/api/tokens/"+id, "", 404)
	const changes = `{"name":"get_email_changes","arguments":{"since":"1970-01-01"}}`
	page := f.mcp(tok.Access, "tools/call", changes, 200)
	var result struct {
		Result struct {
			Content struct {
				Cursor string `json:"next_cursor"`
			} `json:"structuredContent"`
		} `json:"result"`
	}
	if err = json.Unmarshal(page.Body.Bytes(), &result); err != nil || result.Result.Content.Cursor == "" || strings.Contains(page.Body.String(), "visible") {
		t.Fatal(page.Body)
	}
	resume := `{"name":"get_email_changes","arguments":{"cursor":"` + result.Result.Content.Cursor + `"}}`
	next := f.token(oauthRefresh(client, tok.Refresh))
	f.mcp(tok.Access, "tools/list", "{}", 401)
	if body := f.mcp(next.Access, "tools/call", resume, 200).Body.String(); !strings.Contains(body, "next_cursor") {
		t.Fatal(body)
	}
	const partial = `{"name":"Reader","all":true,"global":{"default":{"kind":"partial","fields":["subject"]}}}`
	f.admin("PUT", "/api/rule-sets/default", partial, 409)
	f.admin("PUT", "/api/rule-sets/default?confirm_oauth=true", partial, 200)
	body := f.mcp(next.Access, "tools/call", changes, 200).Body.String()
	if !strings.Contains(body, "visible") || strings.Contains(body, "private body") {
		t.Fatal(body)
	}
	ruleSet := oauthJSON[oauthRuleSet](t, f.admin("POST", "/api/rule-sets/default/duplicate", `{"name":"Copy"}`, 200))
	path := "/api/mcp-oauth/grants/" + id
	change := map[string]any{"rule_set_id": ruleSet.ID, "rule_set_version": ruleSet.Version}
	f.admin("PUT", path, oauthBody(t, change), 400)
	change["confirm"] = true
	f.admin("PUT", path, oauthBody(t, change), 200)
	if body := f.mcp(next.Access, "tools/call", resume, 200).Body.String(); !strings.Contains(body, "cursor_expired") {
		t.Fatal(body)
	}
	next = f.token(oauthRefresh(client, next.Refresh))
	f.admin("DELETE", "/api/rule-sets/"+ruleSet.ID+"?confirm=true", "", 200)
	f.mcp(next.Access, "tools/list", "{}", 401)
	f.form("/oauth/token", oauthRefresh(client, next.Refresh), 400)
}

func TestMCPOAuthRefreshAndRevocation(t *testing.T) {
	f := newOAuthFixture(t)
	client, other := f.register("Reader"), f.register("Other")
	tok := f.issue(client)
	f.form("/oauth/token", oauthRefresh(other, tok.Refresh), 400)
	bad := oauthRefresh(client, tok.Refresh)
	bad.Set("resource", "https://other.example/mcp")
	f.form("/oauth/token", bad, 400)
	next := f.token(oauthRefresh(client, tok.Refresh))
	if next.Access == tok.Access || next.Refresh == tok.Refresh {
		t.Fatal("credentials did not rotate")
	}
	f.form("/oauth/token", oauthRefresh(client, tok.Refresh), 400)
	f.mcp(next.Access, "tools/list", "{}", 401)
	f.form("/oauth/token", oauthRefresh(client, next.Refresh), 400)
	for _, hint := range []string{"access_token", "refresh_token"} {
		tok = f.issue(client)
		value := tok.Access
		if hint == "refresh_token" {
			value = tok.Refresh
		}
		revoke := url.Values{"client_id": {other}, "token": {value}, "token_type_hint": {hint}}
		f.form("/oauth/revoke", revoke, 200)
		f.mcp(tok.Access, "tools/list", "{}", 200)
		revoke.Set("client_id", client)
		f.form("/oauth/revoke", revoke, 200)
		f.mcp(tok.Access, "tools/list", "{}", 401)
		f.form("/oauth/token", oauthRefresh(client, tok.Refresh), 400)
	}
}

// Route the SDK's own discovery, registration, exchange and refresh HTTP calls
// directly to the test handler. No network requests or external accounts.
func (f *oauthFixture) RoundTrip(req *http.Request) (*http.Response, error) {
	w := httptest.NewRecorder()
	f.handler.ServeHTTP(w, req)
	res := w.Result()
	res.Request = req
	return res, nil
}

func TestMCPOAuthGoSDK(t *testing.T) {
	f := newOAuthFixture(t)
	h, err := auth.NewAuthorizationCodeHandler(&auth.AuthorizationCodeHandlerConfig{
		Client: &http.Client{Transport: f}, RequestRefreshToken: true,
		DynamicClientRegistrationConfig: &auth.DynamicClientRegistrationConfig{Metadata: &oauthex.ClientRegistrationMetadata{
			ClientName: "SDK", RedirectURIs: []string{oauthRedirect}, TokenEndpointAuthMethod: "none", GrantTypes: []string{"authorization_code", "refresh_token"},
		}},
		AuthorizationCodeFetcher: func(ctx context.Context, args *auth.AuthorizationArgs) (*auth.AuthorizationResult, error) {
			u := oauthLocation(t, args.URL)
			res := f.authorize(u.Query())
			oauthStatus(t, res, 302)
			fragment := oauthLocation(t, res.Header().Get("Location")).Fragment
			path := "/api/mcp-oauth/requests/" + strings.TrimPrefix(fragment, "oauth?request=")
			decision := f.admin("POST", path, `{"approve":true,"rule_set_id":"default","rule_set_version":1}`, 200)
			q := oauthLocation(t, oauthJSON[map[string]string](t, decision)["redirect_uri"]).Query()
			return &auth.AuthorizationResult{Code: q.Get("code"), State: q.Get("state"), Iss: q.Get("iss")}, nil
		},
		NewTokenSource: func(ctx context.Context, cfg *oauth2.Config, tok *oauth2.Token) (oauth2.TokenSource, error) {
			tok.Expiry = time.Now().Add(-time.Minute)
			return cfg.TokenSource(ctx, tok), nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("POST", oauthResource, nil)
	res, _ := f.RoundTrip(req)
	if err = h.Authorize(t.Context(), req, res); err != nil {
		t.Fatal(err)
	}
	src, err := h.TokenSource(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	token, err := src.Token()
	if err != nil {
		t.Fatal(err)
	}
	f.mcp(token.AccessToken, "tools/list", "{}", 200)
}

func TestMCPOAuthExpiryAndRestart(t *testing.T) {
	f := newOAuthFixture(t)
	client := f.register("Persistent client")
	expire := func(query string) {
		t.Helper()
		if _, err := f.db.Exec(query); err != nil {
			t.Fatal(err)
		}
	}
	path := f.requestPath(client)
	expire("UPDATE oauth_requests SET expires_at=unixepoch()")
	f.admin("GET", path, "", 404)
	f.admin("POST", path, `{"approve":true,"rule_set_id":"default","rule_set_version":1}`, 404)
	code := f.consent(f.requestPath(client), true, f.ruleSet("default")).Get("code")
	expire("UPDATE oauth_codes SET expires_at=unixepoch()")
	f.form("/oauth/token", oauthExchange(client, code), 400)
	tok := f.issue(client)
	restart := func(base string) {
		t.Helper()
		c := f.config
		c.base = base
		h, _, err := routes(c, f.db, f.vault)
		if err != nil {
			t.Fatal(err)
		}
		f.handler = h
	}
	restart("https://new.example.org")
	f.mcp(tok.Access, "tools/list", "{}", 401)
	foreign := oauthRefresh(client, tok.Refresh)
	foreign.Set("resource", "https://new.example.org/mcp")
	f.form("/oauth/token", foreign, 400)
	restart(oauthBase)
	f.mcp(tok.Access, "tools/list", "{}", 200)
	expire("UPDATE tokens SET expires_at=unixepoch()")
	f.mcp(tok.Access, "tools/list", "{}", 401)
	tok = f.token(oauthRefresh(client, tok.Refresh))
	expire("UPDATE oauth_grants SET expires_at=unixepoch()")
	f.mcp(tok.Access, "tools/list", "{}", 401)
	f.form("/oauth/token", oauthRefresh(client, tok.Refresh), 400)
	restart("http://remote.example.org")
	oauthStatus(t, f.send("GET", "/.well-known/oauth-authorization-server", "", "", false, false, ""), 404)
}

func TestMCPOAuthConcurrentCodeExchange(t *testing.T) {
	f := newOAuthFixture(t)
	client := f.register("Single-use code")
	code := f.consent(f.requestPath(client), true, f.ruleSet("default")).Get("code")
	body := oauthExchange(client, code).Encode()
	codes := make(chan int, 2)
	for range 2 {
		go func() {
			codes <- f.send("POST", "/oauth/token", body, "application/x-www-form-urlencoded", false, false, "").Code
		}()
	}
	status := []int{<-codes, <-codes}
	slices.Sort(status)
	if !slices.Equal(status, []int{200, 400}) {
		t.Fatal(status)
	}
	f.grantID()
}
