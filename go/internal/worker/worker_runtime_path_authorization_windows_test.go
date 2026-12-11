//go:build windows

package worker

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unsafe"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"golang.org/x/sys/windows"
)

func TestWindowsCaseSensitiveSiblingCannotBorrowGitGrant(t *testing.T) {
	parent := os.Getenv("MJ_TEST_CASE_SENSITIVE_DIR")
	if parent == "" {
		parent = t.TempDir()
		extended, err := core.ExtendedLengthPath(parent)
		if err != nil {
			t.Fatal(err)
		}
		path, err := windows.UTF16PtrFromString(extended)
		if err != nil {
			t.Fatal(err)
		}
		handle, err := windows.CreateFile(path, windows.FILE_WRITE_ATTRIBUTES, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
		if err != nil {
			t.Fatal(err)
		}
		flags := uint32(windows.FILE_CS_FLAG_CASE_SENSITIVE_DIR)
		err = windows.SetFileInformationByHandle(handle, windows.FileCaseSensitiveInfo, (*byte)(unsafe.Pointer(&flags)), uint32(unsafe.Sizeof(flags)))
		_ = windows.CloseHandle(handle)
		if errors.Is(err, windows.ERROR_ACCESS_DENIED) || errors.Is(err, windows.ERROR_PRIVILEGE_NOT_HELD) || errors.Is(err, windows.ERROR_NOT_SUPPORTED) {
			t.Skipf("cannot enable Windows directory case sensitivity: %v", err)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	id, err := core.NewSessionID()
	if err != nil {
		t.Fatal(err)
	}
	approved := filepath.Join(parent, "Repo-"+id)
	outside := filepath.Join(parent, "repo-"+id)
	for _, dir := range []string{approved, outside} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := os.RemoveAll(dir); err != nil {
				t.Errorf("remove test directory: %v", err)
			}
		})
	}
	gitDir := filepath.Join(outside, "gitdir")
	for _, dir := range []string{gitDir, filepath.Join(gitDir, "objects"), filepath.Join(gitDir, "refs")} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(gitDir, "HEAD"), []byte("ref: refs/heads/main\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitfile := filepath.Join(approved, ".git")
	if err := os.WriteFile(gitfile, []byte("gitdir: "+gitDir+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	roots := []string{gitSandboxCanonical(approved)}
	if gitSandboxInside(roots, gitSandboxCanonical(gitDir)) {
		t.Fatal("case-distinct sibling was authorized")
	}
	if _, ok, err := resolveDotgit(gitfile, approved, roots); err == nil || ok {
		t.Fatalf("outside Git grant accepted: ok=%v err=%v", ok, err)
	}
	config := core.WorkerLaunchConfig{Cwd: approved, WritableDirectories: []string{outside}}
	directories := acpAdditionalDirectories(&config)
	if len(directories) != 1 || directories[0] != outside {
		t.Fatalf("case-distinct directory dropped: %q", directories)
	}
}

func TestWindowsDifferentSpellingOfSameDirectoryFailsClosed(t *testing.T) {
	root := t.TempDir()
	directory := filepath.Join(root, "Workspace")
	if err := os.Mkdir(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(root, "workspace")
	first, err := os.Stat(directory)
	if err != nil {
		t.Fatal(err)
	}
	second, err := os.Stat(other)
	if errors.Is(err, os.ErrNotExist) {
		t.Skip("temporary directory is case-sensitive; alternate-spelling check cannot run")
	}
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(first, second) {
		t.Skip("temporary directory is case-sensitive; alternate-spelling check cannot run")
	}
	if gitSandboxInside([]string{directory}, other) {
		t.Fatal("different spelling unexpectedly authorized")
	}
	config := core.WorkerLaunchConfig{Cwd: directory, WritableDirectories: []string{other}}
	if got := acpAdditionalDirectories(&config); len(got) != 1 || got[0] != other {
		t.Fatalf("different spelling dropped: %q", got)
	}
	t.Logf("same NTFS directory with different spelling is denied: %s vs %s", directory, other)
	if strings.EqualFold(directory, other) == false {
		t.Fatal("fixture spellings do not differ only in case")
	}
}
