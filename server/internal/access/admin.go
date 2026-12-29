// Package access serves the administrator's authorization API and read-only MCP.
package access

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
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
CREATE TABLE IF NOT EXISTS rule_sets(id TEXT PRIMARY KEY,data TEXT NOT NULL,version INTEGER NOT NULL DEFAULT 1);
CREATE TABLE IF NOT EXISTS tokens(id TEXT PRIMARY KEY,name TEXT NOT NULL,prefix TEXT NOT NULL,digest BLOB UNIQUE NOT NULL,rule_set_id TEXT NOT NULL REFERENCES rule_sets(id) ON DELETE CASCADE,created_at INTEGER NOT NULL,last_used INTEGER NOT NULL DEFAULT 0,expires_at INTEGER NOT NULL,revoked INTEGER NOT NULL DEFAULT 0,epoch INTEGER NOT NULL DEFAULT 1);
CREATE TABLE IF NOT EXISTS cursors(id TEXT PRIMARY KEY,token TEXT NOT NULL REFERENCES tokens(id) ON DELETE CASCADE,epoch INTEGER NOT NULL,kind TEXT NOT NULL,ts INTEGER NOT NULL,data BLOB NOT NULL);
CREATE INDEX IF NOT EXISTS cursor_expiry ON cursors(ts);
INSERT OR IGNORE INTO rule_sets(id,data) VALUES('default','{"id":"default","name":"Default","all":true,"global":{"default":{"kind":"deny","fields":[]}}}');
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

// Version and grant counts are server-managed, outside the editable rule set.
type ruleSetInfo struct {
	RuleSet
	Version    int64 `json:"version"`
	OAuthCount int   `json:"oauth_count"`
	TokenCount int   `json:"token_count"`
}

func ruleSets(db queryer) ([]ruleSetInfo, error) {
	rows, e := db.Query(`SELECT data,version,
	(SELECT count(*) FROM tokens WHERE rule_set_id=rule_sets.id AND revoked=0 AND id NOT IN (SELECT id FROM oauth_grants)),
	(SELECT count(*) FROM tokens t JOIN oauth_grants g ON t.id=g.id WHERE t.rule_set_id=rule_sets.id AND t.revoked=0 AND g.expires_at>unixepoch())
	FROM rule_sets ORDER BY rowid`)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	list := []ruleSetInfo{}
	for rows.Next() {
		var data []byte
		var r ruleSetInfo
		if e = rows.Scan(&data, &r.Version, &r.TokenCount, &r.OAuthCount); e != nil {
			return nil, e
		}
		if e = json.Unmarshal(data, &r.RuleSet); e != nil {
			return nil, e
		}
		if e = r.compile(); e != nil {
			return nil, e
		}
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
	list, e := ruleSets(tx)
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
		data, _ := json.Marshal(r.RuleSet)
		if _, e = tx.Exec("UPDATE rule_sets SET data=?,version=version+1 WHERE id=?", string(data), r.ID); e != nil {
			return e
		}
	}
	return nil
}

func (s *Service) ruleSet(id string) (RuleSet, error) {
	var r RuleSet
	var data []byte
	if id == "" {
		id = "default"
	}
	err := s.db.QueryRow("SELECT data FROM rule_sets WHERE id=?", id).Scan(&data)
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
		"GET /api/rule-sets":                     func(*http.Request) (any, error) { return ruleSets(s.db) },
		"POST /api/rule-sets":                    s.saveRuleSet, "PUT /api/rule-sets/{id}": s.saveRuleSet, "POST /api/rule-sets/{id}/duplicate": s.saveRuleSet,
		"DELETE /api/rule-sets/{id}": s.deleteRuleSet,
		"GET /api/tokens":            s.tokens, "POST /api/tokens": s.saveToken, "PUT /api/tokens/{id}": s.saveToken, "DELETE /api/tokens/{id}": s.saveToken,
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
func (s *Service) saveRuleSet(req *http.Request) (any, error) {
	var r RuleSet
	if e := decode(req, &r); e != nil {
		return nil, e
	}
	id := req.PathValue("id")
	if req.Method == "POST" {
		if id != "" {
			src, e := s.ruleSet(id)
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
	data, _ := json.Marshal(r)
	if req.Method == "POST" {
		_, e := s.db.Exec("INSERT INTO rule_sets(id,data) VALUES(?,?)", r.ID, string(data))
		return ruleSetInfo{RuleSet: r, Version: 1}, e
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
		 WHERE t.rule_set_id=? AND t.revoked=0 AND g.expires_at>unixepoch())`, id).Scan(&active)
		if e != nil {
			return nil, e
		}
		if active {
			return nil, oauthConfirmation
		}
	}
	var version int64
	e = tx.QueryRow("UPDATE rule_sets SET data=?,version=version+1 WHERE id=? RETURNING version", string(data), id).Scan(&version)
	if e != nil {
		return nil, e
	}
	return ruleSetInfo{RuleSet: r, Version: version}, tx.Commit()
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
func (s *Service) deleteRuleSet(req *http.Request) (any, error) {
	id := req.PathValue("id")
	if id == "default" || req.URL.Query().Get("confirm") != "true" {
		return nil, invalid
	}
	return object{}, affected(s.db.Exec("DELETE FROM rule_sets WHERE id=?", id))
}
func (s *Service) tokens(*http.Request) (any, error) {
	rows, e := s.db.Query(`SELECT id,name,prefix,rule_set_id,created_at,last_used,expires_at,CASE WHEN revoked THEN 'revoked' WHEN expires_at>0 AND expires_at<=unixepoch() THEN 'expired' ELSE 'active' END FROM tokens WHERE id NOT IN (SELECT id FROM oauth_grants) ORDER BY rowid DESC`)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	list := []object{}
	for rows.Next() {
		var id, name, prefix, ruleSet, status string
		var created, used, expires int64
		if e = rows.Scan(&id, &name, &prefix, &ruleSet, &created, &used, &expires, &status); e != nil {
			return nil, e
		}
		list = append(list, object{"id": id, "name": name, "prefix": prefix, "rule_set_id": ruleSet, "created_at": created, "last_used": used, "expires_at": expires, "status": status})
	}
	return list, rows.Err()
}

func (s *Service) saveToken(req *http.Request) (any, error) {
	id := req.PathValue("id")
	if req.Method == "DELETE" {
		return object{}, affected(s.db.Exec("UPDATE tokens SET revoked=1 WHERE id=? AND id NOT IN (SELECT id FROM oauth_grants)", id))
	}
	var t struct {
		Name      string `json:"name"`
		RuleSetID string `json:"rule_set_id"`
		Expires   int64  `json:"expires_at"`
	}
	if decode(req, &t) != nil || t.RuleSetID == "" {
		return nil, invalid
	}
	if _, e := s.ruleSet(t.RuleSetID); e != nil {
		return nil, e
	}
	if req.Method == "PUT" {
		return object{}, affected(s.db.Exec("UPDATE tokens SET epoch=epoch+(rule_set_id<>?),rule_set_id=? WHERE id=? AND revoked=0 AND id NOT IN (SELECT id FROM oauth_grants)", t.RuleSetID, t.RuleSetID, id))
	}
	if strings.TrimSpace(t.Name) == "" || t.Expires < 0 {
		return nil, invalid
	}
	key := "ms_" + model.ID() + model.ID()
	d := sha256.Sum256([]byte(key))
	_, e := s.db.Exec("INSERT INTO tokens(id,name,prefix,digest,rule_set_id,created_at,expires_at) VALUES(?,?,?,?,?,?,?)", model.ID(), t.Name, key[:11], d[:], t.RuleSetID, time.Now().Unix(), t.Expires)
	return object{"token": key}, e
}

// A draft can still be tested against retained mail. Keep its match trace
// separate from what MCP can disclose in the current mailbox state.
func (r RuleSet) preview(m model.Message, b model.Mailbox, trace *[]object) (Action, string) {
	if active(m, b) {
		return r.decide(m, b, trace), ""
	}
	if trace != nil {
		r.decide(m, b, trace)
	}
	if !model.InScope(b, m) {
		return deny, "out_of_scope"
	}
	return deny, b.Status
}

func (s *Service) preview(req *http.Request) (any, error) {
	id := req.PathValue("id")
	var rules RuleSet
	var e error
	if req.Method == "POST" {
		var draft struct {
			RuleSet *RuleSet `json:"rule_set"`
			ID      string   `json:"id"`
		}
		if decode(req, &draft) != nil || draft.RuleSet == nil || draft.ID == "" {
			return nil, invalid
		}
		rules, id = *draft.RuleSet, draft.ID
		e = rules.compile()
	} else {
		rules, e = s.ruleSet(req.URL.Query().Get("rule_set_id"))
	}
	if e != nil {
		return nil, e
	}
	m, b, _, e := s.message(id, "")
	if e != nil {
		return nil, e
	}
	trace := []object{}
	a, blockedBy := rules.preview(m, b, &trace)
	v := a.project(m, b, 200)
	if a.Kind == "allow" {
		v["body"] = m.Text
	}
	return object{"message": m, "trace": trace, "decision": a.Kind, "blocked_by": blockedBy, "visible": v}, nil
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
	filter := messageFilter{query: q.Get("q"), mailboxID: q.Get("mailbox_id")}
	summary := q.Get("summary") == "true"
	if summary && filter.query == "" {
		return s.recentMessageSummaries(req.Context(), filter.mailboxID, page, limit)
	}
	var rules RuleSet
	if !summary {
		var e error
		rules, e = s.ruleSet(q.Get("rule_set_id"))
		if e != nil {
			return nil, e
		}
	}
	items := []object{}
	total, visible := 0, 0
	search := Search{Query: filter.query}
	e := s.scan(req.Context(), nil, filter, func(m model.Message, b model.Mailbox, _ string) bool {
		if !search.matches(m, b, Action{Kind: "allow"}) {
			return true
		}
		var decision string
		if !summary {
			a, _ := rules.preview(m, b, nil)
			decision = a.Kind
			if decision != "deny" {
				visible++
			}
		}
		if total/limit == page-1 {
			item := messageSummary(m, b.ID)
			if !summary {
				item["decision"] = decision
			}
			items = append(items, item)
		}
		total++
		return true
	})
	result := object{"items": items, "total": total}
	if !summary {
		result["visible"] = visible
	}
	return result, e
}

func messageSummary(m model.Message, mailboxID string) object {
	return object{"id": m.ID, "mailbox_id": mailboxID, "subject": m.Subject, "from": m.From, "received_at": m.ReceivedAt, "parse_error": m.ParseError}
}

func (s *Service) recentMessageSummaries(ctx context.Context, mailboxID string, page, limit int) (object, error) {
	offset := min(int64(page)-1, math.MaxInt64/int64(limit)) * int64(limit)
	args := []any{limit, offset}
	where := ""
	if mailboxID != "" {
		where = " WHERE mailbox_id=?3"
		args = append(args, mailboxID)
	}
	// Keep the total and page in the same snapshot. The chronological index
	// bounds how many message records the page needs to read.
	rows, e := s.db.QueryContext(ctx, `WITH tally AS (
		SELECT count(*) AS total FROM messages`+where+`
	), message_page AS (
		SELECT id,mailbox_id,received_at,data->>'subject' AS subject,
			data->>'from' AS sender,data->>'parse_error' AS parse_error
		FROM messages`+where+` ORDER BY received_at DESC,id DESC LIMIT ?1 OFFSET ?2
	)
	SELECT total,id,coalesce(mailbox_id,''),coalesce(received_at,0),
		coalesce(subject,''),coalesce(sender,''),coalesce(parse_error,0)
	FROM tally LEFT JOIN message_page ON true ORDER BY received_at DESC,id DESC`, args...)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	items := []object{}
	var total int
	for rows.Next() {
		var id sql.NullString
		var m model.Message
		if e = rows.Scan(&total, &id, &m.MailboxID, &m.ReceivedAt, &m.Subject, &m.From, &m.ParseError); e != nil {
			return nil, e
		}
		if id.Valid {
			m.ID = id.String
			items = append(items, messageSummary(m, m.MailboxID))
		}
	}
	return object{"items": items, "total": total}, rows.Err()
}
