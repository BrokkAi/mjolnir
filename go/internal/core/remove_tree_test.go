// Port of the tests in mj-core/src/remove_tree.rs that run on every
// platform.

package core

import (
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"

	"errors"
)

func TestARegularFileAtTheRootIsNotRemoved(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, []byte("x"), 0o666); err != nil {
		t.Fatal(err)
	}
	_, err := RemoveDirAll(file)
	if !errors.Is(err, syscall.ENOTDIR) {
		t.Fatalf("error = %v", err)
	}
	if info, statErr := os.Stat(file); statErr != nil || !info.Mode().IsRegular() {
		t.Fatalf("the file is gone: %v", statErr)
	}
}

func TestAMissingPathIsAlreadyRemoved(t *testing.T) {
	outcome, err := RemoveDirAll(filepath.Join(t.TempDir(), "missing"))
	if err != nil || !outcome.IsRemoved() {
		t.Fatalf("outcome = %#v, %v", outcome, err)
	}
}

func TestNestedDirectoriesAndReadOnlyFilesAreRemoved(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("cfg(windows)")
	}
	root := filepath.Join(t.TempDir(), "tree")
	readOnly := filepath.Join(root, "nested/read-only.md")
	if err := os.MkdirAll(filepath.Dir(readOnly), 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(readOnly, []byte("x"), 0o444); err != nil {
		t.Fatal(err)
	}
	outcome, err := RemoveDirAll(root)
	if err != nil || !outcome.IsRemoved() {
		t.Fatalf("outcome = %#v, %v", outcome, err)
	}
	if _, err := os.Lstat(root); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the tree survived: %v", err)
	}
}
