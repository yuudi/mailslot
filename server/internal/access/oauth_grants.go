package access

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"errors"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/yuudi/mailslot/server/internal/model"
)

const (
	oauthAccessLifetime = time.Hour
	oauthGrantLifetime  = 30 * 24 * time.Hour
)

func oauthGrantForm(w http.ResponseWriter, r *http.Request) (url.Values, bool) {
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || media != "application/x-www-form-urlencoded" {
		oauthError(w, http.StatusBadRequest, "invalid_request")
		return nil, false
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	if err := r.ParseForm(); err != nil {
		oauthError(w, http.StatusBadRequest, "invalid_request")
		return nil, false
	}
	form := r.PostForm
	for _, values := range form {
		if len(values) > 1 {
			oauthError(w, http.StatusBadRequest, "invalid_request")
			return nil, false
		}
	}
	if len(r.Header.Values("Authorization")) > 0 || form.Has("client_secret") || form.Has("client_assertion") || form.Has("client_assertion_type") {
		oauthError(w, http.StatusBadRequest, "invalid_client")
		return nil, false
	}
	if form.Get("client_id") == "" {
		oauthError(w, http.StatusBadRequest, "invalid_request")
		return nil, false
	}
	return form, true
}

func oauthVerifierValid(verifier string) bool {
	if len(verifier) < 43 || len(verifier) > 128 {
		return false
	}
	for _, ch := range verifier {
		if !(ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z' || ch >= '0' && ch <= '9' || strings.ContainsRune("-._~", ch)) {
			return false
		}
	}
	return true
}

func (s *Service) oauthToken(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
	form, ok := oauthGrantForm(w, r)
	if !ok {
		return
	}
	switch form.Get("grant_type") {
	case "authorization_code":
		if form.Get("code") == "" || form.Get("redirect_uri") == "" || form.Get("code_verifier") == "" {
			oauthError(w, http.StatusBadRequest, "invalid_request")
			return
		}
	case "refresh_token":
		if form.Get("refresh_token") == "" {
			oauthError(w, http.StatusBadRequest, "invalid_request")
			return
		}
	case "":
		oauthError(w, http.StatusBadRequest, "invalid_request")
		return
	default:
		oauthError(w, http.StatusBadRequest, "unsupported_grant_type")
		return
	}
	// Some OAuth libraries omit resource when refreshing. Only the original
	// audience can be inherited, and the grant query checks that binding.
	if form.Get("grant_type") == "refresh_token" && !form.Has("resource") {
		form.Set("resource", s.baseURL+"/mcp")
	}
	if form.Get("resource") != s.baseURL+"/mcp" {
		oauthError(w, http.StatusBadRequest, "invalid_target")
		return
	}
	if form.Has("scope") && form.Get("scope") != oauthScope {
		oauthError(w, http.StatusBadRequest, "invalid_scope")
		return
	}

	response, oauthErr, err := s.exchangeOAuthToken(r.Context(), form)
	switch {
	case err != nil:
		oauthError(w, http.StatusInternalServerError, "server_error")
	case oauthErr != "":
		oauthError(w, http.StatusBadRequest, oauthErr)
	default:
		oauthJSON(w, http.StatusOK, response)
	}
}

func (s *Service) exchangeOAuthToken(ctx context.Context, form url.Values) (object, string, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, "", err
	}
	defer tx.Rollback()
	clientID, resource := form.Get("client_id"), form.Get("resource")
	var known int
	err = tx.QueryRowContext(ctx, "SELECT 1 FROM oauth_clients WHERE id=?", clientID).Scan(&known)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, "invalid_client", nil
	}
	if err != nil {
		return nil, "", err
	}
	now := time.Now().Unix()
	accessToken, refreshToken := oauthSecret(), oauthSecret()
	accessExpires := now + int64(oauthAccessLifetime/time.Second)
	var id string
	switch form.Get("grant_type") {
	case "authorization_code":
		verifier := form.Get("code_verifier")
		if !oauthVerifierValid(verifier) {
			return nil, "invalid_grant", nil
		}
		digest := oauthDigest(form.Get("code"))
		var challenge, ruleSetID string
		err = tx.QueryRowContext(ctx, `SELECT c.challenge,c.rule_set_id FROM oauth_codes c
			JOIN rule_sets r ON r.id=c.rule_set_id AND r.version=c.rule_set_version
			WHERE c.digest=? AND c.client_id=? AND c.redirect_uri=? AND c.resource=? AND c.expires_at>?`,
			digest, clientID, form.Get("redirect_uri"), resource, now).Scan(&challenge, &ruleSetID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, "invalid_grant", nil
		}
		if err != nil {
			return nil, "", err
		}
		proof := base64.RawURLEncoding.EncodeToString(oauthDigest(verifier))
		if subtle.ConstantTimeCompare([]byte(proof), []byte(challenge)) != 1 {
			return nil, "invalid_grant", nil
		}
		if _, err = tx.ExecContext(ctx, "DELETE FROM oauth_codes WHERE digest=?", digest); err != nil {
			return nil, "", err
		}

		id = model.ID()
		name := "OAuth " + clientID[:min(len(clientID), 12)]
		if _, err = tx.ExecContext(ctx, `INSERT INTO tokens(id,name,prefix,digest,rule_set_id,created_at,expires_at)
			VALUES(?,?,'',?,?,?,?)`, id, name, oauthDigest(accessToken), ruleSetID, now, accessExpires); err != nil {
			return nil, "", err
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO oauth_grants(id,client_id,redirect_uri,resource,expires_at)
			VALUES(?,?,?,?,?)`, id, clientID, form.Get("redirect_uri"), resource, now+int64(oauthGrantLifetime/time.Second)); err != nil {
			return nil, "", err
		}
	case "refresh_token":
		digest := oauthDigest(form.Get("refresh_token"))
		var used, revoked bool
		var grantExpires int64
		err = tx.QueryRowContext(ctx, `SELECT g.id,g.expires_at,f.used,t.revoked FROM oauth_refresh f
			JOIN oauth_grants g ON g.id=f.grant_id JOIN tokens t ON t.id=g.id
			WHERE f.digest=? AND g.client_id=? AND g.resource=?`, digest, clientID, resource).Scan(&id, &grantExpires, &used, &revoked)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, "invalid_grant", nil
		}
		if err != nil {
			return nil, "", err
		}
		if revoked || grantExpires <= now {
			return nil, "invalid_grant", nil
		}
		if used {
			if _, err = tx.ExecContext(ctx, "UPDATE tokens SET revoked=1 WHERE id=?", id); err != nil {
				return nil, "", err
			}
			return nil, "invalid_grant", tx.Commit()
		}
		if _, err = tx.ExecContext(ctx, "UPDATE oauth_refresh SET used=1 WHERE digest=?", digest); err != nil {
			return nil, "", err
		}
		accessExpires = min(accessExpires, grantExpires)
		if _, err = tx.ExecContext(ctx, "UPDATE tokens SET digest=?,expires_at=? WHERE id=?", oauthDigest(accessToken), accessExpires, id); err != nil {
			return nil, "", err
		}
	}

	if _, err = tx.ExecContext(ctx, "INSERT INTO oauth_refresh(digest,grant_id) VALUES(?,?)", oauthDigest(refreshToken), id); err != nil {
		return nil, "", err
	}
	response := object{"access_token": accessToken, "token_type": "Bearer", "expires_in": accessExpires - now, "refresh_token": refreshToken, "scope": oauthScope}
	return response, "", tx.Commit()
}

func (s *Service) oauthRevoke(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	form, ok := oauthGrantForm(w, r)
	if !ok {
		return
	}
	if form.Get("token") == "" {
		oauthError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	if form.Has("resource") && form.Get("resource") != s.baseURL+"/mcp" {
		oauthError(w, http.StatusBadRequest, "invalid_target")
		return
	}
	clientID := form.Get("client_id")
	var known int
	err := s.db.QueryRowContext(r.Context(), "SELECT 1 FROM oauth_clients WHERE id=?", clientID).Scan(&known)
	if errors.Is(err, sql.ErrNoRows) {
		oauthError(w, http.StatusBadRequest, "invalid_client")
		return
	}
	if err == nil {
		digest := oauthDigest(form.Get("token"))
		_, err = s.db.ExecContext(r.Context(), `UPDATE tokens SET revoked=1
			WHERE id IN (SELECT id FROM oauth_grants WHERE client_id=? AND resource=?)
			AND (digest=? OR id=(SELECT grant_id FROM oauth_refresh WHERE digest=?))`,
			clientID, s.baseURL+"/mcp", digest, digest)
	}
	if err != nil {
		oauthError(w, http.StatusInternalServerError, "server_error")
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (s *Service) oauthGrants(req *http.Request) (any, error) {
	rows, err := s.db.QueryContext(req.Context(), `SELECT t.id,c.id,c.name,t.rule_set_id,t.created_at,t.last_used,g.expires_at,
		CASE WHEN t.revoked THEN 'revoked' WHEN g.expires_at<=unixepoch() THEN 'expired' ELSE 'active' END,g.redirect_uri
		FROM oauth_grants g JOIN tokens t ON t.id=g.id JOIN oauth_clients c ON c.id=g.client_id ORDER BY t.rowid DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list := []object{}
	for rows.Next() {
		var id, clientID, clientName, ruleSetID, status, redirectURI string
		var created, used, expires int64
		if err := rows.Scan(&id, &clientID, &clientName, &ruleSetID, &created, &used, &expires, &status, &redirectURI); err != nil {
			return nil, err
		}
		list = append(list, object{"id": id, "client_id": clientID, "client_name": clientName, "rule_set_id": ruleSetID,
			"created_at": created, "last_used": used, "expires_at": expires, "status": status, "redirect_uri": redirectURI})
	}
	return list, rows.Err()
}

func (s *Service) saveOAuthGrant(req *http.Request) (any, error) {
	id := req.PathValue("id")
	if req.Method == http.MethodDelete {
		return object{}, affected(s.db.ExecContext(req.Context(),
			"UPDATE tokens SET revoked=1 WHERE id=? AND id IN (SELECT id FROM oauth_grants)", id))
	}

	var input struct {
		RuleSetID      string `json:"rule_set_id"`
		RuleSetVersion int64  `json:"rule_set_version"`
		Confirm        bool   `json:"confirm"`
	}
	if decode(req, &input) != nil || input.RuleSetID == "" || input.RuleSetVersion < 1 || !input.Confirm {
		return nil, invalid
	}
	err := affected(s.db.ExecContext(req.Context(), `UPDATE tokens SET rule_set_id=?,epoch=epoch+1
		WHERE id=? AND revoked=0 AND id IN (SELECT id FROM oauth_grants WHERE expires_at>unixepoch())
		AND EXISTS (SELECT 1 FROM rule_sets WHERE id=? AND version=?)`,
		input.RuleSetID, id, input.RuleSetID, input.RuleSetVersion))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, invalid
	}
	return object{}, err
}
