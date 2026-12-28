package worker

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func monitorFixtureFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0755); err != nil {
		t.Fatal(err)
	}
}

const monitorFakeGit = "#!/bin/sh\n: > \"$GIT_RAN\"\nprintf '%s\\n' \"$GIT_EXEC_PATH\"\n"

func TestMonitorGitBash(t *testing.T) {
	other := t.TempDir()
	for _, name := range []string{"sh.exe", "bash.exe"} {
		monitorFixtureFile(t, filepath.Join(other, "bin", name), "")
	}
	layouts := []string{"cmd", "bin", "ucrt64/bin", "mingw64/bin", "mingw32/bin", "clangarm64/bin", "CmD", "MiNgW64/BiN", "launcher"}
	if runtime.GOOS != "windows" {
		layouts = append(layouts, "symlink")
	}
	for _, layout := range layouts {
		t.Run(layout, func(t *testing.T) {
			root := t.TempDir()
			want := filepath.Join(root, "bin", "bash.exe")
			monitorFixtureFile(t, want, "")
			dir := filepath.Join(root, layout)
			if layout == "launcher" || layout == "symlink" {
				dir = filepath.Join(root, "cmd")
			}
			git := filepath.Join(dir, "git.exe")
			monitorFixtureFile(t, git, monitorFakeGit)
			path := dir
			switch layout {
			case "launcher":
				launcher := t.TempDir()
				monitorFixtureFile(t, filepath.Join(launcher, shellEnvironmentMarker), "")
				bin := filepath.Join(launcher, "bin")
				monitorFixtureFile(t, filepath.Join(bin, "git.exe"), monitorFakeGit)
				monitorFixtureFile(t, filepath.Join(bin, "bash.exe"), "")
				path = bin + string(os.PathListSeparator) + dir
			case "symlink":
				path = t.TempDir()
				if err := os.Symlink(git, filepath.Join(path, "git.exe")); err != nil {
					t.Fatal(err)
				}
			}
			ran := filepath.Join(root, "ran")
			got, err := monitorGitBash(map[string]string{"PATH": path, "GIT_RAN": ran, "GIT_EXEC_PATH": filepath.Join(other, "mingw64", "libexec", "git-core")})
			if _, statErr := os.Stat(ran); !errors.Is(statErr, os.ErrNotExist) {
				t.Errorf("expected git.exe to remain unexecuted, marker stat error = %v", statErr)
			}
			if err != nil {
				t.Fatal(err)
			}
			actual, err := os.Stat(got)
			if err != nil {
				t.Fatal(err)
			}
			expected, err := os.Stat(want)
			if err != nil {
				t.Fatal(err)
			}
			if !os.SameFile(actual, expected) {
				t.Errorf("got %q, want %q", got, want)
			}
		})
	}
}

func TestMonitorGitBashMissing(t *testing.T) {
	for _, problem := range []string{"missing git", "missing bash", "bash is directory"} {
		t.Run(problem, func(t *testing.T) {
			bin := filepath.Join(t.TempDir(), "bin")
			bash := filepath.Join(bin, "bash.exe")
			if problem == "missing git" {
				monitorFixtureFile(t, bash, "")
			} else {
				monitorFixtureFile(t, filepath.Join(bin, "git.exe"), monitorFakeGit)
				if problem == "bash is directory" {
					if err := os.Mkdir(bash, 0755); err != nil {
						t.Fatal(err)
					}
				}
			}
			if _, err := monitorGitBash(map[string]string{"PATH": bin, "GIT_RAN": filepath.Join(bin, "ran")}); err == nil || !strings.Contains(err.Error(), "Git for Windows bash") {
				t.Fatalf("expected Git for Windows bash error, got %v", err)
			}
		})
	}
}
