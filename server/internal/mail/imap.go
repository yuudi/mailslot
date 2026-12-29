package mail

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log"
	"mime"
	"mime/quotedprintable"
	"net"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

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

var (
	errScan           = errors.New("incomplete mailbox scan")
	errGmailLabels    = errors.New("invalid Gmail labels")
	errGmailMessageID = errors.New("invalid Gmail message ID")
	errUIDValidity    = errors.New("IMAP UIDVALIDITY changed")
)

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
func (p *imapProvider) gmailMetadata(ctx context.Context, conn net.Conn, items []candidate, progress *syncProgress) error {
	defer conn.Close()
	if len(items) == 0 {
		return nil
	}
	ref := items[0].ref
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	conn.SetDeadline(time.Now().Add(10 * time.Minute))
	c, e := oldclient.New(conn)
	if e != nil {
		return e
	}
	// The v1 reader logs raw server responses and local socket closure to stderr.
	// Configure its concurrency-safe logger without racing the reader goroutine.
	if logger, ok := c.ErrorLog.(*log.Logger); ok {
		logger.SetOutput(io.Discard)
	}
	c.Timeout = 10 * time.Minute
	defer func() {
		c.Timeout = 5 * time.Second
		_ = c.Logout()
	}()
	progress.step("imap_gmail_login")
	if e = c.Login(p.box.Username, p.password); e != nil {
		return e
	}
	progress.step("imap_gmail_select")
	box, e := c.Select(ref.Folder, true)
	if e != nil {
		return e
	}
	if box.UidValidity != ref.Validity {
		return errUIDValidity
	}
	progress.enter("imap_gmail_metadata", "messages_queued", len(items))
	progress.step("imap_gmail_fetch")
	processed := 0
	for chunk := range slices.Chunk(items, 500) {
		set := new(legacy.SeqSet)
		byUID := map[uint32]*candidate{}
		for i := range chunk {
			uid := uint32(chunk[i].ref.UID)
			set.AddNum(uid)
			byUID[uid] = &chunk[i]
		}
		// Unsolicited flag updates can carry the same UID. Drain FETCH while
		// it runs, even on malformed metadata, so the reader cannot block.
		ch := make(chan *legacy.Message)
		done := make(chan error, 1)
		go func() {
			done <- c.UidFetch(set, []legacy.FetchItem{legacy.FetchUid, "X-GM-MSGID", "X-GM-LABELS"}, ch)
		}()
		var parseErr error
		for m := range ch {
			item := byUID[m.Uid]
			if item == nil || parseErr != nil {
				continue
			}
			if m.Items["X-GM-MSGID"] == nil && m.Items["X-GM-LABELS"] == nil {
				continue
			}
			parseErr = item.setGmailMetadata(m)
			delete(byUID, m.Uid)
		}
		if err := <-done; err != nil {
			return err
		}
		if parseErr != nil {
			return parseErr
		}
		if len(byUID) > 0 {
			return errScan
		}
		processed += len(chunk)
		progress.report("messages_processed", processed)
	}
	return nil
}

func (item *candidate) setGmailMetadata(m *legacy.Message) error {
	id, err := legacy.ParseString(m.Items["X-GM-MSGID"])
	if err != nil {
		return errGmailMessageID
	}
	if _, err := strconv.ParseUint(id, 10, 64); err != nil {
		return errGmailMessageID
	}
	labels, err := legacy.ParseStringList(m.Items["X-GM-LABELS"])
	if err != nil {
		return errGmailLabels
	}
	for i, label := range labels {
		if strings.EqualFold(label, "\\Inbox") {
			item.inbox = true
		}
		raw := strings.TrimPrefix(label, "\\")
		decoded, err := utf7.Encoding.NewDecoder().String(raw)
		if err != nil {
			// Some responses contain plain UTF-8 or a literal ampersand.
			// Preserve the label verbatim instead of dropping it from rules.
			if !utf8.ValidString(raw) || strings.ContainsAny(raw, "\x00\r\n") {
				return errGmailLabels
			}
			decoded = raw
		}
		labels[i] = decoded
	}
	item.id, item.labels = id, labels
	return nil
}

func (p *imapProvider) Sync(ctx context.Context, st *scan) (string, error) {
	st.progressLog.enter("list_folders")
	st.progressLog.step("imap_list")
	folders, err := p.Folders(ctx)
	if err != nil {
		return "", err
	}
	return "", p.syncFolders(ctx, st, folders, dial)
}

func (p *imapProvider) syncFolders(ctx context.Context, st *scan, folders []string, dialMetadata func(context.Context, model.Mailbox) (net.Conn, error)) error {
	progress := st.progressLog
	progress.enter("imap_scan", "folders", len(folders))
	var queue []candidate
	for _, folder := range folders {
		progress.step("imap_select")
		v, err := p.selectFolder(folder)
		if err != nil {
			return err
		}
		criteria := &imap.SearchCriteria{NotFlag: []imap.Flag{imap.FlagDeleted, imap.FlagDraft}}
		if st.box.StartUTC != 0 {
			criteria.Since = time.Unix(st.box.StartUTC, 0).UTC().Add(-24 * time.Hour)
		}
		progress.step("imap_search")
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
		progress.step("imap_fetch_dates")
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
		if p.box.Provider == "gmail_imap" && len(queue) > first {
			progress.step("imap_gmail_connect")
			conn, err := dialMetadata(ctx, p.box)
			if err != nil {
				return err
			}
			if err = p.gmailMetadata(ctx, conn, queue[first:], progress); err != nil {
				return err
			}
		}
	}
	slices.SortStableFunc(queue, func(a, b candidate) int { return int(b.received - a.received) })
	progress.enter("fetch_messages", "messages_queued", len(queue))
	for i, item := range queue {
		progress.report("messages_processed", i)
		if st.known[item.id] && st.load != nil && p.box.Provider == "gmail_imap" {
			progress.step("load_message")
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
				progress.step("publish_message")
				if e = st.emit(old); e != nil {
					return e
				}
				continue
			}
		}

		if p.selected != item.ref.Folder {
			progress.step("imap_select")
			v, e := p.selectFolder(item.ref.Folder)
			if e != nil {
				return e
			}
			if v != item.ref.Validity {
				return errUIDValidity
			}
		}
		m, e := p.read(item, progress)
		if e != nil {
			return e
		}
		progress.step("publish_message")
		if e = st.emit(m); e != nil {
			return e
		}
	}
	progress.step("")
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
func (p *imapProvider) read(item candidate, progress *syncProgress) (model.Message, error) {
	progress.step("imap_fetch_structure")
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
		progress.step("imap_fetch_body")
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
