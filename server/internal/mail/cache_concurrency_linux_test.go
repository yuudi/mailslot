package mail

import (
	"io"
	"os"
	"testing"
	"time"
)

func TestOpenAttachmentSurvivesEviction(t *testing.T) {
	s := service(t)
	provider := &fake{}
	s.auth = provider
	m := attachmentFixture(t, s)
	a := m.Attachments[0]

	if _, _, err := s.AttachmentRange(t.Context(), m, a, 0, 4); err != nil {
		t.Fatal(err)
	}
	f, size, err := s.OpenAttachment(t.Context(), m, a)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	cleaned := make(chan struct{})
	go func() {
		s.cleanup(true)
		close(cleaned)
	}()
	select {
	case <-cleaned:
	case <-time.After(5 * time.Second):
		t.Fatal("cache cleanup blocked on an open attachment")
	}
	if _, err := os.Stat(s.attachmentPath(a)); !os.IsNotExist(err) {
		t.Fatal("attachment was not evicted", err)
	}

	// A second request should be able to download and cache the file again
	// while the first response still has its own descriptor open.
	if data, _, err := s.AttachmentRange(t.Context(), m, a, 0, 4); string(data) != "1234" || err != nil {
		t.Fatal(string(data), err)
	}
	if provider.downloads.Load() != 2 {
		t.Fatal("expected one download after eviction", provider.downloads.Load())
	}
	if data, err := io.ReadAll(f); size != 4 || string(data) != "1234" || err != nil {
		t.Fatal(size, string(data), err)
	}
}
