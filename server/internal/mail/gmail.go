package mail

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"mime"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/emersion/go-message/charset"
	gomail "github.com/emersion/go-message/mail"
	"github.com/yuudi/mailslot/server/internal/model"
)

type gmailMessage struct {
	ID           string
	InternalDate string
	LabelIDs     []string
	Payload      gmailPart
}
type gmailPart struct {
	PartID, MimeType, Filename string
	Headers                    []struct{ Name, Value string }
	Body                       struct {
		Data, AttachmentID string
		Size               int64
	}
	Parts []gmailPart
}

func (part *gmailPart) find(id string) *gmailPart {
	if part.PartID == id {
		return part
	}
	for i := range part.Parts {
		if v := part.Parts[i].find(id); v != nil {
			return v
		}
	}
	return nil
}
func (part *gmailPart) header() gomail.Header {
	var h gomail.Header
	for _, item := range part.Headers {
		h.Add(item.Name, item.Value)
	}
	return h
}
func (p *cloud) parsePart(ctx context.Context, m *model.Message, part *gmailPart) error {
	h := part.header()
	disp, _, _ := mime.ParseMediaType(h.Get("Content-Disposition"))
	kind := strings.ToLower(part.MimeType)
	if part.Filename == "" && disp != "attachment" && strings.HasPrefix(kind, "multipart/") {
		for i := range part.Parts {
			if e := p.parsePart(ctx, m, &part.Parts[i]); e != nil {
				return e
			}
		}
		return nil
	}
	key := part.Body.AttachmentID
	if part.Filename != "" || disp == "attachment" || kind != "text/plain" && kind != "text/html" {
		if key == "" {
			key = "inline:" + part.PartID
		}
		m.Attachments = append(m.Attachments, model.Attachment{RemoteID: key, Name: part.Filename, Type: kind, Size: part.Body.Size})
		return nil
	}
	remaining := remainingBodyBudget(m)
	if remaining == 0 {
		m.ParseError = true
		return nil
	}
	var data []byte
	var e error
	if key != "" {
		if part.Body.Size > remaining {
			m.ParseError = true
			return nil
		}
		var buf bytes.Buffer
		if e = p.Download(ctx, m.RemoteID, key, &bounded{w: &buf, remaining: remaining}); e != nil {
			if errors.Is(e, model.ErrAttachmentUnavailable) {
				m.ParseError = true
				return nil
			}
			return e
		}
		data = buf.Bytes()
	} else {
		trimmed := strings.TrimRight(part.Body.Data, "=")
		if int64(base64.RawURLEncoding.DecodedLen(len(trimmed))) > remaining {
			m.ParseError = true
			return nil
		}
		data, e = base64.RawURLEncoding.DecodeString(trimmed)
	}
	if e != nil || int64(len(data)) > remaining {
		m.ParseError = true
		return nil
	}
	_, params, _ := mime.ParseMediaType(h.Get("Content-Type"))
	if cs := params["charset"]; cs != "" && !strings.EqualFold(cs, "utf-8") {
		r, e := charset.Reader(cs, bytes.NewReader(data))
		if e != nil {
			m.ParseError = true
			return nil
		}
		data, e = io.ReadAll(io.LimitReader(r, remaining+1))
		if e != nil || int64(len(data)) > remaining {
			m.ParseError = true
			return nil
		}
	}
	appendBody(m, kind, string(data))
	return nil
}
func (p *cloud) gmailRead(ctx context.Context, st *scan, id string) error {
	delete(st.seen, id)
	var src gmailMessage
	e := p.get(ctx, gmail+"messages/"+url.PathEscape(id)+"?format=full", &src)
	if errors.Is(e, statusError(404)) {
		return nil
	}
	if e != nil {
		return e
	}
	if src.ID != id {
		return errScan
	}
	for _, label := range src.LabelIDs {
		if label == "SPAM" || label == "TRASH" || label == "DRAFT" {
			return nil
		}
	}
	if st.box.Scope == "inbox" && !slices.Contains(src.LabelIDs, "INBOX") {
		return nil
	}
	received, e := strconv.ParseInt(src.InternalDate, 10, 64)
	if e != nil {
		return e
	}
	h := src.Payload.header()
	m := model.Message{RemoteID: id, ReceivedAt: received / 1000, GmailLabelIDs: src.LabelIDs}
	m.Subject, e = h.Subject()
	m.ParseError = e != nil
	if sent, e := h.Date(); e == nil && !sent.IsZero() {
		m.SentAt = sent.Unix()
	}
	for _, field := range []string{"From", "To", "Cc"} {
		addrs, e := h.AddressList(field)
		if e != nil || field == "From" && len(addrs) != 1 {
			m.ParseError = true
		}
		for _, a := range addrs {
			switch field {
			case "From":
				m.From = a.Address
			case "To":
				m.To = append(m.To, a.Address)
			case "Cc":
				m.CC = append(m.CC, a.Address)
			}
		}
	}
	for _, label := range src.LabelIDs {
		if name := p.names[label]; name != "" {
			m.Labels = append(m.Labels, name)
		}
		if label == "INBOX" || label == "SENT" {
			m.Folders = append(m.Folders, label)
		}
	}
	if e = p.parsePart(ctx, &m, &src.Payload); e != nil {
		return e
	}
	return st.emit(m)
}

type gmailCheckpoint struct {
	HistoryID string            `json:"history_id"`
	Labels    map[string]string `json:"labels"`
}

func (p *cloud) gmailSync(ctx context.Context, st *scan) (string, error) {
	var cp gmailCheckpoint
	if json.Unmarshal([]byte(st.checkpoint), &cp) != nil || cp.Labels == nil {
		cp = gmailCheckpoint{}
	}
	if !maps.Equal(cp.Labels, p.names) {
		cp.Labels = p.names
		if err := st.relabel(cp); err != nil {
			return "", err
		}
	}
	var err error
	if cp.HistoryID != "" {
		cp.HistoryID, err = p.history(ctx, st, cp.HistoryID)
		if errors.Is(err, statusError(404)) {
			clear(st.seen)
			cp.HistoryID, err = p.gmailFullSync(ctx, st)
		}
	} else {
		cp.HistoryID, err = p.gmailFullSync(ctx, st)
	}
	if err != nil {
		return "", err
	}
	return encode(cp), nil
}

// Gmail can rename or delete labels without a message history event. Commit
// the catalog and local names together before publishing mail under new names.
// A failed or resumed scan still starts from the last completed History ID.
func (s *Service) reconcileGmailLabels(ctx context.Context, b model.Mailbox, cp gmailCheckpoint) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO mail_progress
		SELECT id,version,? FROM mailboxes WHERE id=? AND version=? AND status IN ('active','paused','restoring')`, encode(cp), b.ID, b.Version)
	if err != nil {
		return err
	}
	if n, _ := result.RowsAffected(); n == 0 {
		return model.ErrStale
	}
	// The regular message triggers notify access rules and search.
	_, err = tx.ExecContext(ctx, `
		WITH catalog AS MATERIALIZED (SELECT key, value FROM json_each(?)),
		updated AS MATERIALIZED (
			SELECT m.id, COALESCE(NULLIF((
				SELECT json_group_array(catalog.value ORDER BY labels.key)
				FROM json_each(m.data, '$.gmail_label_ids') labels
				JOIN catalog ON catalog.key = labels.value
				WHERE catalog.value != ''
			), '[]'), 'null') AS labels
			FROM messages m
			WHERE m.mailbox_id = ? AND m.data->'$.gmail_label_ids' IS NOT NULL
		)
		UPDATE messages
		SET data = json_set(data, '$.labels', json(updated.labels))
		FROM updated
		WHERE messages.id = updated.id AND messages.data->'$.labels' != updated.labels
	`, encode(cp.Labels), b.ID)
	if err != nil {
		return err
	}
	return tx.Commit()
}

func (p *cloud) gmailFullSync(ctx context.Context, st *scan) (string, error) {
	if p.profile == "" {
		return "", errScan
	}
	// Preserve the original History ID across partial scans so label changes
	// since the first published record are replayed after resumption.
	if st.origin != "" {
		p.profile = st.origin
	}
	q := url.Values{"maxResults": {"500"}, "q": {"-in:drafts"}}
	if st.box.StartUTC != 0 {
		q.Set("q", "-in:drafts after:"+strconv.FormatInt(st.box.StartUTC-1, 10))
	}
	if st.box.Scope == "inbox" {
		q.Set("labelIds", "INBOX")
	}
	for {
		var page struct {
			Messages      []struct{ ID string }
			NextPageToken string
		}
		if e := p.get(ctx, gmail+"messages?"+q.Encode(), &page); e != nil {
			return "", e
		}
		for _, v := range page.Messages {
			if st.resume[v.ID] == "full" {
				st.seen[v.ID] = true
				continue
			}
			if e := p.gmailRead(ctx, st, v.ID); e != nil {
				return "", e
			}
			if st.progress != nil && st.seen[v.ID] {
				if e := st.progress(v.ID, "full", p.profile); e != nil {
					return "", e
				}
			}
		}
		if page.NextPageToken == "" {
			return p.profile, nil
		}
		q.Set("pageToken", page.NextPageToken)
	}
}
func (p *cloud) history(ctx context.Context, st *scan, checkpoint string) (string, error) {
	for id := range st.known {
		st.seen[id] = true
	}
	q := url.Values{"startHistoryId": {checkpoint}}
	touched := map[string]bool{}
	read := func(id string) error {
		if id == "" {
			return errScan
		}
		if touched[id] {
			return nil
		}
		touched[id] = true
		return p.gmailRead(ctx, st, id)
	}
	type messageRef struct{ ID string }
	type historyChange struct{ Message messageRef }
	for {
		var page struct {
			History []struct {
				Messages                                                   []messageRef
				MessagesAdded, MessagesDeleted, LabelsAdded, LabelsRemoved []historyChange
			}
			HistoryID, NextPageToken string
		}
		if e := p.get(ctx, gmail+"history?"+q.Encode(), &page); e != nil {
			return "", e
		}
		for _, h := range page.History {
			for _, m := range h.Messages {
				if err := read(m.ID); err != nil {
					return "", err
				}
			}
			for _, changes := range [][]historyChange{h.MessagesAdded, h.MessagesDeleted, h.LabelsAdded, h.LabelsRemoved} {
				for _, change := range changes {
					if err := read(change.Message.ID); err != nil {
						return "", err
					}
				}
			}
		}
		if page.NextPageToken == "" {
			if page.HistoryID == "" {
				return "", errScan
			}
			return page.HistoryID, nil
		}
		q.Set("pageToken", page.NextPageToken)
	}
}
