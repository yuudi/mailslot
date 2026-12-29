// Package mail synchronizes read-only remote mailboxes into the local mirror.
package mail

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/yuudi/mailslot/server/internal/model"
)

// A checkpoint becomes durable only after every emitted message and all
// confirmed removals have been committed. A failed scan never implies deletion.
type MailProvider interface {
	Test(context.Context) (string, error)
	Folders(context.Context) ([]string, error)
	Sync(context.Context, *scan) (string, error)
	Download(context.Context, string, string, io.Writer) error
	Close() error
}
type AuthProvider interface {
	Connect(context.Context, model.Mailbox, []byte) (MailProvider, error)
}

// Deliberately separate future capabilities from the read-only interface.
type MailWriter interface {
	MarkRead(context.Context, string, bool) error
	Move(context.Context, string, string) error
	Delete(context.Context, string) error
}
type MailSender interface {
	Send(context.Context, io.Reader) error
}
type FolderManager interface {
	CreateFolder(context.Context, string) error
	DeleteFolder(context.Context, string) error
}
type AttachmentWriter interface {
	DeleteAttachment(context.Context, string, string) error
}

type Service struct {
	db         *sql.DB
	vault      model.Vault
	dir, base  string
	mu         sync.Mutex
	jobs       map[string]*job
	downloads  map[string]map[string]transfer
	auth       AuthProvider
	client     *http.Client
	cacheMu    sync.Mutex
	settingsMu sync.Mutex
	oauthMu    sync.Mutex
	pending    map[string]authorization
	devices    map[string]deviceAttempt
	locksMu    sync.Mutex
	locks      map[string]*lockEntry
}
type lockEntry struct {
	mu   sync.Mutex
	refs int
}
type job struct {
	done     chan struct{}
	next     time.Time
	failures int
	version  int64
	cancel   context.CancelFunc
}

func New(db *sql.DB, v model.Vault, dir, baseURL string) (*Service, error) {
	_, err := db.Exec(`
 CREATE TABLE IF NOT EXISTS mail_progress(mailbox TEXT PRIMARY KEY REFERENCES mailboxes(id) ON DELETE CASCADE,version INTEGER,checkpoint TEXT);
 CREATE TABLE IF NOT EXISTS mail_resume(
 message TEXT PRIMARY KEY REFERENCES messages(id) ON DELETE CASCADE,
 mailbox TEXT NOT NULL REFERENCES mailboxes(id) ON DELETE CASCADE,
 version INTEGER NOT NULL,revision TEXT NOT NULL,origin TEXT NOT NULL);
 CREATE INDEX IF NOT EXISTS mail_resume_box ON mail_resume(mailbox,version);
 CREATE TABLE IF NOT EXISTS mail_settings(id INTEGER PRIMARY KEY, data BLOB);
 CREATE TABLE IF NOT EXISTS mail_files(id TEXT PRIMARY KEY,message TEXT REFERENCES messages(id) ON DELETE CASCADE,size INTEGER,used INTEGER);
 CREATE INDEX IF NOT EXISTS mail_files_message ON mail_files(message);
 `)
	if err != nil {
		return nil, err
	}
	s := &Service{db: db, vault: v, dir: dir, base: baseURL, jobs: make(map[string]*job), downloads: make(map[string]map[string]transfer), pending: make(map[string]authorization), devices: make(map[string]deviceAttempt), locks: make(map[string]*lockEntry), client: &http.Client{Timeout: 2 * time.Minute, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
	s.auth = connector{s}
	return s, nil
}
func (s *Service) Run(ctx context.Context) {
	tick := time.NewTicker(15 * time.Second)
	defer tick.Stop()
	sweep := time.NewTicker(time.Hour)
	defer sweep.Stop()
	s.cleanup(false)
	for {
		boxes, err := model.Mailboxes(s.db)
		if err == nil {
			for _, b := range boxes {
				s.schedule(b.ID, false, true)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-sweep.C:
			s.cleanup(false)
		case <-tick.C:
		}
	}
}
func (s *Service) Refresh(ctx context.Context, ids []string, manual bool) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var waits []chan struct{}
	for _, id := range ids {
		if ctx.Err() != nil {
			return
		}
		if done := s.schedule(id, manual, false); done != nil {
			waits = append(waits, done)
		}
	}
	for _, done := range waits {
		select {
		case <-ctx.Done():
			return
		case <-done:
		}
	}
}
func (s *Service) schedule(id string, manual, periodic bool) chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, err := model.Lookup(s.db, id)
	if err != nil || !(b.Status == "active" || b.Status == "restoring" || manual && b.Status == "paused") {
		return nil
	}
	j := s.jobs[id]
	if j == nil || j.version != b.Version {
		if j != nil && j.cancel != nil {
			j.cancel()
		}
		j = &job{version: b.Version}
		s.jobs[id] = j
	}
	if j.done != nil {
		return j.done
	}
	interval := b.Cooldown
	if periodic {
		interval = b.Interval
	}
	if !manual && (time.Now().Before(j.next) || b.Complete && time.Now().Unix()-b.LastSuccess < int64(interval)) {
		return nil
	}
	done := make(chan struct{})
	j.done = done
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Hour)
	j.cancel = cancel
	go func() {
		defer cancel()
		err := s.syncBox(ctx, b)
		s.mu.Lock()
		defer s.mu.Unlock()
		if err != nil {
			j.failures = min(j.failures+1, 8)
			j.next = time.Now().Add(time.Duration(1<<j.failures) * time.Second)
			if errors.Is(err, statusError(429)) {
				j.next = maxTime(j.next, time.Now().Add(time.Minute))
			}
			if !errors.Is(err, errPending) {
				s.saveError(b, "sync_failed")
			} else if errors.Is(err, oauthAccountDiffers) {
				s.saveError(b, "reauthorize")
			}
		} else {
			j.failures = 0
			j.next = time.Time{}
		}
		close(done)
		j.done = nil
	}()
	return done
}
func maxTime(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

var errPending = errors.New("authorization required")

func (s *Service) recordError(b model.Mailbox, msg string) {
	slog.Warn("mailbox operation failed", "mailbox_id", b.ID, "status", msg)
	s.saveError(b, msg)
}

func (s *Service) saveError(b model.Mailbox, msg string) {
	if _, err := s.db.Exec("UPDATE mailboxes SET last_error=? WHERE id=? AND version=?", msg, b.ID, b.Version); err != nil {
		slog.Warn("could not save mailbox error", "mailbox_id", b.ID, "status", msg)
	}
}
func (s *Service) providerSecret(b model.Mailbox) ([]byte, error) {
	var enc []byte
	if err := s.db.QueryRow("SELECT secret FROM mailboxes WHERE id=? AND version=? AND status!='archived'", b.ID, b.Version).Scan(&enc); err != nil {
		return nil, err
	}
	if len(enc) == 0 {
		return nil, errPending
	}
	return s.vault.Open(enc)
}
func (s *Service) provider(ctx context.Context, b model.Mailbox) (MailProvider, error) {
	secret, err := s.providerSecret(b)
	if err != nil {
		return nil, err
	}
	return s.auth.Connect(ctx, b, secret)
}
func (s *Service) Test(ctx context.Context, b model.Mailbox, password string) error {
	var p MailProvider
	var err error
	if password != "" && (b.Provider == "imap" || b.Provider == "gmail_imap") {
		p, err = s.auth.Connect(ctx, b, []byte(password))
	} else {
		b, err = model.Lookup(s.db, b.ID)
		if err == nil {
			p, err = s.provider(ctx, b)
		}
	}
	if err != nil {
		return err
	}
	defer p.Close()
	identity, err := p.Test(ctx)
	if err == nil && b.Identity != "" && b.Identity != identity {
		return errPending
	}
	return err
}

type scan struct {
	progressLog *syncProgress
	resume      map[string]string
	origin      string
	progress    func(id, revision, origin string) error
	box         model.Mailbox
	checkpoint  string
	known, seen map[string]bool
	publish     func(model.Message) error
	load        func(string) (model.Message, error)
	relabel     func(gmailCheckpoint) error
}

func (st *scan) emit(m model.Message) error {
	if !model.InScope(st.box, m) {
		delete(st.seen, m.RemoteID)
		return nil
	}
	st.seen[m.RemoteID] = true
	m.MailboxID = st.box.ID
	normalize(&m)
	return st.publish(m)
}
func (s *Service) syncBox(ctx context.Context, b model.Mailbox) (err error) {
	progress := &syncProgress{
		logger:  slog.With("mailbox_id", b.ID, "provider", b.Provider, "initial", !b.Complete),
		initial: !b.Complete, started: time.Now(),
	}
	defer func() { progress.finish(err) }()
	progress.enter("connect")
	p, err := s.provider(ctx, b)
	if err != nil {
		return err
	}
	defer p.Close()
	progress.enter("verify_account")
	identity, err := p.Test(ctx)
	if err != nil {
		return err
	}
	if identity == "" || b.Identity != "" && identity != b.Identity {
		return errors.Join(errPending, oauthAccountDiffers)
	}
	progress.stage = "load_local_state"
	st := &scan{progressLog: progress, box: b, known: map[string]bool{}, seen: map[string]bool{}, publish: func(m model.Message) error { return model.Publish(s.db, b, m) }}
	st.load = func(id string) (model.Message, error) {
		var m model.Message
		var raw []byte
		e := s.db.QueryRow("SELECT data FROM messages WHERE mailbox_id=? AND remote_id=?", b.ID, id).Scan(&raw)
		if e != nil {
			return m, e
		}
		return m, json.Unmarshal(raw, &m)
	}
	st.relabel = func(cp gmailCheckpoint) error {
		return s.reconcileGmailLabels(ctx, b, cp)
	}
	err = s.db.QueryRow("SELECT checkpoint FROM mail_progress WHERE mailbox=? AND version=?", b.ID, b.Version).Scan(&st.checkpoint)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	rows, err := s.db.Query("SELECT remote_id FROM messages WHERE mailbox_id=?", b.ID)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var key string
		if err = rows.Scan(&key); err != nil {
			return err
		}
		st.known[key] = true
	}
	if err = rows.Err(); err != nil {
		return err
	}
	if b.Provider == "gmail" || b.Provider == "graph" {
		if err = st.loadProgress(s.db); err != nil {
			return err
		}
	}
	progress.stage = "scan"
	checkpoint, err := p.Sync(ctx, st)
	if err != nil {
		return err
	}
	progress.stage = "commit"
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	r, err := tx.Exec("UPDATE mailboxes SET identity=?,complete=1,last_success=?,last_error='',status=CASE WHEN status='restoring' THEN 'active' ELSE status END WHERE id=? AND version=? AND status!='archived'", identity, time.Now().Unix(), b.ID, b.Version)
	if err != nil {
		return err
	}
	if n, _ := r.RowsAffected(); n == 0 {
		return sql.ErrNoRows
	}
	removed := false
	for key := range st.known {
		if !st.seen[key] {
			removed = true
			if _, err = tx.Exec("DELETE FROM messages WHERE mailbox_id=? AND remote_id=?", b.ID, key); err != nil {
				return err
			}
		}
	}
	if _, err = tx.Exec("INSERT OR REPLACE INTO mail_progress VALUES(?,?,?)", b.ID, b.Version, checkpoint); err != nil {
		return err
	}
	if _, err = tx.Exec("DELETE FROM mail_resume WHERE mailbox=?", b.ID); err != nil {
		return err
	}
	err = tx.Commit()
	if err == nil && removed {
		s.cleanup(false)
	}
	return err
}
func encode(v any) string { data, _ := json.Marshal(v); return string(data) }

type transfer struct {
	version int64
	cancel  context.CancelFunc
}

// Changed cancels operations for the previous generation only. Publication
// checks the database too, so delayed or missed notifications are safe.
func (s *Service) Changed(id string) {
	s.mu.Lock()
	b, e := model.Lookup(s.db, id)
	if e == nil || errors.Is(e, sql.ErrNoRows) {
		if j := s.jobs[id]; j != nil && j.version != b.Version {
			if j.cancel != nil {
				j.cancel()
			}
			delete(s.jobs, id)
		}
		for _, t := range s.downloads[id] {
			if t.version != b.Version {
				t.cancel()
			}
		}
	}
	s.mu.Unlock()
	go s.cleanup(false)
}
func (s *Service) downloadContext(ctx context.Context, b model.Mailbox, id string) (context.Context, func()) {
	ctx, cancel := context.WithCancel(ctx)
	s.mu.Lock()
	if s.downloads[b.ID] == nil {
		s.downloads[b.ID] = map[string]transfer{}
	}
	s.downloads[b.ID][id] = transfer{b.Version, cancel}
	s.mu.Unlock()
	return ctx, func() {
		cancel()
		s.mu.Lock()
		defer s.mu.Unlock()
		delete(s.downloads[b.ID], id)
		if len(s.downloads[b.ID]) == 0 {
			delete(s.downloads, b.ID)
		}
	}
}

// Save progress only after publishing a message. A crash between those two
// writes causes a harmless repeat. All markers expire with their local messages.
func (st *scan) loadProgress(db *sql.DB) error {
	b := st.box
	st.resume = map[string]string{}
	rows, e := db.Query("SELECT m.remote_id,r.revision,r.origin FROM mail_resume r JOIN messages m ON m.id=r.message WHERE r.mailbox=? AND r.version=?", b.ID, b.Version)
	if e != nil {
		return e
	}
	defer rows.Close()
	for rows.Next() {
		var id, revision string
		if e = rows.Scan(&id, &revision, &st.origin); e != nil {
			return e
		}
		st.resume[id] = revision
	}
	if e = rows.Err(); e != nil {
		return e
	}
	st.progress = func(id, revision, origin string) error {
		_, e := db.Exec(`INSERT OR REPLACE INTO mail_resume SELECT m.id,b.id,b.version,?,? FROM mailboxes b JOIN messages m ON m.mailbox_id=b.id WHERE b.id=? AND b.version=? AND m.remote_id=?`, revision, origin, b.ID, b.Version, id)
		return e
	}
	return nil
}

// CarryProgress transfers the previous generation's scan state after a mailbox
// update that preserves the account and scan scope. Run it in the same
// transaction as the version increment so stale jobs cannot write afterward.
func CarryProgress(tx *sql.Tx, b model.Mailbox) error {
	if _, err := tx.Exec("UPDATE mail_progress SET version=version+1 WHERE mailbox=? AND version=?", b.ID, b.Version); err != nil {
		return err
	}
	_, err := tx.Exec("UPDATE mail_resume SET version=version+1 WHERE mailbox=? AND version=?", b.ID, b.Version)
	return err
}
