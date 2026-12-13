//go:build windows

package workerbin

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestRemoveSubagentReportsRefusesWindowsJunction(t *testing.T) {
	temp := t.TempDir()
	outside := filepath.Join(temp, "outside")
	if err := os.MkdirAll(filepath.Join(outside, "agents", "aa"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, row := range []struct{ name, root, link, destination string }{
		{"root", filepath.Join(temp, "root", ".mj-agents"), filepath.Join(temp, "root", ".mj-agents"), filepath.Join(outside, "agents")},
		{"parent", filepath.Join(temp, "parent", ".mj", "agents"), filepath.Join(temp, "parent", ".mj"), outside},
		{"project-root", filepath.Join(temp, "project", ".mj", "agents"), filepath.Join(temp, "project", ".mj", "agents"), filepath.Join(outside, "agents")},
	} {
		t.Run(row.name, func(t *testing.T) {
			if err := os.MkdirAll(filepath.Dir(row.link), 0700); err != nil {
				t.Fatal(err)
			}
			output, err := core.RunCapturingStdout(exec.Command("cmd", "/c", "mklink", "/J", row.link, row.destination))
			if err != nil || !output.Status.Success() {
				t.Fatalf("mklink: %v %s %s", err, output.Stdout, output.Stderr)
			}
			for _, root := range []string{row.root, row.root + string(os.PathSeparator)} {
				parsed, err := parseCli([]string{"hel", "worker", "remove-subagent-reports", "--root", root, "--expected-root", root, "--child", "aa"})
				if err != nil {
					t.Fatal(err)
				}
				if err := runCommand(context.Background(), parsed.command, nil); err == nil {
					t.Fatalf("accepted junction at %q", root)
				}
			}
			if _, err := os.Stat(filepath.Join(outside, "agents", "aa")); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestRemoveSubagentReportsRefusesWindowsSymlink(t *testing.T) {
	temp := t.TempDir()
	outside := filepath.Join(temp, "outside")
	if err := os.MkdirAll(filepath.Join(outside, "aa"), 0700); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(temp, ".mj-agents")
	if err := os.Symlink(outside, root); err != nil {
		t.Skipf("creating Windows symlinks unavailable: %v", err)
	}
	parsed, err := parseCli([]string{"hel", "worker", "remove-subagent-reports", "--root", root, "--expected-root", root, "--child", "aa"})
	if err != nil {
		t.Fatal(err)
	}
	if err := runCommand(context.Background(), parsed.command, nil); err == nil {
		t.Fatal("accepted symbolic-link root")
	}
	if _, err := os.Stat(filepath.Join(outside, "aa")); err != nil {
		t.Fatal(err)
	}
}

func TestRemoveSubagentReportsUnlinksChildJunction(t *testing.T) {
	temp := t.TempDir()
	outside := filepath.Join(temp, "outside")
	root := filepath.Join(temp, ".mj-agents")
	if err := os.MkdirAll(outside, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "keep"), []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	output, err := core.RunCapturingStdout(exec.Command("cmd", "/c", "mklink", "/J", filepath.Join(root, "aa"), outside))
	if err != nil || !output.Status.Success() {
		t.Fatalf("mklink: %v %s %s", err, output.Stdout, output.Stderr)
	}
	parsed, err := parseCli([]string{"hel", "worker", "remove-subagent-reports", "--root", root, "--expected-root", root, "--child", "aa"})
	if err != nil {
		t.Fatal(err)
	}
	if err := runCommand(context.Background(), parsed.command, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(outside, "keep")); err != nil {
		t.Fatal(err)
	}
}
