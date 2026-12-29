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
		directory, err := core.OpenWindowsFile(parent, windows.FILE_WRITE_ATTRIBUTES, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS)
		if err != nil {
			t.Fatal(err)
		}
		flags := uint32(windows.FILE_CS_FLAG_CASE_SENSITIVE_DIR)
		err = windows.SetFileInformationByHandle(windows.Handle(directory.Fd()), windows.FileCaseSensitiveInfo, (*byte)(unsafe.Pointer(&flags)), uint32(unsafe.Sizeof(flags)))
		if closeErr := directory.Close(); closeErr != nil {
			t.Fatal(closeErr)
		}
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
	directories := acpAdditionalDirectories(&config, &directorySet{lookup: true})
	if len(directories) != 1 || directories[0] != outside {
		t.Fatalf("case-distinct directory dropped: %q", directories)
	}
}

func TestWindowsSpellingsOfOneDirectoryShareItsGrant(t *testing.T) {
	root := t.TempDir()
	directory := filepath.Join(root, "Long Workspace Name")
	if err := os.Mkdir(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	check := func(t *testing.T, alias string) {
		t.Helper()
		for _, pair := range [][2]string{{directory, alias}, {alias, directory}} {
			approved, other := pair[0], pair[1]
			for _, path := range []string{other, filepath.Join(other, "child")} {
				if !gitSandboxInside([]string{approved}, path) {
					t.Errorf("%q denied under %q", path, approved)
				}
			}
			config := core.WorkerLaunchConfig{Cwd: approved, WritableDirectories: []string{other}}
			if got := acpAdditionalDirectories(&config, &directorySet{lookup: true}); len(got) != 0 {
				t.Errorf("alias retained: %q", got)
			}
		}
	}
	t.Run("case", func(t *testing.T) {
		other := filepath.Join(root, "long workspace name")
		_, err := os.Stat(other)
		if errors.Is(err, os.ErrNotExist) {
			t.Logf("temporary directory is case-sensitive; no case alias to check")
			return
		}
		if err != nil {
			t.Fatal(err)
		}
		check(t, other)
	})
	t.Run("junction", func(t *testing.T) {
		link := filepath.Join(root, "alias")
		if err := core.InstallDirectoryLink(directory, link); err != nil {
			t.Fatal(err)
		}
		check(t, link)
	})
	t.Run("short", func(t *testing.T) {
		name, err := windows.UTF16PtrFromString(directory)
		if err != nil {
			t.Fatal(err)
		}
		size, err := windows.GetShortPathName(name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		buf := make([]uint16, size)
		if _, err := windows.GetShortPathName(name, &buf[0], size); err != nil {
			t.Fatal(err)
		}
		short := windows.UTF16ToString(buf)
		if strings.EqualFold(filepath.Base(short), filepath.Base(directory)) {
			t.Logf("volume generated no 8.3 name for %s; no short alias to check", directory)
			return
		}
		check(t, short)
	})
}

// A copy of a volume mounted beside it keeps the serial and file IDs, but not
// the GUID name, so its directories are not aliases of the original's.
func TestWindowsVolumeCopiesAreNotAliases(t *testing.T) {
	file := core.WindowsFileID{Volume: 7, ID: [16]byte{1}}
	original := pathIdentity{volume: `\\?\volume{11111111-2222-3333-4444-555555555555}\`, file: file}
	copied := pathIdentity{volume: `\\?\volume{66666666-7777-8888-9999-000000000000}\`, file: file}
	if original == copied {
		t.Fatal("a copy of a volume was taken for the original")
	}
}
