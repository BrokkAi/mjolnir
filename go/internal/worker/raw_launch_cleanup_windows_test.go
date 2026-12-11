package worker

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

func TestWindowsRawLaunchCleanupUnicodeLongAndLocked(t *testing.T) {
	dir := t.TempDir()
	repo := filepath.Join(dir, "日本語")
	if err := os.MkdirAll(repo, 0755); err != nil {
		t.Fatal(err)
	}
	testSupportGit(repo, "init", "-q")
	testSupportGit(repo, "config", "user.name", "Test")
	testSupportGit(repo, "config", "user.email", "test@example.org")
	if err := os.WriteFile(filepath.Join(repo, "file"), []byte("initial"), 0644); err != nil {
		t.Fatal(err)
	}
	testSupportGit(repo, "add", "file")
	testSupportGit(repo, "commit", "-qm", "initial")
	linked := filepath.Join(dir, "linked")
	testSupportGit(repo, "worktree", "add", "-q", "-b", "linked", linked)
	id := strings.Repeat("a", 200)
	target := filepath.Join(repo, ".git", "mj", "sessions", id, "launch")
	sibling := filepath.Join(repo, ".git", "mj", "sessions", "sibling", "launch")
	if len(target) <= 260 {
		t.Fatalf("fixture is too short: %d", len(target))
	}
	for _, name := range []string{target, sibling} {
		if err := os.MkdirAll(filepath.Dir(name), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(name, []byte("baseline"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	path, err := windows.UTF16PtrFromString(`\\?\` + target)
	if err != nil {
		t.Fatal(err)
	}
	h, err := windows.CreateFile(path, windows.GENERIC_READ, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatal(err)
	}
	err = RemoveRawLaunchRecord(linked, id)
	windows.CloseHandle(h)
	if err == nil {
		t.Fatal("locked record removal succeeded")
	}
	if err := RemoveRawLaunchRecord(linked, id); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Fatalf("target still exists: %v", err)
	}
	if _, err := os.Stat(sibling); err != nil {
		t.Fatalf("sibling lost: %v", err)
	}
}
