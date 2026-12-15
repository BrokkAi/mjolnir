//go:build windows

package targets

import (
	"os"
	"path/filepath"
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
