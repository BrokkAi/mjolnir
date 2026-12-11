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
