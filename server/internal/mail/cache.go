package mail

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/yuudi/mailslot/server/internal/model"
	"golang.org/x/oauth2"
)

var internalID = regexp.MustCompile("^[a-zA-Z0-9_-]+$")

type bounded struct {
	w         io.Writer
	remaining int64
}

func (b *bounded) Write(p []byte) (int, error) {
	if int64(len(p)) > b.remaining {
		return 0, model.ErrAttachmentUnavailable
	}
	n, e := b.w.Write(p)
	b.remaining -= int64(n)
	return n, e
}

// AttachmentRange reads up to limit bytes and reports the actual decoded file size.
func (s *Service) AttachmentRange(ctx context.Context, m model.Message, a model.Attachment, offset, limit int) ([]byte, int64, error) {
	if offset < 0 || limit < 0 {
		return nil, 0, model.ErrAttachmentOffset
	}
	f, size, err := s.OpenAttachment(ctx, m, a)
	if err != nil {
		return nil, 0, err
	}
	defer f.Close()
	start := int64(offset)
	if start > size {
		return nil, size, model.ErrAttachmentOffset
	}
	length := min(size-start, int64(limit))
	data := make([]byte, length)
	_, err = io.ReadFull(io.NewSectionReader(f, start, length), data)
	return data, size, err
}

// AttachmentStatus checks whether the attachment is cached or locally eligible for a download.
func (s *Service) AttachmentStatus(ctx context.Context, m model.Message, a model.Attachment) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	cfg, b, err := s.attachmentMailbox(m, a)
	if err != nil {
		return err
	}
	s.cacheMu.Lock()
	size, cached := s.cachedAttachmentSize(m, a, cfg.MaxAttachment)
	if cached {
		info, err := os.Lstat(s.attachmentPath(a))
		cached = err == nil && info.Mode().IsRegular() && info.Size() == size
	}
	s.cacheMu.Unlock()
	if !s.validAttachment(b, m, a) {
		return model.ErrAttachmentUnavailable
	}
	if cached {
		return nil
	}
	_, err = s.attachmentSecret(b)
	return err
}

func (s *Service) attachmentPath(a model.Attachment) string {
	return filepath.Join(s.dir, "attachments", a.ID)
}

func (s *Service) attachmentMailbox(m model.Message, a model.Attachment) (settings, model.Mailbox, error) {
	if !internalID.MatchString(a.ID) || a.Reference {
		return settings{}, model.Mailbox{}, model.ErrAttachmentUnavailable
	}
	cfg, err := s.settings()
	if err != nil || a.Size > cfg.MaxAttachment {
		return settings{}, model.Mailbox{}, model.ErrAttachmentUnavailable
	}
	b, err := model.Lookup(s.db, m.MailboxID)
	if errors.Is(err, sql.ErrNoRows) {
		err = model.ErrAttachmentUnavailable
	}
	return cfg, b, err
}

func (s *Service) validAttachment(b model.Mailbox, m model.Message, a model.Attachment) bool {
	var ok bool
	return s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM messages m JOIN mailboxes b ON b.id=m.mailbox_id,json_each(m.data,'$.attachments') a WHERE m.id=? AND b.id=? AND b.version=? AND m.remote_id=? AND a.value->>'id'=? AND a.value->>'remote_id'=?)`, m.ID, b.ID, b.Version, m.RemoteID, a.ID, a.RemoteID).Scan(&ok) == nil && ok
}

func (s *Service) cachedAttachmentSize(m model.Message, a model.Attachment, maxSize int64) (int64, bool) {
	var size int64
	err := s.db.QueryRow("SELECT size FROM mail_files WHERE id=? AND message=?", a.ID, m.ID).Scan(&size)
	return size, err == nil && size >= 0 && size <= maxSize
}

func (s *Service) openCachedAttachment(m model.Message, a model.Attachment, maxSize int64) (*os.File, int64) {
	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()
	size, ok := s.cachedAttachmentSize(m, a, maxSize)
	if !ok {
		return nil, 0
	}
	path := s.attachmentPath(a)
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() != size {
		return nil, 0
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, 0
	}
	s.db.Exec("UPDATE mail_files SET used=? WHERE id=?", time.Now().UnixNano(), a.ID)
	return f, size
}

func (s *Service) attachmentSecret(b model.Mailbox) ([]byte, error) {
	if b.Status != "active" && b.Status != "paused" {
		return nil, model.ErrAttachmentUnavailable
	}
	secret, err := s.providerSecret(b)
	if err != nil || len(secret) == 0 {
		return nil, model.ErrAttachmentUnavailable
	}
	switch b.Provider {
	case "imap", "gmail_imap":
		return secret, nil
	case "gmail", "graph":
		var token storedOAuthToken
		if err := json.Unmarshal(secret, &token); err != nil || !token.Valid() && token.RefreshToken == "" {
			return nil, model.ErrAttachmentUnavailable
		}
		if _, _, err := s.oauthConfig(b.Provider); err != nil {
			return nil, model.ErrAttachmentUnavailable
		}
		return secret, nil
	default:
		return nil, model.ErrAttachmentUnavailable
	}
}

func attachmentProviderError(err error) error {
	var status statusError
	var oauth *oauth2.RetrieveError
	var imapErr *imap.Error
	switch {
	case errors.Is(err, model.ErrAttachmentUnavailable), errors.Is(err, errPending), errors.Is(err, errScan), errors.Is(err, sql.ErrNoRows), errors.Is(err, model.ErrStale):
		return model.ErrAttachmentUnavailable
	case errors.As(err, &imapErr):
		switch imapErr.Code {
		case imap.ResponseCodeAuthenticationFailed, imap.ResponseCodeAuthorizationFailed, imap.ResponseCodeExpired, imap.ResponseCodeNonExistent, imap.ResponseCodeNoPerm:
			return model.ErrAttachmentUnavailable
		}
	case errors.As(err, &status):
	case errors.As(err, &oauth) && oauth.Response != nil:
		status = statusError(oauth.Response.StatusCode)
	}
	if status >= 400 && status < 500 && status != http.StatusRequestTimeout && status != http.StatusTooEarly && status != http.StatusTooManyRequests {
		return model.ErrAttachmentUnavailable
	}
	return model.ErrAttachmentTemporary
}

// OpenAttachment returns a verified file at offset zero and its decoded size.
// The caller owns the file. On supported systems the open descriptor remains
// readable after an eviction unlinks the cached file.
func (s *Service) OpenAttachment(ctx context.Context, m model.Message, a model.Attachment) (*os.File, int64, error) {
	if !internalID.MatchString(a.ID) {
		return nil, 0, model.ErrAttachmentUnavailable
	}
	// Serialize cache lookup and downloads for this attachment.
	unlock := s.lock("file:" + a.ID)
	defer unlock()
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	cfg, b, err := s.attachmentMailbox(m, a)
	if err != nil {
		return nil, 0, err
	}
	if !s.validAttachment(b, m, a) {
		return nil, 0, model.ErrAttachmentUnavailable
	}
	if f, size := s.openCachedAttachment(m, a, cfg.MaxAttachment); f != nil {
		if !s.validAttachment(b, m, a) {
			f.Close()
			return nil, 0, model.ErrAttachmentUnavailable
		}
		return f, size, nil
	}

	secret, err := s.attachmentSecret(b)
	if err != nil {
		return nil, 0, err
	}
	ctx, done := s.downloadContext(ctx, b, a.ID)
	defer done()
	p, err := s.auth.Connect(ctx, b, secret)
	if err != nil {
		if !s.validAttachment(b, m, a) {
			return nil, 0, model.ErrAttachmentUnavailable
		}
		return nil, 0, attachmentProviderError(err)
	}
	defer p.Close()
	f, err := os.CreateTemp(filepath.Join(s.dir, "tmp"), "download-*")
	if err != nil {
		return nil, 0, err
	}
	opened := false
	defer func() {
		if !opened {
			f.Close()
			os.Remove(f.Name())
		}
	}()
	writer := &bounded{w: f, remaining: cfg.MaxAttachment}
	if err = p.Download(ctx, m.RemoteID, a.RemoteID, writer); err != nil {
		if !s.validAttachment(b, m, a) {
			return nil, 0, model.ErrAttachmentUnavailable
		}
		return nil, 0, attachmentProviderError(err)
	}
	size := cfg.MaxAttachment - writer.remaining
	if _, err = f.Seek(0, io.SeekStart); err != nil {
		return nil, 0, err
	}

	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()
	cfg, err = s.settings()
	if err != nil || !s.validAttachment(b, m, a) || a.Size > cfg.MaxAttachment || size > cfg.MaxAttachment {
		return nil, 0, model.ErrAttachmentUnavailable
	}
	if err = s.cacheAttachment(m, a, f, size, cfg.MaxCache); err != nil {
		return nil, 0, err
	}
	opened = true
	return f, size, nil
}

// cacheAttachment publishes the file or unlinks the temporary path while its
// descriptor is still open. The caller holds cacheMu.
func (s *Service) cacheAttachment(m model.Message, a model.Attachment, f *os.File, size, maxCache int64) error {
	if maxCache == 0 || size > maxCache {
		return os.Remove(f.Name())
	}
	path := s.attachmentPath(a)
	if err := os.Rename(f.Name(), path); err != nil {
		return err
	}
	if _, err := s.db.Exec("INSERT OR REPLACE INTO mail_files VALUES(?,?,?,?)", a.ID, m.ID, size, time.Now().UnixNano()); err != nil {
		os.Remove(path)
		return err
	}
	s.evict(maxCache)
	return nil
}

const filesJoin = " FROM mail_files f JOIN messages m ON m.id=f.message JOIN mailboxes b ON b.id=m.mailbox_id"

func (s *Service) evict(limit int64) {
	rows, e := s.db.Query("SELECT f.id,f.size" + filesJoin + " WHERE b.status!='archived' ORDER BY f.used DESC")
	if e != nil {
		return
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		var size int64
		if rows.Scan(&id, &size) != nil {
			return
		}
		limit -= size
		if limit < 0 {
			ids = append(ids, id)
		}
	}
	if rows.Err() != nil {
		return
	}
	rows.Close()
	if len(ids) == 0 {
		return
	}
	deleted, e := s.db.Query("DELETE FROM mail_files WHERE id IN (SELECT value FROM json_each(?)) AND id IN (SELECT f.id"+filesJoin+" WHERE b.status!='archived') RETURNING id", encode(ids))
	if e != nil {
		return
	}
	var removed []string
	for deleted.Next() {
		var id string
		if deleted.Scan(&id) == nil {
			removed = append(removed, id)
		}
	}
	deleted.Close()
	for _, id := range removed {
		os.Remove(filepath.Join(s.dir, "attachments", id))
	}
}
func (s *Service) cleanup(clear bool) {
	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()
	s.db.Exec(`DELETE FROM mail_files WHERE NOT EXISTS (SELECT 1 FROM messages m,json_each(m.data,'$.attachments') a WHERE m.id=mail_files.message AND a.value->>'id'=mail_files.id)`)
	if clear {
		s.evict(-1)
	} else if cfg, err := s.settings(); err == nil {
		if cfg.MaxCache == 0 {
			s.evict(-1)
		} else {
			s.evict(cfg.MaxCache)
		}
	}
	rows, e := s.db.Query("SELECT id FROM mail_files")
	if e != nil {
		return
	}
	tracked := make(map[string]struct{})
	for rows.Next() {
		var id string
		if rows.Scan(&id) != nil {
			rows.Close()
			return
		}
		tracked[id] = struct{}{}
	}
	if rows.Err() != nil {
		rows.Close()
		return
	}
	rows.Close()
	dir := filepath.Join(s.dir, "attachments")
	files, _ := os.ReadDir(dir)
	for _, f := range files {
		if !f.IsDir() {
			if _, ok := tracked[f.Name()]; !ok {
				os.Remove(filepath.Join(dir, f.Name()))
			}
		}
	}
}
