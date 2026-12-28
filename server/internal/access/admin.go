// Package access serves the administrator's authorization API and read-only MCP.
package access

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/yuudi/mailslot/server/internal/model"
)

type Sync interface {
	Refresh(context.Context, []string, bool)
	AttachmentStatus(context.Context, model.Message, model.Attachment) error
	AttachmentRange(context.Context, model.Message, model.Attachment, int, int) ([]byte, int64, error)
}
type Service struct {
	db         *sql.DB
	sync       Sync
	publicHost string
	baseURL    string
}

const schema = `
CREATE TABLE IF NOT EXISTS roles(id TEXT PRIMARY KEY,data TEXT NOT NULL,version INTEGER NOT NULL DEFAULT 1);
CREATE TABLE IF NOT EXISTS tokens(id TEXT PRIMARY KEY,name TEXT NOT NULL,prefix TEXT NOT NULL,digest BLOB UNIQUE NOT NULL,role_id TEXT NOT NULL REFERENCES roles(id) ON DELETE CASCADE,created_at INTEGER NOT NULL,last_used INTEGER NOT NULL DEFAULT 0,expires_at INTEGER NOT NULL,revoked INTEGER NOT NULL DEFAULT 0,epoch INTEGER NOT NULL DEFAULT 1);
CREATE TABLE IF NOT EXISTS cursors(id TEXT PRIMARY KEY,token TEXT NOT NULL REFERENCES tokens(id) ON DELETE CASCADE,epoch INTEGER NOT NULL,kind TEXT NOT NULL,ts INTEGER NOT NULL,data BLOB NOT NULL);
CREATE INDEX IF NOT EXISTS cursor_expiry ON cursors(ts);
INSERT OR IGNORE INTO roles(id,data) VALUES('default','{"id":"default","name":"Default","all":true,"global":{"default":{"kind":"deny","fields":[]}}}');
DELETE FROM cursors WHERE ts<=unixepoch()-5184000;
`

func New(db *sql.DB, sync Sync, baseURL ...string) (*Service, error) {
	var host, base string
	if len(baseURL) > 0 {
		u, e := url.Parse(baseURL[0])
		if e != nil {
			return nil, e
		}
		host = u.Host
		if secureOAuthURL(u) {
			base = strings.TrimRight(baseURL[0], "/")
		}
	}
	if _, err := db.Exec(schema + oauthSchema + visibilitySchema + historySchema + cleanupHistory + cleanupOAuth); err != nil {
		return nil, err
	}
	return &Service{db: db, sync: sync, publicHost: host, baseURL: base}, nil
}

type queryer interface {
	Query(string, ...any) (*sql.Rows, error)
}

func roles(db queryer) ([]Role, error) {
	rows, e := db.Query(`SELECT data,version,
	(SELECT count(*) FROM tokens WHERE role_id=roles.id AND revoked=0 AND id NOT IN (SELECT id FROM oauth_grants)),
	(SELECT count(*) FROM tokens t JOIN oauth_grants g ON t.id=g.id WHERE t.role_id=roles.id AND t.revoked=0 AND g.expires_at>unixepoch())
	FROM roles ORDER BY rowid`)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	list := []Role{}
	for rows.Next() {
		var data []byte
		var r Role
		var count, grants int
		var version int64
		if e = rows.Scan(&data, &version, &count, &grants); e != nil {
			return nil, e
		}
		if e = json.Unmarshal(data, &r); e != nil {
			return nil, e
		}
		if e = r.compile(); e != nil {
			return nil, e
		}
		r.Version, r.TokenCount, r.OAuthCount = version, count, grants
		list = append(list, r)
	}
	return list, rows.Err()
}

func (s *Service) ForgetMailbox(tx *sql.Tx, id string) error {
	return s.removeMailboxRules(tx, id, true)
}

func (s *Service) ResetOverrides(tx *sql.Tx, id string) error {
	return s.removeMailboxRules(tx, id, false)
}

func (s *Service) removeMailboxRules(tx *sql.Tx, id string, forget bool) error {
	list, e := roles(tx)
	if e != nil {
		return e
	}
	for _, r := range list {
		if _, ok := r.Overrides[id]; !ok && (!forget || !slices.Contains(r.Mailboxes, id)) {
			continue
		}
		delete(r.Overrides, id)
		if forget {
			r.Mailboxes = slices.DeleteFunc(r.Mailboxes, func(v string) bool { return v == id })
		}
		r.Version, r.TokenCount, r.OAuthCount = 0, 0, 0
		data, _ := json.Marshal(r)
		if _, e = tx.Exec("UPDATE roles SET data=?,version=version+1 WHERE id=?", string(data), r.ID); e != nil {
			return e
		}
	}
	return nil
}

func (s *Service) role(id string) (Role, error) {
	var r Role
	var data []byte
	if id == "" {
		id = "default"
	}
	err := s.db.QueryRow("SELECT data FROM roles WHERE id=?", id).Scan(&data)
	if err == nil {
		err = json.Unmarshal(data, &r)
	}
	if err == nil {
		err = r.compile()
	}
	return r, err
}

var invalid = errors.New("invalid_request")

func decode(r *http.Request, v any) error {
	if err := json.NewDecoder(r.Body).Decode(v); err != nil {
		return invalid
	}
	return nil
}

type endpoint func(*http.Request) (any, error)

func (s *Service) Register(api, public *http.ServeMux) {
	public.Handle("/mcp", s.handler())
	s.registerOAuth(public)
	for pattern, h := range map[string]endpoint{
		"GET /api/mcp-oauth/requests/{request}":  s.oauthConsent,
		"POST /api/mcp-oauth/requests/{request}": s.oauthConsent,
		"GET /api/mcp-oauth/grants":              s.oauthGrants,
		"PUT /api/mcp-oauth/grants/{id}":         s.saveOAuthGrant,
		"DELETE /api/mcp-oauth/grants/{id}":      s.saveOAuthGrant,
		"GET /api/roles":                         func(*http.Request) (any, error) { return roles(s.db) },
		"POST /api/roles":                        s.saveRole, "PUT /api/roles/{id}": s.saveRole, "POST /api/roles/{id}/duplicate": s.saveRole,
		"DELETE /api/roles/{id}": s.deleteRole,
		"GET /api/tokens":        s.tokens, "POST /api/tokens": s.saveToken, "PUT /api/tokens/{id}": s.saveToken, "DELETE /api/tokens/{id}": s.saveToken,
		"GET /api/messages": s.messages, "GET /api/messages/{id}": s.preview, "POST /api/preview": s.preview,
	} {
		api.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			value, err := h(r)
			if err != nil {
				status, code := 500, "internal_error"
				switch err {
				case invalid, invalidRule:
					status, code = 400, err.Error()
				case oauthConfirmation:
					status, code = 409, err.Error()
				case sql.ErrNoRows:
					status, code = 404, "not_found"
				}
				w.WriteHeader(status)
				value = object{"error": code}
			}
			json.NewEncoder(w).Encode(value)
		})
	}
}
func (s *Service) saveRole(req *http.Request) (any, error) {
	var r Role
	if e := decode(req, &r); e != nil {
		return nil, e
	}
	id := req.PathValue("id")
	if req.Method == "POST" {
		if id != "" {
			src, e := s.role(id)
			if e != nil {
				return nil, e
			}
			src.Name = r.Name
			r = src
		}
		r.ID = model.ID()
	} else {
		r.ID = id
	}
	if strings.TrimSpace(r.Name) == "" {
		return nil, invalid
	}
	if e := r.compile(); e != nil {
		return nil, e
	}
	r.Version, r.TokenCount, r.OAuthCount = 0, 0, 0
	data, _ := json.Marshal(r)
	if req.Method == "POST" {
		_, e := s.db.Exec("INSERT INTO roles(id,data) VALUES(?,?)", r.ID, string(data))
		r.Version = 1
		return r, e
	}
	// Serialize confirmation with code redemption and grant reassignment.
	tx, e := s.db.BeginTx(req.Context(), nil)
	if e != nil {
		return nil, e
	}
	defer tx.Rollback()
	if req.URL.Query().Get("confirm_oauth") != "true" {
		var active bool
		e = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM tokens t JOIN oauth_grants g ON g.id=t.id
		 WHERE t.role_id=? AND t.revoked=0 AND g.expires_at>unixepoch())`, id).Scan(&active)
		if e != nil {
			return nil, e
		}
		if active {
			return nil, oauthConfirmation
		}
	}
	e = tx.QueryRow("UPDATE roles SET data=?,version=version+1 WHERE id=? RETURNING version", string(data), id).Scan(&r.Version)
	if e != nil {
		return nil, e
	}
	return r, tx.Commit()
}
func affected(res sql.Result, e error) error {
	if e != nil {
		return e
	}
	n, e := res.RowsAffected()
	if e == nil && n == 0 {
		return sql.ErrNoRows
	}
	return e
}
func (s *Service) deleteRole(req *http.Request) (any, error) {
	id := req.PathValue("id")
	if id == "default" || req.URL.Query().Get("confirm") != "true" {
		return nil, invalid
	}
	return object{}, affected(s.db.Exec("DELETE FROM roles WHERE id=?", id))
}
func (s *Service) tokens(*http.Request) (any, error) {
	rows, e := s.db.Query(`SELECT id,name,prefix,role_id,created_at,last_used,expires_at,CASE WHEN revoked THEN 'revoked' WHEN expires_at>0 AND expires_at<=unixepoch() THEN 'expired' ELSE 'active' END FROM tokens WHERE id NOT IN (SELECT id FROM oauth_grants) ORDER BY rowid DESC`)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	list := []object{}
	for rows.Next() {
		var id, name, prefix, role, status string
		var created, used, expires int64
		if e = rows.Scan(&id, &name, &prefix, &role, &created, &used, &expires, &status); e != nil {
			return nil, e
		}
		list = append(list, object{"id": id, "name": name, "prefix": prefix, "role_id": role, "created_at": created, "last_used": used, "expires_at": expires, "status": status})
	}
	return list, rows.Err()
}

func (s *Service) saveToken(req *http.Request) (any, error) {
	id := req.PathValue("id")
	if req.Method == "DELETE" {
		return object{}, affected(s.db.Exec("UPDATE tokens SET revoked=1 WHERE id=? AND id NOT IN (SELECT id FROM oauth_grants)", id))
	}
	var t struct {
		Name    string `json:"name"`
		RoleID  string `json:"role_id"`
		Expires int64  `json:"expires_at"`
	}
	if decode(req, &t) != nil || t.RoleID == "" {
		return nil, invalid
	}
	if _, e := s.role(t.RoleID); e != nil {
		return nil, e
	}
	if req.Method == "PUT" {
		return object{}, affected(s.db.Exec("UPDATE tokens SET epoch=epoch+(role_id<>?),role_id=? WHERE id=? AND revoked=0 AND id NOT IN (SELECT id FROM oauth_grants)", t.RoleID, t.RoleID, id))
	}
	if strings.TrimSpace(t.Name) == "" || t.Expires < 0 {
		return nil, invalid
	}
	key := "ms_" + model.ID() + model.ID()
	d := sha256.Sum256([]byte(key))
	_, e := s.db.Exec("INSERT INTO tokens(id,name,prefix,digest,role_id,created_at,expires_at) VALUES(?,?,?,?,?,?,?)", model.ID(), t.Name, key[:11], d[:], t.RoleID, time.Now().Unix(), t.Expires)
	return object{"token": key}, e
}
func (s *Service) preview(req *http.Request) (any, error) {
	var p struct {
		Role Role   `json:"role"`
		ID   string `json:"id"`
	}
	var e error
	if req.Method == "POST" {
		if decode(req, &p) != nil {
			return nil, invalid
		}
		e = p.Role.compile()
	} else {
		p.ID = req.PathValue("id")
		p.Role, e = s.role(req.URL.Query().Get("role_id"))
	}
	if e != nil {
		return nil, e
	}
	m, b, _, e := s.message(p.ID, p.Role.ID)
	if e != nil {
		return nil, e
	}
	trace := []object{}
	a := p.Role.decide(m, b, &trace)
	v := a.project(m, b, 200)
	if a.Kind == "allow" {
		v["body"] = m.Text
	}
	return object{"message": m, "trace": trace, "decision": a.Kind, "visible": v}, nil
}
func (s *Service) messages(req *http.Request) (any, error) {
	q := req.URL.Query()
	page, _ := strconv.Atoi(q.Get("page"))
	limit, _ := strconv.Atoi(q.Get("limit"))
	if page < 1 {
		page = 1
	}
	if limit < 1 || limit > 100 {
		limit = 20
	}
	r, e := s.role(q.Get("role_id"))
	if e != nil {
		return nil, e
	}
	items := []object{}
	total, visible := 0, 0
	filter := messageFilter{query: q.Get("q"), mailboxID: q.Get("mailbox_id")}
	e = s.scan(req.Context(), nil, filter, func(m model.Message, b model.Mailbox, _ string) bool {
		if !(Search{Query: q.Get("q")}).matches(m, b, Action{Kind: "allow"}) {
			return true
		}
		a := r.decide(m, b, nil)
		if a.Kind != "deny" && active(m, b) {
			visible++
		}
		if total/limit == page-1 {
			items = append(items, object{"id": m.ID, "mailbox_id": b.ID, "subject": m.Subject, "from": m.From, "received_at": m.ReceivedAt, "decision": a.Kind, "parse_error": m.ParseError})
		}
		total++
		return true
	})
	return object{"items": items, "total": total, "visible": visible}, e
}
