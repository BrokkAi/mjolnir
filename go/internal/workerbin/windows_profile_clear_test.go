package workerbin

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestClearWindowsProfileWorkerCommandPreservesProtectedPaths(t *testing.T) {
	home := t.TempDir()
	for _, name := range []string{"skills/.system/keep", "skills/user/remove", "config.toml"} {
		path := filepath.Join(home, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("fixture"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	parsed, err := parseCli([]string{"hel", "worker", "clear-windows-profile", "--home", home, "--clear", "skills", "--clear", "config.toml", "--protected", "skills/.system"})
	if err != nil {
		t.Fatal(err)
	}
	if err := runCommand(context.Background(), parsed.command, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(home, "skills", ".system", "keep")); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"skills/user", "config.toml"} {
		if _, err := os.Stat(filepath.Join(home, filepath.FromSlash(name))); !os.IsNotExist(err) {
			t.Fatalf("stale %s: %v", name, err)
		}
	}
}

func TestEnsureDirectoryAcceptsReportOptions(t *testing.T) {
	directory := filepath.Join(t.TempDir(), "reports", "child")
	parsed, err := parseCli([]string{"hel", "worker", "ensure-directory", "--path", directory, "--print-absolute"})
	if err != nil {
		t.Fatal(err)
	}
	command, ok := parsed.command.(commandWorker).command.(workerCommandEnsureDirectory)
	if !ok || !command.printAbsolute || command.path != directory {
		t.Fatalf("command = %#v", parsed.command)
	}
	if err := runCommand(context.Background(), parsed.command, nil); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(directory); err != nil || !info.IsDir() {
		t.Fatalf("report directory: %v", err)
	}
}

func TestRemoveWorkerRootFileCommand(t *testing.T) {
	root := t.TempDir()
	file := filepath.Join(root, "notice")
	if err := os.WriteFile(file, []byte("notice"), 0600); err != nil {
		t.Fatal(err)
	}
	parsed, err := parseCli([]string{"hel", "worker", "remove-worker-root-file", "--root", root, "--name", "notice"})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := runCommand(context.Background(), parsed.command, nil); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatalf("notice remains: %v", err)
	}
	if err := os.Mkdir(file, 0700); err != nil {
		t.Fatal(err)
	}
	if err := runCommand(context.Background(), parsed.command, nil); err == nil {
		t.Fatal("removed a directory")
	}
}

func TestRemoveSubagentReportsCommand(t *testing.T) {
	root := filepath.Join(t.TempDir(), ".mj", "agents")
	for _, id := range []string{"aa", "bb"} {
		if err := os.MkdirAll(filepath.Join(root, id), 0700); err != nil {
			t.Fatal(err)
		}
	}
	parsed, err := parseCli([]string{"hel", "worker", "remove-subagent-reports", "--root", root, "--expected-root", root, "--child", "aa"})
	if err != nil {
		t.Fatal(err)
	}
	if err := runCommand(context.Background(), parsed.command, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "aa")); !os.IsNotExist(err) {
		t.Fatalf("removed child: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "bb")); err != nil {
		t.Fatalf("sibling: %v", err)
	}
}
