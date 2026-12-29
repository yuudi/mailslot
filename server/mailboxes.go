package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"net/mail"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	mailsync "github.com/yuudi/mailslot/server/internal/mail"
	"github.com/yuudi/mailslot/server/internal/model"
)

type mailboxAPI struct {
	db     *sql.DB
	vault  model.Vault
	syncer interface {
		Changed(string)
		OpenAttachment(context.Context, model.Message, model.Attachment) (*os.File, int64, error)
		Test(context.Context, model.Mailbox, string) error
		Refresh(context.Context, []string, bool)
	}
	ruleSets interface {
		ForgetMailbox(*sql.Tx, string) error
		ResetOverrides(*sql.Tx, string) error
	}
	dir string
}

func (a mailboxAPI) register(api *http.ServeMux) {
	api.HandleFunc("GET /api/messages/{id}/attachments/{attachment}", a.download)
	api.HandleFunc("GET /api/stats", a.stats)
	api.HandleFunc("GET /api/mailboxes", func(w http.ResponseWriter, r *http.Request) {
		boxes, e := model.MailboxSummaries(r.Context(), a.db)
		reply(w, boxes, e)
	})
	api.HandleFunc("POST /api/test", a.save)
	api.HandleFunc("POST /api/mailboxes", a.save)
	api.HandleFunc("PUT /api/mailboxes/{id}", a.save)
	api.HandleFunc("POST /api/mailboxes/{id}/{action}", a.action)
	api.HandleFunc("DELETE /api/mailboxes/{id}", a.action)
}
func reply(w http.ResponseWriter, data any, e error) {
	if e != nil {
		fail(w, 500, "storage_error")
		return
	}
	respond(w, 200, data)
}
func (a mailboxAPI) stats(w http.ResponseWriter, r *http.Request) {
	var size, count int64
	e := filepath.WalkDir(a.dir, func(path string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			if info, e := d.Info(); e == nil {
				size += info.Size()
			}
		}
		return r.Context().Err()
	})
	if e == nil {
		e = a.db.QueryRow("SELECT count(*) FROM messages").Scan(&count)
	}
	reply(w, map[string]int64{"messages": count, "bytes": size}, e)
}

type draft struct {
	model.Mailbox
	Password string
	Confirm  bool
}

func oauth(b model.Mailbox) bool { return b.Provider == "graph" || b.Provider == "gmail" }
func (d *draft) valid() bool {
	addr, e := mail.ParseAddress(d.Address)
	if e != nil || addr.Address != d.Address || d.Interval < 1 || d.Interval > 31536000 || d.Cooldown < 0 || d.Cooldown > 31536000 || d.Scope != "all" && d.Scope != "inbox" {
		return false
	}
	if d.StartDate == "" {
		d.StartUTC = 0
	} else {
		date, e := time.Parse(time.DateOnly, d.StartDate)
		if e != nil || date.Unix()-d.StartUTC > 14*3600 || d.StartUTC-date.Unix() > 12*3600 {
			return false
		}
	}
	if oauth(d.Mailbox) {
		return d.Password == ""
	}
	if d.Username == "" {
		d.Username = d.Address
	}
	if d.Provider == "gmail_imap" {
		d.Host = "imap.gmail.com"
		d.Port = 993
	}
	return (d.Provider == "imap" || d.Provider == "gmail_imap") && d.Port > 0 && d.Port <= 65535 && d.Host != "" && !strings.ContainsAny(d.Host, "/ \t\r\n")
}
func (a mailboxAPI) save(w http.ResponseWriter, r *http.Request) {
	d := draft{Mailbox: model.Mailbox{Scope: "all", Interval: 3600, Cooldown: 60, Port: 993}}
	if !decode(r, &d) || !d.valid() {
		fail(w, 400, "invalid_mailbox")
		return
	}
	if r.URL.Path == "/api/test" {
		ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
		defer cancel()
		if a.syncer.Test(ctx, d.Mailbox, d.Password) != nil {
			fail(w, 400, "connection_failed")
			return
		}
		respond(w, 200, struct{}{})
		return
	}
	var secret []byte
	if d.Password != "" {
		var e error
		secret, e = a.vault.Seal([]byte(d.Password))
		if e != nil {
			fail(w, 500, "credential_error")
			return
		}
	}
	id := r.PathValue("id")
	if id == "" {
		id = model.ID()
		status := "active"
		if oauth(d.Mailbox) {
			status = "pending"
		} else if secret == nil {
			fail(w, 400, "password_required")
			return
		}
		_, e := a.db.Exec(`INSERT INTO mailboxes(id,address,provider,host,port,username,start_date,start_utc,scope,status,interval,cooldown,secret)
 VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)`, id, d.Address, d.Provider, d.Host, d.Port, d.Username, d.StartDate, d.StartUTC, d.Scope, status, d.Interval, d.Cooldown, secret)
		if e != nil {
			fail(w, 500, "storage_error")
			return
		}
	} else {
		b, e := model.Lookup(a.db, id)
		if e != nil {
			fail(w, 404, "not_found")
			return
		}
		if b.Status == "archived" || d.Version != 0 && d.Version != b.Version || b.Provider != d.Provider || b.Host != d.Host || b.Port != d.Port || b.Username != d.Username || b.Address != d.Address {
			fail(w, 409, "mailbox_changed")
			return
		}
		if !a.update(w, b, d, secret) {
			return
		}
		a.syncer.Changed(id)
	}
	b, e := model.Lookup(a.db, id)
	reply(w, b, e)
	if e == nil && b.Status == "active" && !b.Complete {
		go a.syncer.Refresh(context.Background(), []string{id}, false)
	}
}

// Count and remove using the same predicate. The write lock also serializes
// this change with publication from a job using the previous generation.
const outside = ` FROM messages WHERE mailbox_id=? AND
 ((?<>0 AND received_at<?) OR (?='inbox' AND
 NOT EXISTS(SELECT 1 FROM json_each(data,'$.folders') WHERE value='inbox' COLLATE NOCASE)))`

func (a mailboxAPI) update(w http.ResponseWriter, b model.Mailbox, d draft, secret []byte) bool {
	tx, e := a.db.Begin()
	if e != nil {
		fail(w, 500, "storage_error")
		return false
	}
	defer tx.Rollback()
	rescan := b.Scope != d.Scope || b.StartUTC != d.StartUTC || secret != nil
	res, e := tx.Exec(`UPDATE mailboxes SET start_date=?,start_utc=?,scope=?,interval=?,cooldown=?,secret=coalesce(?,secret),
 version=version+1,complete=CASE WHEN ? THEN 0 ELSE complete END WHERE id=? AND version=?`, d.StartDate, d.StartUTC, d.Scope, d.Interval, d.Cooldown, secret, rescan, b.ID, b.Version)
	if e != nil {
		fail(w, 500, "storage_error")
		return false
	}
	if n, _ := res.RowsAffected(); n == 0 {
		fail(w, 409, "mailbox_changed")
		return false
	}
	if d.StartUTC != 0 && (b.StartUTC == 0 || d.StartUTC > b.StartUTC) || b.Scope == "all" && d.Scope == "inbox" {
		args := []any{b.ID, d.StartUTC, d.StartUTC, d.Scope}
		if !d.Confirm {
			var n int
			if tx.QueryRow("SELECT count(*)"+outside, args...).Scan(&n) != nil {
				fail(w, 500, "storage_error")
				return false
			}
			respond(w, 409, map[string]int{"count": n})
			return false
		}
		if _, e = tx.Exec("DELETE"+outside, args...); e != nil {
			fail(w, 500, "storage_error")
			return false
		}
	}
	if !rescan {
		if e = mailsync.CarryProgress(tx, b); e != nil {
			fail(w, 500, "storage_error")
			return false
		}
	}
	if tx.Commit() != nil {
		fail(w, 500, "storage_error")
		return false
	}
	return true
}
func (a mailboxAPI) action(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	b, e := model.Lookup(a.db, id)
	if e != nil {
		fail(w, 404, "not_found")
		return
	}
	if r.Method == "DELETE" {
		if r.URL.Query().Get("confirm") != "true" {
			fail(w, 409, "confirmation_required")
			return
		}
		tx, e := a.db.Begin()
		if e != nil {
			fail(w, 500, "storage_error")
			return
		}
		defer tx.Rollback()
		if e = a.ruleSets.ForgetMailbox(tx, id); e == nil {
			_, e = tx.Exec("DELETE FROM mailboxes WHERE id=?", id)
		}
		if e == nil {
			e = tx.Commit()
		}
		if e == nil {
			a.syncer.Changed(id)
		}
		reply(w, struct{}{}, e)
		return
	}
	var status string
	var opts struct {
		Password string
		Reset    bool `json:"reset_overrides"`
	}
	var secret []byte
	switch r.PathValue("action") {
	case "sync":
		if b.Status == "active" || b.Status == "paused" || b.Status == "restoring" {
			a.syncer.Refresh(r.Context(), []string{id}, true)
			respond(w, 200, struct{}{})
			return
		}
	case "pause":
		if b.Status == "active" {
			status = "paused"
		}
	case "resume":
		if b.Status == "paused" {
			status = "active"
		}
	case "archive":
		if b.Status != "archived" {
			status = "archived"
		}
	case "restore":
		if b.Status == "archived" {
			status = "restoring"
			if r.ContentLength != 0 && !decode(r, &opts) {
				fail(w, 400, "invalid_request")
				return
			}
			if !oauth(b) {

				ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
				defer cancel()
				if opts.Password == "" || a.syncer.Test(ctx, b, opts.Password) != nil {
					fail(w, 400, "connection_failed")
					return
				}
				secret, e = a.vault.Seal([]byte(opts.Password))
				if e != nil {
					fail(w, 500, "credential_error")
					return
				}
			}
		}
	}
	if status == "" {
		fail(w, 409, "invalid_transition")
		return
	}
	tx, e := a.db.Begin()
	if e != nil {
		fail(w, 500, "storage_error")
		return
	}
	defer tx.Rollback()
	res, e := tx.Exec(`UPDATE mailboxes SET status=?,version=version+1,
 secret=CASE WHEN ? IN ('archived','restoring') THEN ? ELSE secret END,
 complete=CASE WHEN ?='restoring' THEN 0 ELSE complete END WHERE id=? AND version=?`, status, status, secret, status, id, b.Version)
	if e == nil {
		if n, _ := res.RowsAffected(); n == 0 {
			fail(w, 409, "mailbox_changed")
			return
		}
	}
	if e == nil && (status == "paused" || status == "active") {
		e = mailsync.CarryProgress(tx, b)
	}
	if e == nil && opts.Reset {
		e = a.ruleSets.ResetOverrides(tx, id)
	}
	if e == nil {
		e = tx.Commit()
	}
	if e == nil {
		a.syncer.Changed(id)
	}
	reply(w, struct{}{}, e)
	if e == nil && status == "restoring" && !oauth(b) {
		go a.syncer.Refresh(context.Background(), []string{id}, false)
	}
}

// Only authenticated administrators reach this endpoint. Always force a
// download, even for parts whose MIME type or filename suggests HTML.
func (a mailboxAPI) download(w http.ResponseWriter, r *http.Request) {
	var data []byte
	var msg model.Message
	if a.db.QueryRowContext(r.Context(), "SELECT data FROM messages WHERE id=?", r.PathValue("id")).Scan(&data) == nil && json.Unmarshal(data, &msg) == nil {
		for _, att := range msg.Attachments {
			if att.ID != r.PathValue("attachment") {
				continue
			}
			f, size, e := a.syncer.OpenAttachment(r.Context(), msg, att)
			if e != nil {
				break
			}
			defer f.Close()
			name := filepath.Base(strings.ReplaceAll(att.Name, "\\", "/"))
			w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": name}))
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("Content-Security-Policy", "default-src 'none'; sandbox")
			w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
			if r.Method != http.MethodHead {
				io.CopyN(w, f, size)
			}
			return
		}
	}
	fail(w, 404, "attachment_unavailable")
}
