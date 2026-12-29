// Package model defines storage records shared by providers and the access layer.
package model

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
)

type Mailbox struct {
	ID          string `json:"id"`
	Address     string `json:"address"`
	Provider    string `json:"provider"`
	Host        string `json:"host"`
	Username    string `json:"username"`
	StartDate   string `json:"start_date"`
	Scope       string `json:"scope"`
	Status      string `json:"status"`
	LastError   string `json:"last_error"`
	Identity    string `json:"-"`
	Port        int    `json:"port"`
	Interval    int    `json:"interval"`
	Cooldown    int    `json:"cooldown"`
	StartUTC    int64  `json:"start_utc"`
	LastSuccess int64  `json:"last_success"`
	Version     int64  `json:"version"`
	Complete    bool   `json:"complete"`
}
type Message struct {
	ID          string       `json:"id"`
	MailboxID   string       `json:"mailbox_id"`
	RemoteID    string       `json:"remote_id"`
	Subject     string       `json:"subject"`
	From        string       `json:"from"`
	Text        string       `json:"text"`
	HTML        string       `json:"html"`
	Raw         string       `json:"raw"`
	To          []string     `json:"to"`
	CC          []string     `json:"cc"`
	Folders     []string     `json:"folders"`
	Labels      []string     `json:"labels"`
	ReceivedAt  int64        `json:"received_at"`
	SentAt      int64        `json:"sent_at"`
	Attachments []Attachment `json:"attachments"`
	ParseError  bool         `json:"parse_error"`

	GmailLabelIDs []string `json:"-"`
}

var (
	ErrAttachmentUnavailable = errors.New("attachment unavailable")
	ErrAttachmentTemporary   = errors.New("attachment temporarily unavailable")
	ErrAttachmentOffset      = errors.New("attachment offset exceeds size")
)

type Attachment struct {
	ID        string `json:"id"`
	RemoteID  string `json:"remote_id"`
	Name      string `json:"name"`
	Type      string `json:"type"`
	Size      int64  `json:"size"`
	Reference bool   `json:"reference"`
}

func ID() string { b := make([]byte, 18); rand.Read(b); return base64.RawURLEncoding.EncodeToString(b) }

type Vault struct{ aead cipher.AEAD }

func NewVault(key string) (Vault, error) {
	k, e := base64.StdEncoding.DecodeString(key)
	if e != nil || len(k) != 32 {
		return Vault{}, errors.New("MASTER_KEY must be a base64 encoded 32-byte key")
	}
	block, e := aes.NewCipher(k)
	if e != nil {
		return Vault{}, e
	}
	a, e := cipher.NewGCMWithRandomNonce(block)
	return Vault{a}, e
}
func (v Vault) Seal(p []byte) ([]byte, error) { return v.aead.Seal(nil, nil, p, nil), nil }
func (v Vault) Open(p []byte) ([]byte, error) { return v.aead.Open(nil, nil, p, nil) }

const columns = "id,address,provider,host,port,username,start_date,start_utc,scope,status,last_error,last_success,version,complete,identity,interval,cooldown"

func scan(row interface{ Scan(...any) error }, extra ...any) (Mailbox, error) {
	var b Mailbox
	fields := []any{&b.ID, &b.Address, &b.Provider, &b.Host, &b.Port, &b.Username, &b.StartDate, &b.StartUTC, &b.Scope, &b.Status, &b.LastError, &b.LastSuccess, &b.Version, &b.Complete, &b.Identity, &b.Interval, &b.Cooldown}
	e := row.Scan(append(fields, extra...)...)
	return b, e
}
func Lookup(db *sql.DB, id string) (Mailbox, error) {
	return scan(db.QueryRow("SELECT "+columns+" FROM mailboxes WHERE id=?", id))
}
func Mailboxes(db *sql.DB) ([]Mailbox, error) {
	rows, e := db.Query("SELECT " + columns + " FROM mailboxes ORDER BY address,id")
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	out := []Mailbox{}
	for rows.Next() {
		b, e := scan(rows)
		if e != nil {
			return nil, e
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

type MailboxSummary struct {
	Mailbox
	MessageCount int64 `json:"message_count"`
}

func MailboxSummaries(ctx context.Context, db *sql.DB) ([]MailboxSummary, error) {
	rows, e := db.QueryContext(ctx, "SELECT "+columns+", (SELECT count(*) FROM messages WHERE mailbox_id=mailboxes.id) FROM mailboxes ORDER BY address,id")
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	out := []MailboxSummary{}
	for rows.Next() {
		var summary MailboxSummary
		summary.Mailbox, e = scan(rows, &summary.MessageCount)
		if e != nil {
			return nil, e
		}
		out = append(out, summary)
	}
	return out, rows.Err()
}

var ErrStale = errors.New("mailbox changed during sync")

// Publish checks the job generation and writes the complete record atomically.
// Remote IDs are scoped to a single account and never used as public IDs.
func Publish(db *sql.DB, b Mailbox, m Message) error {
	if m.RemoteID == "" {
		return errors.New("missing remote ID")
	}
	tx, e := db.Begin()
	if e != nil {
		return e
	}
	defer tx.Rollback()
	var start int64
	var scope string
	e = tx.QueryRow("SELECT start_utc,scope FROM mailboxes WHERE id=? AND version=? AND status IN ('active','paused','restoring')", b.ID, b.Version).Scan(&start, &scope)
	if e == sql.ErrNoRows {
		return ErrStale
	}
	if e != nil {
		return e
	}
	if !InScope(Mailbox{StartUTC: start, Scope: scope}, m) {
		return nil
	}
	var data string
	e = tx.QueryRow("SELECT data FROM messages WHERE mailbox_id=? AND remote_id=?", b.ID, m.RemoteID).Scan(&data)
	var old Message
	if e == nil {
		if e = json.Unmarshal([]byte(data), &old); e != nil {
			return e
		}
	} else if e != sql.ErrNoRows {
		return e
	}
	m.MailboxID = b.ID
	m.ID = old.ID
	if m.ID == "" {
		m.ID = ID()
	}
	ids := map[string]string{}
	for _, a := range old.Attachments {
		ids[a.RemoteID] = a.ID
	}
	for i, a := range m.Attachments {
		id := ids[a.RemoteID]
		delete(ids, a.RemoteID)
		if id == "" || a.RemoteID == "" {
			id = ID()
		}
		m.Attachments[i].ID = id
	}
	raw, e := json.Marshal(struct {
		Message
		GmailLabelIDs []string `json:"gmail_label_ids,omitempty"`
	}{m, m.GmailLabelIDs})
	if e != nil {
		return e
	}
	if string(raw) == data {
		return nil
	}
	_, e = tx.Exec("INSERT INTO messages(id,mailbox_id,remote_id,received_at,data) VALUES(?,?,?,?,?) ON CONFLICT(id) DO UPDATE SET data=excluded.data,received_at=excluded.received_at", m.ID, b.ID, m.RemoteID, m.ReceivedAt, string(raw))
	if e != nil {
		return e
	}
	return tx.Commit()
}

func InScope(b Mailbox, m Message) bool {
	if b.StartUTC != 0 && m.ReceivedAt < b.StartUTC {
		return false
	}
	if b.Scope == "all" {
		return true
	}
	// User-defined categories can also be named Inbox.
	for _, v := range m.Folders {
		if strings.EqualFold(v, "inbox") {
			return true
		}
	}
	return false
}
