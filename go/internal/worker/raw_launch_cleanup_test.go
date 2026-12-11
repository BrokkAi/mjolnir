package worker

import (
	"os"
	"path/filepath"
	"testing"
)

func TestRemoveRawLaunchRecordOutcomes(t *testing.T) {
	dir := t.TempDir()
	if err := RemoveRawLaunchRecord(filepath.Join(dir, "missing"), "session-1"); err != nil {
		t.Fatal(err)
	}
	if err := RemoveRawLaunchRecord(dir, "session-1"); err != nil {
		t.Fatal(err)
	}
	if err := RemoveRawLaunchRecord(dir, "../invalid"); err == nil {
		t.Fatal("invalid session id was accepted")
	}
	repo := filepath.Join(dir, "repo")
	if err := os.Mkdir(repo, 0755); err != nil {
		t.Fatal(err)
	}
	testSupportGit(repo, "init", "-q")
	if err := RemoveRawLaunchRecord(repo, "session-1"); err != nil {
		t.Fatal(err)
	}
	sibling := filepath.Join(repo, ".git", "mj", "sessions", "session-2", "launch")
	target := filepath.Join(repo, ".git", "mj", "sessions", "session-1", "launch")
	for _, name := range []string{target, sibling} {
		if err := os.MkdirAll(filepath.Dir(name), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(name, []byte("baseline"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	if err := RemoveRawLaunchRecord(repo, "session-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Fatalf("target still exists: %v", err)
	}
	if _, err := os.Stat(sibling); err != nil {
		t.Fatalf("sibling lost: %v", err)
	}
	t.Setenv("PATH", filepath.Join(dir, "no-git"))
	if err := RemoveRawLaunchRecord(repo, "session-2"); err != nil {
		t.Fatalf("failed Git probe: %v", err)
	}
	if _, err := os.Stat(sibling); err != nil {
		t.Fatalf("failed probe removed record: %v", err)
	}
}
