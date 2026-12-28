package mail

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"time"

	"github.com/yuudi/mailslot/server/internal/model"
)

var errUnavailable = errors.New("attachment unavailable")
var internalID = regexp.MustCompile("^[a-zA-Z0-9_-]+$")

type bounded struct {
	w         io.Writer
	remaining int64
}

func (b *bounded) Write(p []byte) (int, error) {
	if int64(len(p)) > b.remaining {
		return 0, errUnavailable
	}
	n, e := b.w.Write(p)
	b.remaining -= int64(n)
	return n, e
}
func (s *Service) Attachment(ctx context.Context, m model.Message, a model.Attachment) ([]byte, error) {
	if !internalID.MatchString(a.ID) || a.Reference {
		return nil, errUnavailable
	}
	// Keep file reads, publication and eviction mutually exclusive. Cloud transfers
	// run outside this lock; temporary files are never candidates for eviction.
	lock := s.lock("file:" + a.ID)
	lock.Lock()
	defer lock.Unlock()
	cfg, e := s.settings()
	if e != nil || a.Size > cfg.MaxAttachment {
		return nil, errUnavailable
	}
	b, e := model.Lookup(s.db, m.MailboxID)
	if e != nil {
		return nil, e
	}
	valid := func() bool {
		var ok bool
		return s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM messages m JOIN mailboxes b ON b.id=m.mailbox_id,json_each(m.data,'$.attachments') a WHERE m.id=? AND b.id=? AND b.version=? AND m.remote_id=? AND a.value->>'id'=? AND a.value->>'remote_id'=?)`, m.ID, b.ID, b.Version, m.RemoteID, a.ID, a.RemoteID).Scan(&ok) == nil && ok
	}
	if !valid() {
		return nil, errUnavailable
	}
	path := filepath.Join(s.dir, "attachments", a.ID)
	s.cacheMu.Lock()
	var size int64
	e = s.db.QueryRow("SELECT size FROM mail_files WHERE id=? AND message=?", a.ID, m.ID).Scan(&size)
	if e == nil && size <= cfg.MaxAttachment {
		if f, err := os.Open(path); err == nil {
			data, err := io.ReadAll(io.LimitReader(f, cfg.MaxAttachment+1))
			f.Close()
			if err == nil && int64(len(data)) == size {
				s.db.Exec("UPDATE mail_files SET used=? WHERE id=?", time.Now().UnixNano(), a.ID)
				s.cacheMu.Unlock()
				if valid() {
					return data, nil
				}
				return nil, errUnavailable
			}
		}
	}
	s.cacheMu.Unlock()
	if b.Status != "active" && b.Status != "paused" {
		return nil, errUnavailable
	}
	ctx, done := s.downloadContext(ctx, b, a.ID)
	defer done()
	p, e := s.provider(ctx, b)
	if e != nil {
		return nil, e
	}
	defer p.Close()
	f, e := os.CreateTemp(filepath.Join(s.dir, "tmp"), "download-*")
	if e != nil {
		return nil, e
	}
	defer os.Remove(f.Name())
	defer f.Close()
	if e = p.Download(ctx, m.RemoteID, a.RemoteID, &bounded{f, cfg.MaxAttachment}); e != nil {
		return nil, e
	}
	if _, e = f.Seek(0, 0); e != nil {
		return nil, e
	}
	data, e := io.ReadAll(f)
	if e != nil {
		return nil, e
	}
	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()
	cfg, e = s.settings()
	if e != nil || !valid() || int64(len(data)) > cfg.MaxAttachment {
		return nil, errUnavailable
	}
	if int64(len(data)) <= cfg.MaxCache {
		if e = f.Close(); e != nil {
			return nil, e
		}
		if e = os.Rename(f.Name(), path); e != nil {
			return nil, e
		}
		if _, e = s.db.Exec("INSERT OR REPLACE INTO mail_files VALUES(?,?,?,?)", a.ID, m.ID, len(data), time.Now().UnixNano()); e != nil {
			os.Remove(path)
			return nil, e
		}
		s.evict(cfg.MaxCache)
	}
	return data, nil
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
	for _, id := range ids {
		r, e := s.db.Exec("DELETE FROM mail_files WHERE id=? AND id IN (SELECT f.id"+filesJoin+" WHERE b.status!='archived')", id)
		if e == nil {
			if n, _ := r.RowsAffected(); n == 1 {
				os.Remove(filepath.Join(s.dir, "attachments", id))
			}
		}
	}
}
func (s *Service) cleanup(clear bool) {
	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()
	s.db.Exec(`DELETE FROM mail_files WHERE NOT EXISTS (SELECT 1 FROM messages m,json_each(m.data,'$.attachments') a WHERE m.id=mail_files.message AND a.value->>'id'=mail_files.id)`)
	if clear {
		s.evict(-1)
	} else if cfg, e := s.settings(); e == nil {
		s.evict(cfg.MaxCache)
	}
	dir := filepath.Join(s.dir, "attachments")
	files, _ := os.ReadDir(dir)
	for _, f := range files {
		var one int
		if !f.IsDir() && s.db.QueryRow("SELECT 1 FROM mail_files WHERE id=?", f.Name()).Scan(&one) == sql.ErrNoRows {
			os.Remove(filepath.Join(dir, f.Name()))
		}
	}
}
