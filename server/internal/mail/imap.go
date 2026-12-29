package mail

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/quotedprintable"
	"net"
	"slices"
	"strconv"
	"strings"
	"time"

	legacy "github.com/emersion/go-imap"
	oldclient "github.com/emersion/go-imap/client"
	"github.com/emersion/go-imap/utf7"
	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
	"github.com/emersion/go-message"
	"github.com/emersion/go-message/charset"
	"github.com/yuudi/mailslot/server/internal/model"
)

type imapProvider struct {
	c                  *imapclient.Client
	box                model.Mailbox
	password, selected string
	stop               func() bool
}

func dial(ctx context.Context, b model.Mailbox) (net.Conn, error) {
	d := tls.Dialer{NetDialer: &net.Dialer{Timeout: 20 * time.Second}, Config: &tls.Config{MinVersion: tls.VersionTLS12}}
	return d.DialContext(ctx, "tcp", net.JoinHostPort(b.Host, strconv.Itoa(b.Port)))
}
func connectIMAP(ctx context.Context, b model.Mailbox, pw string) (MailProvider, error) {
	if b.Provider == "gmail_imap" {
		b.Host = "imap.gmail.com"
		b.Port = 993
		b.Username = b.Address
	}
	if b.Username == "" {
		b.Username = b.Address
	}
	conn, err := dial(ctx, b)
	if err != nil {
		return nil, err
	}
	p := &imapProvider{c: imapclient.New(conn, &imapclient.Options{WordDecoder: &mime.WordDecoder{CharsetReader: charset.Reader}}), box: b, password: pw, stop: context.AfterFunc(ctx, func() { conn.Close() })}
	if err = p.c.Login(b.Username, pw).Wait(); err != nil {
		p.Close()
		return nil, err
	}
	return p, nil
}
func (p *imapProvider) Close() error { p.stop(); return p.c.Close() }
func (p *imapProvider) Test(context.Context) (string, error) {
	return net.JoinHostPort(p.box.Host, strconv.Itoa(p.box.Port)) + "/" + p.box.Username, p.c.Noop().Wait()
}

var errScan = errors.New("incomplete mailbox scan")

func (p *imapProvider) Folders(context.Context) ([]string, error) {
	if p.box.Scope == "inbox" {
		return []string{"INBOX"}, nil
	}
	boxes, err := p.c.List("", "*", nil).Collect()
	if err != nil {
		return nil, err
	}
	var folders []string
loop:
	for _, b := range boxes {
		for _, a := range b.Attrs {
			switch strings.ToLower(string(a)) {
			case "\\all":
				if p.box.Provider == "gmail_imap" {
					return []string{b.Mailbox}, nil
				}
			case "\\noselect", "\\nonexistent", "\\drafts", "\\junk", "\\trash":
				continue loop
			}
		}
		switch strings.ToLower(b.Mailbox) {
		case "drafts", "spam", "junk", "trash", "deleted items", "junk email":
			continue
		}
		folders = append(folders, b.Mailbox)
	}
	if len(folders) == 0 || p.box.Provider == "gmail_imap" {
		return nil, errScan
	}
	return folders, nil
}

type imapRef struct {
	Folder   string
	Validity uint32
	UID      imap.UID
}
type mailPart struct {
	Ref      imapRef
	Path     []int
	Encoding string
}
type candidate struct {
	ref      imapRef
	received int64
	id       string
	labels   []string
	inbox    bool
}

func (p *imapProvider) selectFolder(f string) (uint32, error) {
	d, e := p.c.Select(f, &imap.SelectOptions{ReadOnly: true}).Wait()
	if e != nil {
		return 0, e
	}
	if d.UIDValidity == 0 {
		return 0, errScan
	}
	p.selected = f
	return d.UIDValidity, nil
}

// go-imap/v2 lacks the Gmail FETCH extensions. Use a separate read-only
// connection for those two fields and require the same UIDVALIDITY.
func (p *imapProvider) gmailMetadata(ctx context.Context, f string, v uint32, items []candidate) error {
	if len(items) == 0 {
		return nil
	}
	conn, e := dial(ctx, p.box)
	if e != nil {
		return e
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	conn.SetDeadline(time.Now().Add(10 * time.Minute))
	c, e := oldclient.New(conn)
	if e != nil {
		return e
	}
	if e = c.Login(p.box.Username, p.password); e != nil {
		return e
	}
	box, e := c.Select(f, true)
	if e != nil {
		return e
	}
	if box.UidValidity != v {
		return errScan
	}
	for chunk := range slices.Chunk(items, 500) {
		set := new(legacy.SeqSet)
		byUID := map[uint32]*candidate{}
		for i := range chunk {
			uid := uint32(chunk[i].ref.UID)
			set.AddNum(uid)
			byUID[uid] = &chunk[i]
		}
		ch := make(chan *legacy.Message, len(chunk))
		if e = c.UidFetch(set, []legacy.FetchItem{legacy.FetchUid, "X-GM-MSGID", "X-GM-LABELS"}, ch); e != nil {
			return e
		}
		for m := range ch {
			item := byUID[m.Uid]
			if item == nil {
				continue
			}
			id := fmt.Sprint(m.Items["X-GM-MSGID"])
			if _, e = strconv.ParseUint(id, 10, 64); e != nil {
				return errScan
			}
			item.id = id
			for _, label := range asList(m.Items["X-GM-LABELS"]) {
				if strings.EqualFold(fmt.Sprint(label), "\\Inbox") {
					item.inbox = true
				}
				l, e := utf7.Encoding.NewDecoder().String(strings.TrimPrefix(fmt.Sprint(label), "\\"))
				if e != nil {
					return e
				}
				item.labels = append(item.labels, l)
			}
			delete(byUID, m.Uid)
		}
		if len(byUID) > 0 {
			return errScan
		}
	}
	return nil
}
func asList(v any) []any { list, _ := v.([]any); return list }
func (p *imapProvider) Sync(ctx context.Context, st *scan) (string, error) {
	folders, err := p.Folders(ctx)
	if err != nil {
		return "", err
	}
	return "", p.syncFolders(ctx, st, folders, p.gmailMetadata)
}

func (p *imapProvider) syncFolders(ctx context.Context, st *scan, folders []string, gmailMetadata func(context.Context, string, uint32, []candidate) error) error {
	var queue []candidate
	for _, folder := range folders {
		v, err := p.selectFolder(folder)
		if err != nil {
			return err
		}
		criteria := &imap.SearchCriteria{NotFlag: []imap.Flag{imap.FlagDeleted, imap.FlagDraft}}
		if st.box.StartUTC != 0 {
			criteria.Since = time.Unix(st.box.StartUTC, 0).UTC().Add(-24 * time.Hour)
		}
		found, err := p.c.UIDSearch(criteria, nil).Wait()
		if err != nil {
			return err
		}
		first := len(queue)
		var missing []imap.UID
		for _, u := range found.AllUIDs() {
			key := encode(imapRef{folder, v, u})
			if st.known[key] && p.box.Provider != "gmail_imap" {
				st.seen[key] = true
				continue
			}
			missing = append(missing, u)
		}
		for chunk := range slices.Chunk(missing, 500) {
			list, e := p.c.Fetch(imap.UIDSetNum(chunk...), &imap.FetchOptions{UID: true, InternalDate: true}).Collect()
			if e != nil {
				return e
			}
			if len(list) != len(chunk) {
				return errScan
			}
			for _, item := range list {
				if item.InternalDate.IsZero() {
					return errScan
				}
				if st.box.StartUTC != 0 && item.InternalDate.Unix() < st.box.StartUTC {
					continue
				}
				ref := imapRef{folder, v, item.UID}
				queue = append(queue, candidate{ref: ref, received: item.InternalDate.Unix(), id: encode(ref)})
			}
		}
		if p.box.Provider == "gmail_imap" {
			if err = gmailMetadata(ctx, folder, v, queue[first:]); err != nil {
				return err
			}
		}
	}
	slices.SortStableFunc(queue, func(a, b candidate) int { return int(b.received - a.received) })
	for _, item := range queue {
		if st.known[item.id] && st.load != nil && p.box.Provider == "gmail_imap" {
			old, e := st.load(item.id)
			if e != nil {
				return e
			}
			if !old.ParseError && len(old.Folders) > 0 && old.Folders[0] == item.ref.Folder {
				// Gmail message bodies are immutable, but mailbox UIDs and labels may change.
				old.Folders = item.folders()
				old.Labels = item.labels
				for i, a := range old.Attachments {
					var part mailPart
					if json.Unmarshal([]byte(a.RemoteID), &part) != nil {
						return errScan
					}
					part.Ref = item.ref
					old.Attachments[i].RemoteID = encode(part)
				}
				if e = st.emit(old); e != nil {
					return e
				}
				continue
			}
		}

		if p.selected != item.ref.Folder {
			v, e := p.selectFolder(item.ref.Folder)
			if e != nil {
				return e
			}
			if v != item.ref.Validity {
				return errScan
			}
		}
		m, e := p.read(item)
		if e != nil {
			return e
		}
		if e = st.emit(m); e != nil {
			return e
		}
	}
	return nil
}
func decoder(r io.Reader, enc string) io.Reader {
	switch strings.ToLower(enc) {
	case "base64":
		return base64.NewDecoder(base64.StdEncoding, r)
	case "quoted-printable":
		return quotedprintable.NewReader(r)
	}
	return r
}
func (p *imapProvider) read(item candidate) (model.Message, error) {
	m := model.Message{RemoteID: item.id, ReceivedAt: item.received, Folders: item.folders(), Labels: item.labels}
	set := imap.UIDSetNum(item.ref.UID)
	meta, err := p.c.Fetch(set, &imap.FetchOptions{Envelope: true, BodyStructure: &imap.FetchItemBodyStructure{Extended: true}}).Collect()
	if err != nil {
		return m, err
	}
	if len(meta) != 1 || meta[0].BodyStructure == nil || meta[0].Envelope == nil {
		return m, errScan
	}
	env := meta[0].Envelope
	if !env.Date.IsZero() {
		m.SentAt = env.Date.Unix()
	}
	m.Subject = env.Subject
	if len(env.From) > 0 {
		m.From = env.From[0].Addr()
	} else {
		m.ParseError = true
	}
	for _, addr := range env.To {
		m.To = append(m.To, addr.Addr())
	}
	for _, addr := range env.Cc {
		m.CC = append(m.CC, addr.Addr())
	}
	meta[0].BodyStructure.Walk(func(path []int, part imap.BodyStructure) bool {
		if err != nil {
			return false
		}
		leaf, ok := part.(*imap.BodyStructureSinglePart)
		if !ok {
			return true
		}
		name := leaf.Filename()
		if text, e := (&mime.WordDecoder{CharsetReader: charset.Reader}).DecodeHeader(name); e == nil {
			name = text
		} else {
			m.ParseError = true
		}
		disp := leaf.Disposition()
		if name != "" || disp != nil && strings.EqualFold(disp.Value, "attachment") || leaf.MediaType() != "text/plain" && leaf.MediaType() != "text/html" {
			size := int64(leaf.Size)
			if strings.EqualFold(leaf.Encoding, "base64") {
				size = size * 3 / 4
			}
			m.Attachments = append(m.Attachments, model.Attachment{RemoteID: encode(mailPart{item.ref, path, leaf.Encoding}), Name: name, Type: leaf.MediaType(), Size: size})
			return false
		}
		remaining := remainingBodyBudget(&m)
		if remaining == 0 || int64(leaf.Size) > maxRawBodyBytes {
			m.ParseError = true
			return false
		}
		section := &imap.FetchItemBodySection{Part: path, Peek: true}
		cmd := p.c.Fetch(set, &imap.FetchOptions{BodySection: []*imap.FetchItemBodySection{section}})
		var raw []byte
		var foundBody bool
		var readErr error
		for msg := cmd.Next(); msg != nil; msg = cmd.Next() {
			for data := msg.Next(); data != nil; data = msg.Next() {
				if body, ok := data.(imapclient.FetchItemDataBodySection); ok && body.Literal != nil {
					raw, readErr = io.ReadAll(io.LimitReader(body.Literal, maxRawBodyBytes+1))
					foundBody = true
					break
				}
			}
			if foundBody {
				break
			}
		}
		closeErr := cmd.Close()
		if readErr != nil {
			err = readErr
			return false
		}
		if closeErr != nil {
			err = closeErr
			return false
		}
		if !foundBody {
			err = errScan
			return false
		}
		if int64(len(raw)) > maxRawBodyBytes {
			m.ParseError = true
			return false
		}
		header := message.Header{}
		header.SetContentType(leaf.MediaType(), leaf.Params)
		header.Set("Content-Transfer-Encoding", leaf.Encoding)
		entity, e := message.New(header, bytes.NewReader(raw))
		if e != nil {
			m.ParseError = true
			return false
		}
		decoded, e := io.ReadAll(io.LimitReader(entity.Body, remaining+1))
		if e != nil || int64(len(decoded)) > remaining {
			m.ParseError = true
			return false
		}
		appendBody(&m, leaf.MediaType(), string(decoded))
		return false
	})
	return m, err
}
func (p *imapProvider) Download(ctx context.Context, id, key string, w io.Writer) error {
	var part mailPart
	if json.Unmarshal([]byte(key), &part) != nil {
		return errScan
	}
	v, e := p.selectFolder(part.Ref.Folder)
	if e != nil {
		return e
	}
	if part.Ref.Validity != v {
		return errScan
	}
	cmd := p.c.Fetch(imap.UIDSetNum(part.Ref.UID), &imap.FetchOptions{BodySection: []*imap.FetchItemBodySection{{Part: part.Path, Peek: true}}})
	defer cmd.Close()
	for msg := cmd.Next(); msg != nil; msg = cmd.Next() {
		for data := msg.Next(); data != nil; data = msg.Next() {
			if body, ok := data.(imapclient.FetchItemDataBodySection); ok && body.Literal != nil {
				if _, e = io.Copy(w, decoder(body.Literal, part.Encoding)); e != nil {
					return e
				}
				return cmd.Close()
			}
		}
	}
	if err := cmd.Close(); err != nil {
		return err
	}
	return errScan
}

func (item candidate) folders() []string {
	folders := []string{item.ref.Folder}
	if item.inbox && !strings.EqualFold(item.ref.Folder, "Inbox") {
		folders = append(folders, "Inbox")
	}
	return folders
}
