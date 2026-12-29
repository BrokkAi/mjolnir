// Port of mj-core/src/regular_file.rs and credentials/tests.rs.
//go:build unix

package core

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestAUnixSocketIsNotRegularRatherThanAnError(t *testing.T) {
	directory, err := os.MkdirTemp("", "socket-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(directory); err != nil {
			t.Error(err)
		}
	})
	path := filepath.Join(directory, "socket")
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	kind, _, err := ReadRegularFile(path)
	if err != nil || kind != RegularFileNotRegular {
		t.Fatalf("kind=%v err=%v", kind, err)
	}
}

func TestAFifoOrALinkToOneAtACredentialPathIsRefusedWithoutBlocking(t *testing.T) {
	root := t.TempDir()
	pipe := filepath.Join(root, "auth.json")
	if err := unix.Mkfifo(pipe, 0600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "link.json")
	if err := os.Symlink(pipe, link); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		for _, path := range []string{pipe, link} {
			_, _, err := ReadCredentialFile(HarnessKindCodex, path)
			if err == nil || !strings.Contains(err.Error(), "not a regular file") {
				t.Errorf("expected non-regular error: %v", err)
			}
			// The path could have changed since the credential writer
			// created its directory. The open itself must reject a FIFO.
			if err := syncDirectoryChain(path, true, make(map[string]struct{})); err == nil {
				t.Errorf("synced a FIFO as a directory: %s", path)
			}
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("a credential read or directory sync blocked on a FIFO")
	}
}

func credentialsMode(t *testing.T, path string) os.FileMode {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info.Mode().Perm()
}

// Installing a login must repair its private directory before the guard
// tries to sync it. Taking a read lock alone must leave a shared home alone.
func TestCredentialInstallRepairsPrivateDirectoryBeforeLocking(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, "auth.json")
	if err := os.Chmod(home, 0o750); err != nil {
		t.Fatal(err)
	}
	guard, err := CredentialWriteGuardAcquire(t.Context(), HarnessKindCodex, path)
	if err != nil {
		t.Fatal(err)
	}
	guard.Release()
	if mode := credentialsMode(t, home); mode != 0o750 {
		t.Fatalf("after locking, mode = %o, want 0750", mode)
	}
	data := codexCredentials(t, "2026-01-01T00:00:00Z")
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := InstallCredentialsIfNewer(cancelled, HarnessKindCodex, path, data); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled install: %v", err)
	}
	if mode := credentialsMode(t, home); mode != 0o750 {
		t.Fatalf("after cancelled install, mode = %o, want 0750", mode)
	}
	if err := os.Chmod(home, 0o300); err != nil {
		t.Fatal(err)
	}
	install, err := InstallCredentialsIfNewer(t.Context(), HarnessKindCodex, path, data)
	if err != nil || !install.Installed {
		t.Fatalf("install = %+v, err = %v", install, err)
	}
	if mode := credentialsMode(t, home); mode != 0o700 {
		t.Fatalf("after installing, mode = %o, want 0700", mode)
	}
}

// A shared /home can allow traversal but neither listing nor creation.
// Only a writable ancestor can hold a new entry from a concurrent writer.
func TestCredentialWriteUnderSearchOnlyAncestor(t *testing.T) {
	grandparent, err := Canonicalize(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ancestor := filepath.Join(grandparent, "tenant")
	home := filepath.Join(ancestor, "home")
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(ancestor, 0o111); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(ancestor, 0o700); err != nil {
			t.Error(err)
		}
	})

	// Privileged test processes may still be able to open the directory.
	probe, err := openSyncDirectory(ancestor)
	if err == nil {
		_ = probe.Close()
	} else if !errors.Is(err, os.ErrPermission) {
		t.Fatal(err)
	}
	unreadable := err != nil
	if unreadable {
		if err := CreateCredentialDirectory(ancestor); !errors.Is(err, os.ErrPermission) {
			t.Fatalf("expected permission error syncing unreadable leaf, got %v", err)
		}
	}
	dir := filepath.Join(home, "codex")
	if err := CreateCredentialDirectory(dir); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "auth.json")
	data := codexCredentials(t, "2026-01-01T00:00:00Z")
	if install, err := InstallCredentialsIfNewer(t.Context(), HarnessKindCodex, path, data); err != nil || !install.Installed {
		t.Fatalf("install = %+v, err = %v", install, err)
	}
	if err := WriteCredentialFile(HarnessKindCodex, path, data); err != nil {
		t.Fatal(err)
	}

	if err := os.Chmod(ancestor, 0o300); err != nil {
		t.Fatal(err)
	}
	err = WriteCredentialFile(HarnessKindCodex, path, data)
	if unreadable {
		if !errors.Is(err, os.ErrPermission) || !strings.Contains(err.Error(), ancestor) {
			t.Fatalf("expected permission error syncing writable ancestor %s, got %v", ancestor, err)
		}
	} else if err != nil {
		t.Fatal(err)
	}

	if !unreadable {
		return
	}
	if err := os.Chmod(ancestor, 0o111); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(grandparent, 0o300); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(grandparent, 0o700); err != nil {
			t.Error(err)
		}
	})
	newer := codexCredentials(t, "2026-01-02T00:00:00Z")
	err = WriteCredentialFile(HarnessKindCodex, path, newer)
	var pathErr *os.PathError
	if !errors.Is(err, os.ErrPermission) || !errors.As(err, &pathErr) || pathErr.Path != grandparent {
		t.Errorf("expected permission error syncing %s, got %v", grandparent, err)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != string(data) {
		t.Errorf("expected previous credentials intact, got %q, err = %v", got, err)
	}
}

func shareSecretForTest(t *testing.T, path string) {
	t.Helper()
	must(t, os.Chmod(path, 0o644))
}
