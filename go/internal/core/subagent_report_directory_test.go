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
	if err := InstallDirectoryLink(outside, original); err != nil {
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

func TestReportWalkRejectsReplacedDirectoryIdentity(t *testing.T) {
	for _, parts := range [][]string{{".mj", "agents"}, {".mj-agents"}} {
		t.Run(strings.Join(parts, "/"), func(t *testing.T) {
			base := t.TempDir()
			parentPath := base
			if len(parts) == 2 {
				parentPath = filepath.Join(base, parts[0])
				if err := os.Mkdir(parentPath, 0700); err != nil {
					t.Fatal(err)
				}
			}
			name := parts[len(parts)-1]
			dir := filepath.Join(parentPath, name)
			other := filepath.Join(base, "other")
			for _, path := range []string{dir, other} {
				if err := os.MkdirAll(filepath.Join(path, "aa"), 0700); err != nil {
					t.Fatal(err)
				}
			}
			parent, err := os.OpenRoot(parentPath)
			if err != nil {
				t.Fatal(err)
			}
			defer parent.Close()
			info, err := parent.Lstat(name)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(dir, dir+"-old"); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(dir, 0700); err != nil {
				t.Fatal(err)
			}
			opened, err := openCheckedReportDirectory(parent, name, info)
			if err == nil {
				opened.Close()
				t.Fatal("accepted different directory")
			}
			if err := os.Remove(dir); err != nil {
				t.Fatal(err)
			}
			if err := InstallDirectoryLink(other, dir); err != nil {
				t.Fatal(err)
			}
			opened, err = openCheckedReportDirectory(parent, name, info)
			if err == nil {
				opened.Close()
				t.Fatal("accepted redirected directory")
			}
			for _, path := range []string{filepath.Join(other, "aa"), filepath.Join(dir+"-old", "aa")} {
				if _, err := os.Stat(path); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestReportPruningOnlyRemovesDirectories(t *testing.T) {
	base := t.TempDir()
	for _, suffix := range []string{ReportRootDir, ProjectReportRootDir} {
		root := filepath.Join(base, filepath.FromSlash(suffix))
		if err := RemoveSubagentReports(root, root, []string{"aa"}); err != nil {
			t.Fatalf("missing root: %v", err)
		}
		if err := os.MkdirAll(filepath.Join(root, "aa"), 0700); err != nil {
			t.Fatal(err)
		}
		if err := RemoveSubagentReports(root, root, []string{"aa"}); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Lstat(root); !os.IsNotExist(err) {
			t.Fatalf("empty root remains: %v", err)
		}
		if err := os.WriteFile(root, []byte("keep"), 0600); err != nil {
			t.Fatal(err)
		}
		parent, err := os.OpenRoot(filepath.Dir(root))
		if err != nil {
			t.Fatal(err)
		}
		verifiedPath := filepath.Join(filepath.Dir(root), "verified")
		if err := os.Mkdir(verifiedPath, 0700); err != nil {
			t.Fatal(err)
		}
		verified, err := os.OpenRoot(verifiedPath)
		if err != nil {
			t.Fatal(err)
		}
		err = removeEmptyReportDirectory(parent, verified, filepath.Base(root))
		verified.Close()
		parent.Close()
		if err == nil {
			t.Fatal("pruned a replacement file")
		}
		if _, err := os.Stat(root); err != nil {
			t.Fatal(err)
		}
	}
}

func TestReportRemovalRequiresRecordedAnchor(t *testing.T) {
	base := t.TempDir()
	trusted := filepath.Join(base, "trusted", ".mj", "agents")
	other := filepath.Join(base, "other", ".mj", "agents")
	for _, root := range []string{trusted, other} {
		if err := os.MkdirAll(filepath.Join(root, "aa"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := RemoveSubagentReports(other, trusted, []string{"aa"}); err == nil {
		t.Fatal("accepted another project's report root")
	}
	if _, err := os.Stat(filepath.Join(other, "aa")); err != nil {
		t.Fatal(err)
	}
}

func TestReportRemovalAcceptsRecordedAnchorAlias(t *testing.T) {
	base := t.TempDir()
	project := filepath.Join(base, "project")
	alias := filepath.Join(base, "alias")
	root := filepath.Join(project, ".mj", "agents")
	if err := os.MkdirAll(filepath.Join(root, "aa"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := InstallDirectoryLink(project, alias); err != nil {
		t.Fatal(err)
	}
	if err := RemoveSubagentReports(root, filepath.Join(alias, ".mj", "agents"), []string{"aa"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "aa")); !os.IsNotExist(err) {
		t.Fatalf("child remains: %v", err)
	}
}
