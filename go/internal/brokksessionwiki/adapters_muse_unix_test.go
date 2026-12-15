//go:build unix

package brokksessionwiki

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestMuseNativeIDDoesNotOpenFIFO(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "fifo-session")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "session.jsonl")
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{}, 1)
	go func() {
		id, ok, definitive := MuseInSessionsRoot(dir).NativeIDDefinitive(path)
		if !ok || id != "fifo-session" || definitive {
			t.Errorf("FIFO identity = %q, %v, %v", id, ok, definitive)
		}
		done <- struct{}{}
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("native ID lookup blocked opening a FIFO")
	}
}
