//go:build windows

package worker

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func TestWindowsCleanupExactPaths(t *testing.T) {
	parent := t.TempDir()
	root := filepath.Join(parent, "worker", strings.Repeat("long", 35), strings.Repeat("deep", 35))
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	readonly := filepath.Join(root, "readonly")
	if len(readonly) <= 260 {
		t.Fatalf("path is too short: %d", len(readonly))
	}
	if err := os.WriteFile(readonly, []byte("owned"), 0400); err != nil {
		t.Fatal(err)
	}
	notice := filepath.Join(parent, "notice")
	if err := os.WriteFile(notice, []byte("notice"), 0400); err != nil {
		t.Fatal(err)
	}
	sibling := filepath.Join(parent, "attached-checkout")
	if err := os.WriteFile(sibling, []byte("preserve"), 0600); err != nil {
		t.Fatal(err)
	}
	absent := filepath.Join(parent, "never-created")
	if err := WindowsCleanup(absent, true, []string{filepath.Join(parent, "worker"), notice, absent}); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{root, notice, absent} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("%s still exists: %v", path, err)
		}
	}
	if got, err := os.ReadFile(sibling); err != nil || string(got) != "preserve" {
		t.Fatalf("checkout changed: %q %v", got, err)
	}
}

func TestWindowsCleanupDoesNotRemoveUntilWorkerStops(t *testing.T) {
	root := t.TempDir()
	owner, err := WorkerRootOwnerAcquire(root)
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Release()
	file := filepath.Join(root, "keep")
	if err := os.WriteFile(file, []byte("worker state"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := WindowsCleanup(root, true, []string{root}); err == nil {
		t.Fatal("held owner without a record must fail to stop")
	}
	if _, err := os.Stat(file); err != nil {
		t.Fatalf("removed before worker stopped: %v", err)
	}
}

func TestWindowsCleanupRetriesSharingViolation(t *testing.T) {
	root := t.TempDir()
	file := filepath.Join(root, "held")
	if err := os.WriteFile(file, []byte("held"), 0600); err != nil {
		t.Fatal(err)
	}
	name, err := windows.UTF16PtrFromString(file)
	if err != nil {
		t.Fatal(err)
	}
	handle, err := windows.CreateFile(name, windows.GENERIC_READ, windows.FILE_SHARE_READ, nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	closed := make(chan error, 1)
	go func() { time.Sleep(500 * time.Millisecond); closed <- windows.CloseHandle(handle) }()
	err = WindowsCleanup(root, false, []string{file})
	if closeErr := <-closed; closeErr != nil {
		t.Fatal(closeErr)
	}
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatalf("held file not removed: %v", err)
	}
}

func TestWindowsCleanupReportsHeldFile(t *testing.T) {
	root := t.TempDir()
	file := filepath.Join(root, "held")
	if err := os.WriteFile(file, []byte("held"), 0600); err != nil {
		t.Fatal(err)
	}
	name, err := windows.UTF16PtrFromString(file)
	if err != nil {
		t.Fatal(err)
	}
	handle, err := windows.CreateFile(name, windows.GENERIC_READ, windows.FILE_SHARE_READ, nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(handle)
	if err := WindowsCleanup(root, false, []string{file}); err == nil || !strings.Contains(err.Error(), file) {
		t.Fatalf("expected removal error naming file, got %v", err)
	}
	if _, err := os.Stat(file); err != nil {
		t.Fatalf("held file disappeared: %v", err)
	}
}
