//go:build windows

package targets

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestRemovingAClonePrunesReadOnlyGitObjectsAndWaitsForAHeldFile(t *testing.T) {
	root := filepath.Join(t.TempDir(), "clone")
	pack := filepath.Join(root, "objects", "pack")
	if err := os.MkdirAll(pack, 0o755); err != nil {
		t.Fatal(err)
	}
	readOnly := filepath.Join(pack, "pack-1.pack")
	if err := os.WriteFile(readOnly, []byte("object\n"), 0o444); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(readOnly, 0o444); err != nil {
		t.Fatal(err)
	}
	heldPath := filepath.Join(root, "held.txt")
	if err := os.WriteFile(heldPath, []byte("held\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	held, err := windows.CreateFile(
		windows.StringToUTF16Ptr(heldPath),
		windows.GENERIC_READ,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE,
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_ATTRIBUTE_NORMAL,
		0,
	)
	if err != nil {
		t.Fatal(err)
	}
	result := make(chan error, 1)
	go func() {
		_, err := RemoveTreeOnManagedTarget(core.ProcessExecutor{}, core.ManagedWorktreeTargetLocal{}, root, "remove managed clone after its worker stopped")
		result <- err
	}()
	time.Sleep(150 * time.Millisecond)
	if err := windows.CloseHandle(held); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-result:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("removal did not finish after the held file closed")
	}
	if _, err := os.Lstat(root); !os.IsNotExist(err) {
		t.Fatalf("tree still exists: %v", err)
	}
}

func TestRemoveLocalWindowsTreeUnlinksAJunctionAndResumesAfterAHeldFile(t *testing.T) {
	parent := t.TempDir()
	root, checkout := filepath.Join(parent, "worker"), filepath.Join(parent, "attached-checkout")
	readOnly := filepath.Join(root, "read-only")
	for _, dir := range []string{readOnly, checkout} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	source := filepath.Join(checkout, "source.go")
	for _, file := range []string{source, filepath.Join(readOnly, "file")} {
		if err := os.WriteFile(file, []byte("package checkout\n"), 0o400); err != nil {
			t.Fatal(err)
		}
	}
	output, err := core.RunCapturingStdout(exec.Command("cmd", "/c", "mklink", "/J", filepath.Join(root, "checkout"), checkout))
	if err != nil || !output.Status.Success() {
		t.Fatalf("mklink: %v %s %s", err, output.Stdout, output.Stderr)
	}
	heldPath := filepath.Join(root, "held")
	if err := os.WriteFile(heldPath, []byte("held"), 0o600); err != nil {
		t.Fatal(err)
	}
	// FILE_ATTRIBUTE_READONLY on a nested directory and on the root itself.
	for _, dir := range []string{readOnly, root} {
		if err := os.Chmod(dir, 0o500); err != nil {
			t.Fatal(err)
		}
	}
	held, err := windows.CreateFile(windows.StringToUTF16Ptr(heldPath), windows.GENERIC_READ, windows.FILE_SHARE_READ, nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	// One pass stops at the held file and names it; the rest stays for the
	// next one.
	err = core.RemoveTreeUnless(root, nil)
	if !errors.Is(err, windows.ERROR_SHARING_VIOLATION) || !strings.Contains(err.Error(), heldPath) {
		t.Fatalf("held file: %v", err)
	}
	if err := windows.CloseHandle(held); err != nil {
		t.Fatal(err)
	}
	if err := removeLocalWindowsTree(root, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(root); !os.IsNotExist(err) {
		t.Fatalf("tree still exists: %v", err)
	}
	if got, err := os.ReadFile(source); err != nil || string(got) != "package checkout\n" {
		t.Fatalf("removal entered the junction: %q %v", got, err)
	}
}

func TestRemovingAFailedCloneFinishesUnderACancelledExecutor(t *testing.T) {
	root := filepath.Join(t.TempDir(), "clone")
	if err := os.MkdirAll(filepath.Join(root, "objects"), 0o700); err != nil {
		t.Fatal(err)
	}
	// A clone whose creation was cancelled is rolled back with the same
	// executor; the rollback must still remove it.
	cancelled := &testExecutor{cancelled: func() bool { return true }}
	if _, err := RemoveTreeOnManagedTarget(cancelled, core.ManagedWorktreeTargetLocal{}, root, "remove failed managed clone staging directory"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(root); !os.IsNotExist(err) {
		t.Fatalf("rollback left the clone: %v", err)
	}
}
