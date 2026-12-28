// Port of the tests in mj-core/src/remove_tree.rs that run on every
// platform.

package core

import (
	"os"
	"os/exec"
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

func TestRemoveTreeRefusesADirectorySwappedForALinkToASibling(t *testing.T) {
	parent := t.TempDir()
	path, sibling := filepath.Join(parent, "worker"), filepath.Join(parent, "sibling-workspace")
	for _, dir := range []string{path, sibling} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	keep := filepath.Join(sibling, "keep")
	if err := os.WriteFile(keep, []byte("other session"), 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	// Another process replaces the directory with a link to its sibling
	// between the Lstat and the open.
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS == "windows" {
		// Unlike a symlink, a junction needs no privilege.
		if output, err := exec.Command("cmd", "/c", "mklink", "/J", path, sibling).CombinedOutput(); err != nil {
			t.Fatalf("make a junction: %v: %s", err, output)
		}
	} else if err := os.Symlink(sibling, path); err != nil {
		t.Fatal(err)
	}
	if root, err := openVerifiedRoot(info, path, func() (*os.Root, error) { return os.OpenRoot(path) }); err == nil {
		root.Close() //nolint:errcheck // read-only handle
		t.Fatal("opened the directory a swapped-in link reaches")
	}
	// The next removal finds the link and unlinks it without entering it.
	if err := RemoveTreeUnless(path, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the link survived: %v", err)
	}
	if got, err := os.ReadFile(keep); err != nil || string(got) != "other session" {
		t.Fatalf("removal entered the sibling: %q %v", got, err)
	}
}
