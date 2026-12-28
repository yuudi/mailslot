package mail

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/yuudi/mailslot/server/internal/model"
)

func TestCacheEvictionWaitsForReadAndRedownloads(t *testing.T) {
	s := service(t)
	f := &fake{}
	s.auth = f
	b, err := model.Lookup(s.db, "m")
	if err != nil {
		t.Fatal(err)
	}
	if err := model.Publish(s.db, b, model.Message{RemoteID: "message", Attachments: []model.Attachment{{RemoteID: "part"}}}); err != nil {
		t.Fatal(err)
	}
	m := storedMessage(t, s, "message")
	a := m.Attachments[0]
	get := func() ([]byte, error) { return s.Attachment(t.Context(), m, a) }
	if data, err := get(); err != nil || string(data) != "1234" {
		t.Fatal(string(data), err)
	}

	// Substitute a FIFO so the cached read stays open until the test releases it.
	path := filepath.Join(s.dir, "attachments", a.ID)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(path, 0600); err != nil {
		t.Fatal(err)
	}
	type result struct {
		data []byte
		err  error
	}
	read := make(chan result, 1)
	go func() {
		data, err := get()
		read <- result{data, err}
	}()
	var writer *os.File
	deadline := time.Now().Add(5 * time.Second)
	for {
		writer, err = os.OpenFile(path, os.O_WRONLY|syscall.O_NONBLOCK, 0)
		if err == nil {
			break
		}
		if !errors.Is(err, syscall.ENXIO) || time.Now().After(deadline) {
			t.Fatal("cached reader did not open FIFO", err)
		}
		time.Sleep(time.Millisecond)
	}
	defer writer.Close()
	if s.cacheMu.TryLock() {
		s.cacheMu.Unlock()
		t.Fatal("cached read does not hold the eviction lock")
	}
	cleaning, cleaned := make(chan struct{}), make(chan struct{})
	go func() {
		close(cleaning)
		s.cleanup(true)
		close(cleaned)
	}()
	<-cleaning
	select {
	case <-cleaned:
		t.Fatal("cache cleanup completed while the read was blocked")
	case <-time.After(20 * time.Millisecond):
	}
	if _, err := writer.WriteString("1234"); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if got := <-read; got.err != nil || string(got.data) != "1234" || f.downloads.Load() != 1 {
		t.Fatal(got, f.downloads.Load())
	}
	<-cleaned
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("attachment was not evicted", err)
	}
	for range 2 {
		if data, err := get(); err != nil || string(data) != "1234" {
			t.Fatal(string(data), err)
		}
	}
	if f.downloads.Load() != 2 {
		t.Fatal("expected one download after eviction", f.downloads.Load())
	}
}
