//go:build unix

package core

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// A Git that stalls while the guardian decides a review's scope ends with
// the review. Cancelling stops that Git and the search, which must not go on
// above the checkout as if it had none.
func TestCancellingInstructionCollectionStopsAStalledGitAndTheSearch(t *testing.T) {
	outer := t.TempDir()
	checkout := filepath.Join(outer, "checkout")
	runTestGit(t, outer, "init", "-q", checkout)
	if err := os.WriteFile(filepath.Join(outer, "AGENTS.md"), []byte("outer"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Git opens its global configuration and waits there for a writer, then
	// for data.
	configuration := filepath.Join(t.TempDir(), "config")
	if err := syscall.Mkfifo(configuration, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", configuration)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, _, err := CollectProjectInstructions(ctx, checkout)
		done <- err
	}()
	writer := openWhenGitReads(t, configuration)
	defer writer.Close() //nolint:errcheck // test cleanup
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("error = %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("collection did not stop")
	}
	if _, err := writer.Write([]byte("\n")); !errors.Is(err, syscall.EPIPE) {
		t.Fatalf("Git still reads its configuration: %v", err)
	}
}

// openWhenGitReads opens fifo for writing once a reader holds it.
func openWhenGitReads(t *testing.T, fifo string) *os.File {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		writer, err := os.OpenFile(fifo, os.O_WRONLY|syscall.O_NONBLOCK, 0)
		if err == nil {
			return writer
		}
		if !errors.Is(err, syscall.ENXIO) {
			t.Fatal(err)
		}
	}
	t.Fatal("Git never read its configuration")
	return nil
}
