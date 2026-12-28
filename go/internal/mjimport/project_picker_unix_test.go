//go:build unix

package mjimport

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// A Git that stalls while browsing asks about a folder's `.git` ends with
// the discovery: the executor's cancellation or deadline stops that Git, and
// the browse is refused instead of waiting for it.
func TestBrowsingStopsAStalledGitWhenTheExecutorCancels(t *testing.T) {
	root := t.TempDir()
	importTestGit(t, root, "init", "-q", "stalled")
	// Git opens its global configuration and waits there for a writer, then
	// for data.
	configuration := filepath.Join(t.TempDir(), "config")
	if err := syscall.Mkfifo(configuration, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", configuration)
	var cancelled atomic.Bool
	executor := &pickerExecutor{
		execute: func(*core.CommandSpec) (core.CommandOutput, error) {
			panic("directory discovery must not spawn a command")
		},
		cancelled: cancelled.Load,
	}
	done := make(chan error, 1)
	go func() {
		_, err := Discover(core.ProjectDiscoveryRequestDirectory{Path: pickerPathText(t, root)}, executor)
		done <- err
	}()
	var writer *os.File
	for deadline := time.Now().Add(10 * time.Second); writer == nil; time.Sleep(10 * time.Millisecond) {
		opened, err := os.OpenFile(configuration, os.O_WRONLY|syscall.O_NONBLOCK, 0)
		switch {
		case err == nil:
			writer = opened
		case !errors.Is(err, syscall.ENXIO):
			t.Fatal(err)
		case time.Now().After(deadline):
			t.Fatal("Git never read its configuration")
		}
	}
	defer writer.Close() //nolint:errcheck // test cleanup
	cancelled.Store(true)
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "cancelled or timed out") {
			t.Fatalf("error = %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("discovery did not stop")
	}
	if _, err := writer.Write([]byte("\n")); !errors.Is(err, syscall.EPIPE) {
		t.Fatalf("Git still reads its configuration: %v", err)
	}
}
