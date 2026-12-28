package mail

import (
	"context"
	"encoding/base64"
	"errors"
	"io"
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
	var data []byte
	var e error
	if key != "" {
		var buf strings.Builder
		if e = p.Download(ctx, m.RemoteID, key, &buf); e != nil {
			return e
		}
		data = []byte(buf.String())
	} else {
		data, e = base64.RawURLEncoding.DecodeString(strings.TrimRight(part.Body.Data, "="))
	}
	if e != nil {
		m.ParseError = true
		return nil
	}
	_, params, _ := mime.ParseMediaType(h.Get("Content-Type"))
	if cs := params["charset"]; cs != "" && !strings.EqualFold(cs, "utf-8") {
		r, e := charset.Reader(cs, strings.NewReader(string(data)))
		if e != nil {
			m.ParseError = true
			return nil
		}
		data, e = io.ReadAll(r)
		if e != nil {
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
	m := model.Message{RemoteID: id, ReceivedAt: received / 1000}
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
		name := p.names[label]
		if name == "" {
			name = label
		}
		m.Labels = append(m.Labels, name)
		if label == "INBOX" || label == "SENT" {
			m.Folders = append(m.Folders, label)
		}
	}
	if e = p.parsePart(ctx, &m, &src.Payload); e != nil {
		return e
	}
	return st.emit(m)
}
func (p *cloud) gmailSync(ctx context.Context, st *scan) (string, error) {
	if st.checkpoint != "" {
		cp, e := p.history(ctx, st)
		if !errors.Is(e, statusError(404)) {
			return cp, e
		}
		clear(st.seen)
	}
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
func (p *cloud) history(ctx context.Context, st *scan) (string, error) {
	for id := range st.known {
		st.seen[id] = true
	}
	q := url.Values{"startHistoryId": {st.checkpoint}}
	touched := map[string]bool{}
	for {
		var page struct {
			History                  []struct{ Messages []struct{ ID string } }
			HistoryID, NextPageToken string
		}
		if e := p.get(ctx, gmail+"history?"+q.Encode(), &page); e != nil {
			return "", e
		}
		for _, h := range page.History {
			for _, m := range h.Messages {
				if !touched[m.ID] {
					if e := p.gmailRead(ctx, st, m.ID); e != nil {
						return "", e
					}
					touched[m.ID] = true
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
