package access

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/yuudi/mailslot/server/internal/model"
	"golang.org/x/time/rate"
)

const oauthScope = "mcp:read"
const resourceMetadata = "/.well-known/oauth-protected-resource/mcp"

// A grant has one stable tokens row so refreshes preserve cursors, last use,
// rule set assignment and revocation. Only the current access digest lives there.
const oauthSchema = `
CREATE TABLE IF NOT EXISTS oauth_clients(
 id TEXT PRIMARY KEY,name TEXT NOT NULL,redirect_uris TEXT NOT NULL,created_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS oauth_requests(
 digest BLOB PRIMARY KEY,client_id TEXT NOT NULL REFERENCES oauth_clients(id),
 redirect_uri TEXT NOT NULL,resource TEXT NOT NULL,challenge TEXT NOT NULL,state TEXT NOT NULL,expires_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS oauth_codes(
 digest BLOB PRIMARY KEY,client_id TEXT NOT NULL REFERENCES oauth_clients(id),
 redirect_uri TEXT NOT NULL,resource TEXT NOT NULL,challenge TEXT NOT NULL,
 rule_set_id TEXT NOT NULL REFERENCES rule_sets(id) ON DELETE CASCADE,rule_set_version INTEGER NOT NULL,expires_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS oauth_grants(
 id TEXT PRIMARY KEY REFERENCES tokens(id) ON DELETE CASCADE,client_id TEXT NOT NULL REFERENCES oauth_clients(id),
 redirect_uri TEXT NOT NULL,resource TEXT NOT NULL,expires_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS oauth_refresh(
 digest BLOB PRIMARY KEY,grant_id TEXT NOT NULL REFERENCES oauth_grants(id) ON DELETE CASCADE,used INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS oauth_refresh_grant ON oauth_refresh(grant_id);
`

const cleanupOAuth = `
DELETE FROM oauth_requests WHERE expires_at<=unixepoch();
DELETE FROM oauth_codes WHERE expires_at<=unixepoch();
DELETE FROM oauth_refresh WHERE grant_id IN (
 SELECT g.id FROM oauth_grants g JOIN tokens t ON g.id=t.id WHERE g.expires_at<=unixepoch() OR t.revoked
);
DELETE FROM oauth_clients WHERE created_at<=unixepoch()-86400
 AND id NOT IN (SELECT client_id FROM oauth_grants)
 AND id NOT IN (SELECT client_id FROM oauth_requests)
 AND id NOT IN (SELECT client_id FROM oauth_codes);
`

func oauthSecret() string {
	var raw [32]byte
	rand.Read(raw[:])
	return base64.RawURLEncoding.EncodeToString(raw[:])
}

func oauthDigest(value string) []byte {
	hash := sha256.Sum256([]byte(value))
	return hash[:]
}

func oauthJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func oauthError(w http.ResponseWriter, status int, code string) {
	oauthJSON(w, status, object{"error": code})
}

func secureOAuthURL(u *url.URL) bool {
	if u.Hostname() == "" || u.User != nil || strings.ContainsAny(u.Host, "*\\%") {
		return false
	}
	if port := u.Port(); port != "" {
		n, err := strconv.ParseUint(port, 10, 16)
		if err != nil || n == 0 {
			return false
		}
	}
	ip, _ := netip.ParseAddr(u.Hostname())
	return u.Scheme == "https" || u.Scheme == "http" && (ip.IsLoopback() || strings.EqualFold(u.Hostname(), "localhost"))
}

func (s *Service) registerOAuth(public *http.ServeMux) {
	if s.baseURL == "" {
		return
	}
	base := s.baseURL
	resource := func(w http.ResponseWriter, r *http.Request) {
		oauthJSON(w, 200, object{
			"resource": base + "/mcp", "authorization_servers": []string{base},
			"scopes_supported": []string{oauthScope}, "bearer_methods_supported": []string{"header"},
		})
	}
	public.HandleFunc("GET "+resourceMetadata, resource)
	public.HandleFunc("GET /.well-known/oauth-protected-resource", resource)
	public.HandleFunc("GET /.well-known/oauth-authorization-server", func(w http.ResponseWriter, r *http.Request) {
		oauthJSON(w, 200, object{
			"issuer": base, "authorization_endpoint": base + "/oauth/authorize",
			"registration_endpoint": base + "/oauth/register", "token_endpoint": base + "/oauth/token",
			"revocation_endpoint": base + "/oauth/revoke", "revocation_endpoint_auth_methods_supported": []string{"none"},
			"response_types_supported": []string{"code"}, "grant_types_supported": []string{"authorization_code", "refresh_token"},
			"token_endpoint_auth_methods_supported": []string{"none"}, "code_challenge_methods_supported": []string{"S256"},
			"scopes_supported": []string{oauthScope}, "authorization_response_iss_parameter_supported": true,
		})
	})
	// Bound unauthenticated storage without relying on proxy-supplied client IPs.
	public.HandleFunc("POST /oauth/register", limitOAuth(rate.Every(6*time.Second), s.oauthRegister))
	public.HandleFunc("GET /oauth/authorize", limitOAuth(rate.Every(time.Second), s.oauthAuthorize))
	public.HandleFunc("POST /oauth/token", s.oauthToken)
	public.HandleFunc("POST /oauth/revoke", s.oauthRevoke)
}

func limitOAuth(interval rate.Limit, next http.HandlerFunc) http.HandlerFunc {
	limiter := rate.NewLimiter(interval, 30)
	return func(w http.ResponseWriter, r *http.Request) {
		if !limiter.Allow() {
			oauthError(w, 429, "temporarily_unavailable")
			return
		}
		next(w, r)
	}
}

func validRedirect(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || len(raw) > 2048 || strings.ContainsAny(raw, "#\\") || strings.ContainsFunc(raw, func(c rune) bool { return c <= ' ' || c >= 127 }) || !secureOAuthURL(u) {
		return false
	}
	q, err := url.ParseQuery(u.RawQuery)
	return err == nil && !q.Has("code") && !q.Has("state") && !q.Has("iss") && !q.Has("error")
}

func (s *Service) oauthRegister(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Name      string   `json:"client_name"`
		Redirects []string `json:"redirect_uris"`
		Method    string   `json:"token_endpoint_auth_method"`
		Grants    []string `json:"grant_types"`
		Responses []string `json:"response_types"`
		Scope     string   `json:"scope"`
	}
	media, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10))
	if media != "application/json" || d.Decode(&in) != nil || d.Decode(new(any)) != io.EOF ||
		len(in.Name) > 200 || strings.ContainsFunc(in.Name, func(c rune) bool { return unicode.IsControl(c) || unicode.Is(unicode.Cf, c) }) ||
		(in.Method != "" && in.Method != "none") || (in.Scope != "" && in.Scope != oauthScope) ||
		(in.Responses != nil && !slices.Equal(in.Responses, []string{"code"})) ||
		(in.Grants != nil && (!slices.Contains(in.Grants, "authorization_code") || slices.ContainsFunc(in.Grants, func(g string) bool { return g != "authorization_code" && g != "refresh_token" }))) {
		oauthError(w, 400, "invalid_client_metadata")
		return
	}
	if len(in.Redirects) == 0 || len(in.Redirects) > 10 || slices.ContainsFunc(in.Redirects, func(uri string) bool { return !validRedirect(uri) }) {
		oauthError(w, 400, "invalid_redirect_uri")
		return
	}
	id, now := model.ID(), time.Now().Unix()
	uris, _ := json.Marshal(in.Redirects)
	if _, err := s.db.ExecContext(r.Context(), "INSERT INTO oauth_clients(id,name,redirect_uris,created_at) VALUES(?,?,?,?)", id, in.Name, string(uris), now); err != nil {
		oauthError(w, 500, "server_error")
		return
	}
	oauthJSON(w, 201, object{
		"client_id": id, "client_id_issued_at": now, "client_name": in.Name, "redirect_uris": in.Redirects,
		"token_endpoint_auth_method": "none", "grant_types": []string{"authorization_code", "refresh_token"},
		"response_types": []string{"code"}, "scope": oauthScope,
	})
}

func (s *Service) oauthAuthorize(w http.ResponseWriter, r *http.Request) {
	if len(r.URL.RawQuery) > 8192 {
		oauthError(w, 400, "invalid_request")
		return
	}
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil || len(q.Get("state")) > 2048 {
		oauthError(w, 400, "invalid_request")
		return
	}
	for _, v := range q {
		if len(v) != 1 {
			oauthError(w, 400, "invalid_request")
			return
		}
	}
	client, redirect := q.Get("client_id"), q.Get("redirect_uri")
	var raw []byte
	var uris []string
	err = s.db.QueryRowContext(r.Context(), "SELECT redirect_uris FROM oauth_clients WHERE id=?", client).Scan(&raw)
	if err != nil || json.Unmarshal(raw, &uris) != nil || !slices.Contains(uris, redirect) {
		oauthError(w, 400, "invalid_request")
		return
	}
	challenge := q.Get("code_challenge")
	decoded, err := base64.RawURLEncoding.Strict().DecodeString(challenge)
	switch {
	case q.Get("response_type") != "code":
		oauthError(w, 400, "unsupported_response_type")
	case q.Get("resource") != s.baseURL+"/mcp":
		oauthError(w, 400, "invalid_target")
	case q.Has("scope") && q.Get("scope") != oauthScope:
		oauthError(w, 400, "invalid_scope")
	case q.Get("code_challenge_method") != "S256" || len(challenge) != 43 || err != nil || len(decoded) != sha256.Size:
		oauthError(w, 400, "invalid_request")
	default:
		request := oauthSecret()
		_, err = s.db.ExecContext(r.Context(), `INSERT INTO oauth_requests(digest,client_id,redirect_uri,resource,challenge,state,expires_at)
		 VALUES(?,?,?,?,?,?,unixepoch()+600)`, oauthDigest(request), client, redirect, q.Get("resource"), challenge, q.Get("state"))
		if err != nil {
			oauthError(w, 500, "server_error")
			return
		}
		http.Redirect(w, r, s.baseURL+"/#oauth?request="+request, http.StatusFound)
	}
}

var oauthConfirmation = errors.New("oauth_confirmation_required")

// The browser only supplies the decision and selected rule set. All client and
// callback data comes from the same validated, single-use pending request.
func (s *Service) oauthConsent(r *http.Request) (any, error) {
	digest := oauthDigest(r.PathValue("request"))
	resource := s.baseURL + "/mcp"
	var client, redirect string
	if r.Method == http.MethodGet {
		var name string
		var expires int64
		err := s.db.QueryRowContext(r.Context(), `SELECT c.name,c.id,p.redirect_uri,p.expires_at
		 FROM oauth_requests p JOIN oauth_clients c ON c.id=p.client_id
		 WHERE p.digest=? AND p.resource=? AND p.expires_at>unixepoch()`, digest, resource).Scan(&name, &client, &redirect, &expires)
		return object{"client_name": name, "client_id": client, "redirect_uri": redirect, "resource": resource, "scope": oauthScope, "expires_at": expires}, err
	}
	var in struct {
		Approve        *bool  `json:"approve"`
		RuleSetID      string `json:"rule_set_id"`
		RuleSetVersion int64  `json:"rule_set_version"`
	}
	if decode(r, &in) != nil || in.Approve == nil {
		return nil, invalid
	}
	tx, err := s.db.BeginTx(r.Context(), nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var challenge, state string
	err = tx.QueryRow(`DELETE FROM oauth_requests WHERE digest=? AND resource=? AND expires_at>unixepoch()
	 RETURNING client_id,redirect_uri,challenge,state`, digest, resource).Scan(&client, &redirect, &challenge, &state)
	if err != nil {
		return nil, err
	}
	response := url.Values{"iss": {s.baseURL}}
	if state != "" {
		response.Set("state", state)
	}
	if *in.Approve {
		code := oauthSecret()
		res, err := tx.Exec(`INSERT INTO oauth_codes(digest,client_id,redirect_uri,resource,challenge,rule_set_id,rule_set_version,expires_at)
		 SELECT ?,?,?,?,?,id,version,unixepoch()+120 FROM rule_sets WHERE id=? AND version=?`,
			oauthDigest(code), client, redirect, resource, challenge, in.RuleSetID, in.RuleSetVersion)
		if err = affected(res, err); err != nil {
			return nil, err
		}
		response.Set("code", code)
	} else {
		response.Set("error", "access_denied")
	}
	u, err := url.Parse(redirect)
	if err != nil {
		return nil, err
	}
	if u.RawQuery != "" {
		u.RawQuery += "&"
	}
	u.RawQuery += response.Encode()
	return object{"redirect_uri": u.String()}, tx.Commit()
}
