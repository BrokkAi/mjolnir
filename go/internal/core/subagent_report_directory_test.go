package core

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
)

func TestPrepareSubagentReportDirectoryKeepsGitStatusClean(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "project with spaces")
	sessionKeepInitRepo(t, repo)
	exclude := filepath.Join(repo, ".git", "info", "exclude")
	if err := os.WriteFile(exclude, []byte("*.tmp"), 0600); err != nil {
		t.Fatal(err)
	}
	directory := filepath.Join(repo, filepath.FromSlash(ProjectReportRootDir), "abc")
	for range 2 {
		resolved, err := PrepareSubagentReportDirectory(directory, &repo)
		if err != nil {
			t.Fatal(err)
		}
		want, err := Canonicalize(directory)
		if err != nil || resolved != want {
			t.Fatalf("resolved %q, want %q: %v", resolved, want, err)
		}
	}
	if err := os.WriteFile(filepath.Join(directory, "report.md"), []byte("report"), 0600); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(exclude)
	if err != nil || string(body) != "*.tmp\n/.mj/agents/\n" {
		t.Fatalf("exclude %q: %v", body, err)
	}
	if status := sessionKeepGitOK(t, repo, "status", "--porcelain", "--ignored=no"); strings.TrimSpace(status) != "" {
		t.Fatalf("git status: %s", status)
	}
}

func TestSubagentReportRootUsesTargetPathComponents(t *testing.T) {
	for _, row := range []struct {
		os    SshHostOs
		path  string
		valid bool
	}{
		{SshHostOsWindows, `C:\repo\.mj\agents`, true},
		{SshHostOsWindows, `C:/repo/.mj-agents`, true},
		{SshHostOsWindows, `C:\repo\..\.mj\agents`, false},
		{SshHostOsWindows, `C:\repo\.\.mj\agents`, false},
		{SshHostOsWindows, `C:\repo\not.mj\agents`, false},
		{SshHostOsPosix, `/repo/.mj/agents`, true},
		{SshHostOsPosix, `/repo/.mj\agents`, false},
	} {
		if err := ValidateSubagentReportRoot(row.os, row.path); (err == nil) != row.valid {
			t.Errorf("%s %q: %v", row.os, row.path, err)
		}
	}
}

func TestSubagentReportRootAnchoredAcrossPathReplacement(t *testing.T) {
	temp := t.TempDir()
	original := filepath.Join(temp, "reports")
	moved := filepath.Join(temp, "moved")
	outside := filepath.Join(temp, "outside")
	for _, root := range []string{original, outside} {
		if err := os.MkdirAll(filepath.Join(root, "aa"), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "aa", "keep"), []byte(root), 0600); err != nil {
			t.Fatal(err)
		}
	}
	handle, err := os.OpenRoot(original)
	if err != nil {
		t.Fatal(err)
	}
	defer handle.Close()
	if err := os.Rename(original, moved); err != nil {
		// A Windows root handle denies renaming the open directory (ERROR_SHARING_VIOLATION).
		if runtime.GOOS == "windows" && errors.Is(err, syscall.Errno(32)) {
			empty, removeErr := removeOpenSubagentReports(handle, []string{"aa"})
			if removeErr != nil || !empty {
				t.Fatalf("remove: empty=%v err=%v", empty, removeErr)
			}
			if _, err := os.Stat(filepath.Join(outside, "aa", "keep")); err != nil {
				t.Fatalf("outside child changed: %v", err)
			}
			return
		}
		t.Fatal(err)
	}
	if err := os.Symlink(outside, original); err != nil {
		t.Fatal(err)
	}
	empty, err := removeOpenSubagentReports(handle, []string{"aa"})
	if err != nil || !empty {
		t.Fatalf("remove: empty=%v err=%v", empty, err)
	}
	if _, err := os.Stat(filepath.Join(moved, "aa")); !os.IsNotExist(err) {
		t.Fatalf("original child remains: %v", err)
	}
	if _, err := os.Stat(filepath.Join(outside, "aa", "keep")); err != nil {
		t.Fatalf("outside child changed: %v", err)
	}
}
