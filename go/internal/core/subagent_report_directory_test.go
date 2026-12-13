package core

import (
	"os"
	"path/filepath"
	"strings"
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
