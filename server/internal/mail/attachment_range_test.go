package mail

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"sync/atomic"
	"testing"

	"github.com/yuudi/mailslot/server/internal/model"
)

func attachmentFixture(t *testing.T, s *Service) model.Message {
	t.Helper()
	b, err := model.Lookup(s.db, "m")
	if err != nil {
		t.Fatal(err)
	}
	if err := model.Publish(s.db, b, model.Message{RemoteID: "attachment-message", Attachments: []model.Attachment{
		{RemoteID: "part", Size: 3},
		{RemoteID: "reference", Reference: true},
	}}); err != nil {
		t.Fatal(err)
	}
	return storedMessage(t, s, "attachment-message")
}

type attachmentTestProvider struct {
	fake
	connects   atomic.Int32
	connectErr error
	readErr    error
}

func (p *attachmentTestProvider) Connect(context.Context, model.Mailbox, []byte) (MailProvider, error) {
	p.connects.Add(1)
	return p, p.connectErr
}

func (p *attachmentTestProvider) Download(ctx context.Context, id, key string, w io.Writer) error {
	if p.readErr != nil {
		return p.readErr
	}
	return p.fake.Download(ctx, id, key, w)
}

func TestAttachmentRangeCacheAndStatus(t *testing.T) {
	s := service(t)
	p := &attachmentTestProvider{}
	s.auth = p
	m := attachmentFixture(t, s)
	a := m.Attachments[0]
	if err := s.AttachmentStatus(t.Context(), m, a); err != nil {
		t.Fatal(err)
	}
	if err := s.AttachmentStatus(t.Context(), m, m.Attachments[1]); !errors.Is(err, model.ErrAttachmentUnavailable) {
		t.Fatalf("reference status = %v", err)
	}
	if p.connects.Load() != 0 || p.downloads.Load() != 0 {
		t.Fatal("status contacted the provider")
	}

	checkRange := func(offset, limit int, want string, wantErr error) {
		t.Helper()
		data, total, err := s.AttachmentRange(t.Context(), m, a, offset, limit)
		if string(data) != want || total != 4 || !errors.Is(err, wantErr) {
			t.Fatalf("range (%d, %d) = %q, %d, %v", offset, limit, data, total, err)
		}
	}
	checkRange(1, 2, "23", nil)
	checkRange(3, 8, "4", nil)
	checkRange(4, 2, "", nil)
	checkRange(5, 2, "", model.ErrAttachmentOffset)
	if p.downloads.Load() != 1 {
		t.Fatalf("download count = %d", p.downloads.Load())
	}
	if err := os.WriteFile(s.attachmentPath(a), []byte("truncated or otherwise uneven"), 0600); err != nil {
		t.Fatal(err)
	}
	checkRange(0, 1, "1", nil)
	if p.downloads.Load() != 2 {
		t.Fatalf("invalid cache file did not trigger a download")
	}
	if _, err := s.db.Exec("UPDATE mailboxes SET status='archived',secret=NULL,version=version+1"); err != nil {
		t.Fatal(err)
	}
	if err := s.AttachmentStatus(t.Context(), m, a); err != nil {
		t.Fatalf("archived cached status = %v", err)
	}
	checkRange(1, 2, "23", nil)
	if err := os.Remove(s.attachmentPath(a)); err != nil {
		t.Fatal(err)
	}
	if err := s.AttachmentStatus(t.Context(), m, a); !errors.Is(err, model.ErrAttachmentUnavailable) {
		t.Fatalf("archived uncached status = %v", err)
	}
	if p.connects.Load() != 2 {
		t.Fatalf("archived mailbox contacted the provider")
	}
}

func TestAttachmentRangeDownloadFailures(t *testing.T) {
	s := service(t)
	p := &attachmentTestProvider{}
	s.auth = p
	m := attachmentFixture(t, s)
	a := m.Attachments[0]
	setConfig(t, s, `{"max_attachment":3,"max_cache":0}`)
	if err := s.AttachmentStatus(t.Context(), m, a); err != nil {
		t.Fatalf("metadata within limit has status %v", err)
	}
	if _, _, err := s.AttachmentRange(t.Context(), m, a, 0, 1); !errors.Is(err, model.ErrAttachmentUnavailable) {
		t.Fatalf("actual size limit returned %v", err)
	}
	setConfig(t, s, `{"max_attachment":4}`)
	p.connectErr = io.EOF
	if _, _, err := s.AttachmentRange(t.Context(), m, a, 0, 1); !errors.Is(err, model.ErrAttachmentTemporary) {
		t.Fatalf("connection error returned %v", err)
	}
	p.connectErr = nil
	for _, tc := range []struct {
		status int
		want   error
	}{
		{http.StatusNotFound, model.ErrAttachmentUnavailable},
		{http.StatusRequestTimeout, model.ErrAttachmentTemporary},
		{http.StatusTooManyRequests, model.ErrAttachmentTemporary},
		{http.StatusServiceUnavailable, model.ErrAttachmentTemporary},
	} {
		p.readErr = statusError(tc.status)
		if _, _, err := s.AttachmentRange(t.Context(), m, a, 0, 1); !errors.Is(err, tc.want) {
			t.Fatalf("provider status %d returned %v", tc.status, err)
		}
	}

	p.readErr = nil
	for range 2 {
		if data, total, err := s.AttachmentRange(t.Context(), m, a, 1, 2); string(data) != "23" || total != 4 || err != nil {
			t.Fatalf("uncached range = %q, %d, %v", data, total, err)
		}
	}
	if _, err := os.Stat(s.attachmentPath(a)); !errors.Is(err, os.ErrNotExist) || p.downloads.Load() != 3 {
		t.Fatalf("zero cache resulted in %d downloads and stat error %v", p.downloads.Load(), err)
	}
	if _, err := s.db.Exec("UPDATE mailboxes SET secret=NULL"); err != nil {
		t.Fatal(err)
	}
	if err := s.AttachmentStatus(t.Context(), m, a); !errors.Is(err, model.ErrAttachmentUnavailable) {
		t.Fatalf("missing credentials status = %v", err)
	}
}
