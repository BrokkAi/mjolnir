//go:build unix

package controller

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"golang.org/x/sys/unix"
)

func TestWorkspaceEditEndKeepsInheritedLockUntilLastClose(t *testing.T) {
	path := filepath.Join(t.TempDir(), "edit.lock")
	lock, ok, err := core.TryAcquireFileLock(path)
	if err != nil || !ok {
		t.Fatalf("lock: %v %v", ok, err)
	}
	fd, err := unix.Dup(int(lock.File().Fd()))
	if err != nil {
		t.Fatal(err)
	}
	inherited := os.NewFile(uintptr(fd), "inherited-lock")
	defer inherited.Close()
	ctx, cancel := context.WithCancelCause(context.Background())
	done := make(chan struct{})
	close(done)
	edit := &WorkspaceEdit{ctx: ctx, cancel: cancel, lock: lock, watcherDone: done}
	clear, err := edit.EndAndCheckFence()
	if err != nil || clear {
		t.Fatalf("inherited lock probe: clear=%v err=%v", clear, err)
	}
	contender, ok, err := core.TryAcquireFileLock(path)
	if err != nil {
		t.Fatal(err)
	}
	if ok {
		contender.Drop()
		t.Fatal("inherited handle lost its lock")
	}
	if err := inherited.Close(); err != nil {
		t.Fatal(err)
	}
	clear, err = edit.EndAndCheckFence()
	if err != nil || !clear {
		t.Fatalf("released lock probe: clear=%v err=%v", clear, err)
	}
	contender, ok, err = core.TryAcquireFileLock(path)
	if err != nil || !ok {
		t.Fatalf("last close did not release lock: %v %v", ok, err)
	}
	contender.Drop()
}
