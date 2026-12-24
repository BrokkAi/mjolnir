//go:build unix

package workerreview

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
)

// Cancelling the recording of a session's start while Git holds the ref's lock
// must not leave the lock behind, or the session's next launch fails (#2487).
func TestCancellingTheSessionStartLeavesNoRefLock(t *testing.T) {
	// The host's configuration could name another hooks directory.
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	root := filepath.Join(pushTestRepository(t), "checkout")
	// Git runs this hook while it holds the locks of the refs it updates.
	hook, held := filepath.Join(root, ".git/hooks/reference-transaction"), filepath.Join(t.TempDir(), "held")
	script := fmt.Sprintf("#!/bin/sh\n[ \"$1\" = prepared ] || exit 0\n: > '%s'\nexec sleep 60\n", held)
	if err := os.MkdirAll(filepath.Dir(hook), 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(hook, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := make(chan error, 1)
	go func() {
		_, err := EnsureSessionStartHead(checkpoint.SystemGit{Context: ctx}, root, "session")
		result <- err
	}()
	deadline := time.Now().Add(30 * time.Second)
	for {
		if _, err := os.Stat(held); err == nil {
			break
		}
		select {
		case err := <-result:
			t.Fatalf("Git ended before it took the lock: %v", err)
		case <-time.After(5 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			t.Fatal("Git never took the lock")
		}
	}
	reference, err := sessionStartRef(checkpoint.SystemGit{}, root, "session")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, ".git", reference+".lock")); err != nil {
		t.Fatalf("the hook runs without the lock: %v", err)
	}
	cancel()
	if err := <-result; !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want the cancellation", err)
	}
	if err := os.Remove(hook); err != nil {
		t.Fatal(err)
	}
	if head, err := EnsureSessionStartHead(checkpoint.SystemGit{}, root, "session"); err != nil || head == nil {
		t.Fatalf("the next launch cannot record its start: %v", err)
	}
}
