package targets

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestRemovingAClonePrunesOwnerReadOnlyDirectories(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix directory modes")
	}
	root := filepath.Join(t.TempDir(), "clone")
	nested := filepath.Join(root, "objects", "pack")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nested, "pack-1.pack"), []byte("object\n"), 0o444); err != nil {
		t.Fatal(err)
	}
	for _, directory := range []string{nested, filepath.Join(root, "objects"), root} {
		if err := os.Chmod(directory, 0o555); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(directory, 0o755) })
	}
	removed, err := RemoveTreeOnManagedTarget(core.ProcessExecutor{}, core.ManagedWorktreeTargetLocal{}, root, "remove managed clone after its worker stopped")
	if err != nil {
		t.Fatal(err)
	}
	if !removed {
		t.Fatal("existing tree was not reported removed")
	}
	if _, err := os.Lstat(root); !os.IsNotExist(err) {
		t.Fatalf("tree still exists: %v", err)
	}
	removed, err = RemoveTreeOnManagedTarget(core.ProcessExecutor{}, core.ManagedWorktreeTargetLocal{}, root, "remove managed clone after its worker stopped")
	if err != nil || removed {
		t.Fatalf("missing tree: removed=%v err=%v", removed, err)
	}
}
