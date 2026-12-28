package mail

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
	"github.com/emersion/go-imap/v2/imapserver"
	"github.com/emersion/go-imap/v2/imapserver/imapmemserver"
	"github.com/yuudi/mailslot/server/internal/model"
)

type localIMAP struct {
	addr string
	mu   sync.Mutex
	wire bytes.Buffer
}

type recordingIMAPConn struct {
	net.Conn
	server *localIMAP
}

func (c recordingIMAPConn) Write(p []byte) (int, error) {
	c.server.mu.Lock()
	c.server.wire.Write(p)
	c.server.mu.Unlock()
	return c.Conn.Write(p)
}

func (a *localIMAP) Connect(ctx context.Context, b model.Mailbox, secret []byte) (MailProvider, error) {
	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", a.addr)
	if err != nil {
		return nil, err
	}
	p := &imapProvider{box: b, c: imapclient.New(recordingIMAPConn{Conn: conn, server: a}, nil), stop: context.AfterFunc(ctx, func() { conn.Close() })}
	if err = p.c.Login(b.Username, string(secret)).Wait(); err != nil {
		p.Close()
		return nil, err
	}
	return p, nil
}

func TestIMAPMirrorScopeAndRestore(t *testing.T) {
	s := service(t)
	mem := imapmemserver.New()
	user := imapmemserver.NewUser("mirror", "pass")
	mem.AddUser(user)
	for _, name := range []string{"INBOX", "Projects", "Trash"} {
		if err := user.Create(name, nil); err != nil {
			t.Fatal(err)
		}
	}
	server := imapserver.New(&imapserver.Options{InsecureAuth: true, NewSession: func(*imapserver.Conn) (imapserver.Session, *imapserver.GreetingData, error) {
		return mem.NewSession(), nil, nil
	}})
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go server.Serve(listener)
	t.Cleanup(func() { server.Close() })
	upstream := &localIMAP{addr: listener.Addr().String()}
	s.auth = upstream

	const raw = "From: mirror@example.org\r\nSubject: %s\r\nMIME-Version: 1.0\r\nContent-Type: multipart/mixed; boundary=x\r\n\r\n--x\r\nContent-Type: text/plain\r\n\r\nbody\r\n--x\r\nContent-Type: application/octet-stream\r\nContent-Disposition: attachment; filename=bin.dat\r\n\r\ncontents\r\n--x--\r\n"
	today := time.Date(2026, 5, 18, 0, 0, 0, 0, time.UTC)
	start := today.AddDate(0, 0, -60)
	for _, fixture := range []struct {
		folder, subject string
		at              time.Time
	}{
		{"INBOX", "Very old", start.AddDate(-1, 0, 0)},
		{"INBOX", "Old", start.AddDate(0, 0, -10)},
		{"INBOX", "At start", start},
		{"INBOX", "Newest", today},
		{"Projects", "Project", today.Add(-time.Hour)},
		{"Trash", "Trashed", today},
	} {
		if _, err = user.Append(fixture.folder, strings.NewReader(fmt.Sprintf(raw, fixture.subject)), &imap.AppendOptions{Time: fixture.at}); err != nil {
			t.Fatal(err)
		}
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := s.db.Exec(query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`CREATE TABLE test_publication(subject TEXT);
 CREATE TRIGGER test_publication_order AFTER INSERT ON messages BEGIN
 INSERT INTO test_publication VALUES(new.data->>'subject'); END;`)
	exec(`UPDATE mailboxes SET username='mirror',start_date=?,start_utc=?,scope='inbox' WHERE id='m'`, start.Format(time.DateOnly), start.Unix())
	run := func(status string) {
		t.Helper()
		done := s.schedule("m", true, false)
		if done == nil {
			t.Fatal("mirror did not start")
		}
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("mirror did not finish")
		}
		b, err := model.Lookup(s.db, "m")
		if err != nil || !b.Complete || b.Status != status || b.LastError != "" {
			t.Fatalf("mirror state %+v (%v)", b, err)
		}
	}
	subjects := func(query string, want ...string) {
		t.Helper()
		rows, err := s.db.Query(query)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var got []string
		for rows.Next() {
			var name string
			if err = rows.Scan(&name); err != nil {
				t.Fatal(err)
			}
			got = append(got, name)
		}
		if err = rows.Err(); err != nil || !slices.Equal(got, want) {
			t.Fatalf("mail subjects %v, want %v (%v)", got, want, err)
		}
	}
	const messages = `SELECT data->>'subject' FROM messages ORDER BY received_at DESC`
	run("active")
	subjects(messages, "Newest", "At start")
	subjects("SELECT subject FROM test_publication ORDER BY rowid", "Newest", "At start")
	var initialID string
	if err = s.db.QueryRow(`SELECT id FROM messages WHERE data->>'subject'='Newest'`).Scan(&initialID); err != nil {
		t.Fatal(err)
	}

	exec(`UPDATE mailboxes SET start_date=?,start_utc=?,complete=0,version=version+1`, start.AddDate(0, 0, -10).Format(time.DateOnly), start.AddDate(0, 0, -10).Unix())
	run("active")
	subjects(messages, "Newest", "At start", "Old")

	exec(`UPDATE mailboxes SET start_date='',start_utc=0,scope='all',complete=0,version=version+1`)
	run("active")
	subjects(messages, "Newest", "Project", "At start", "Old", "Very old")

	exec(`UPDATE mailboxes SET start_date=?,start_utc=?,scope='inbox',complete=0,version=version+1`, start.Format(time.DateOnly), start.Unix())
	run("active")
	subjects(messages, "Newest", "At start")

	exec(`UPDATE mailboxes SET start_date='',start_utc=0,scope='all',complete=0,version=version+1`)
	run("active")
	subjects(messages, "Newest", "Project", "At start", "Old", "Very old")

	exec(`UPDATE mailboxes SET status='archived',secret=NULL,version=version+1`)
	if err = user.Delete("Projects"); err != nil {
		t.Fatal(err)
	}
	subjects(messages, "Newest", "Project", "At start", "Old", "Very old")
	secret, err := s.vault.Seal([]byte("pass"))
	if err != nil {
		t.Fatal(err)
	}
	exec(`UPDATE mailboxes SET status='restoring',secret=?,complete=0,version=version+1`, secret)
	run("active")
	subjects(messages, "Newest", "At start", "Old", "Very old")
	var finalID string
	if err = s.db.QueryRow(`SELECT id FROM messages WHERE data->>'subject'='Newest'`).Scan(&finalID); err != nil || finalID != initialID {
		t.Fatalf("unchanged mail got a new ID: %q, %v", finalID, err)
	}
	var count int
	if err = s.db.QueryRow("SELECT count(*) FROM messages WHERE json_array_length(data, '$.attachments')=1").Scan(&count); err != nil || count != 4 {
		t.Fatalf("attachment metadata missing: %d, %v", count, err)
	}
	if files, err := os.ReadDir(filepath.Join(s.dir, "attachments")); err != nil || len(files) != 0 {
		t.Fatalf("mirror cached attachments during sync: %v, %v", files, err)
	}
	upstream.mu.Lock()
	wire := strings.ToUpper(upstream.wire.String())
	upstream.mu.Unlock()
	if !strings.Contains(wire, "BODY.PEEK[1]") || strings.Contains(wire, "BODY.PEEK[2]") || strings.Contains(wire, "BODY.PEEK[]") || strings.Contains(wire, "BODY[") || strings.Contains(wire, "RFC822") {
		t.Fatal("mirror should fetch just the text MIME part and attachment metadata")
	}
}

func TestDefaultPeriodicMirrorWithoutRequests(t *testing.T) {
	s := service(t)
	if _, err := s.db.Exec(`UPDATE mailboxes SET complete=1,last_success=unixepoch()-3601;
 INSERT INTO mailboxes(id,address,provider,secret,complete,last_success)
 SELECT 'recent','recent@example.org',provider,secret,1,unixepoch()-3500 FROM mailboxes WHERE id='m'`); err != nil {
		t.Fatal(err)
	}
	// A fake fetch records which mailbox the background runner selected and
	// holds the job until the test can inspect the scheduler's decisions.
	started := make(chan string, 2)
	release := make(chan struct{})
	s.auth = &fake{sync: func(st *scan) error {
		started <- st.box.ID
		<-release
		return nil
	}}
	ctx, cancel := context.WithCancel(t.Context())
	runner := make(chan struct{})
	go func() {
		defer close(runner)
		s.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		close(release)
		<-runner
		s.mu.Lock()
		var waits []chan struct{}
		for _, job := range s.jobs {
			if job.done != nil {
				waits = append(waits, job.done)
			}
		}
		s.mu.Unlock()
		for _, done := range waits {
			<-done
		}
	})
	select {
	case id := <-started:
		if id != "m" {
			t.Fatalf("background runner selected %q before one hour", id)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("background runner did not select overdue mailbox")
	}

	// Stop the Run loop after its first pass, which must inspect both accounts.
	cancel()
	<-runner
	s.mu.Lock()
	recent := s.jobs["recent"]
	recentSkipped := recent != nil && recent.done == nil
	s.mu.Unlock()
	if !recentSkipped {
		t.Fatal("recent account was either skipped by the runner or started before its interval")
	}
	recentBox, err := model.Lookup(s.db, "recent")
	if err != nil || recentBox.Interval != 3600 {
		t.Fatalf("unexpected default period: %d, %v", recentBox.Interval, err)
	}
}
