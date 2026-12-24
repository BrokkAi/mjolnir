//go:build unix

package targets

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// remoteShellExecutor runs the command line meant for an SSH host on this
// computer. Root can read every directory, so it runs it as another user.
type remoteShellExecutor struct{ core.ProcessExecutor }

func (remoteShellExecutor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	shell := exec.Command("sh", "-c", command.Args[len(command.Args)-1])
	shell.Dir = "/"
	if os.Geteuid() == 0 {
		shell.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: 65534, Gid: 65534}}
	}
	output, err := core.Capture(context.Background(), shell)
	if err != nil {
		return core.CommandOutput{}, err
	}
	status := 0
	if !output.Status.Success() {
		status = 1
	}
	return core.CommandOutput{Status: status, Stdout: output.Stdout, Stderr: output.Stderr}, nil
}

func TestListingADirectoryOnAnSSHHostKeepsNamesWholeAndReportsFailure(t *testing.T) {
	root := t.TempDir()
	list := func(path string) ([]string, error) {
		names, err := ListPathOnManagedTarget(remoteShellExecutor{}, core.ManagedWorktreeTargetSsh{Destination: "host.test"}, path, "list "+path)
		slices.Sort(names)
		return names, err
	}
	expect := func(path string, want ...string) {
		t.Helper()
		names, err := list(path)
		if err != nil || !slices.Equal(names, want) {
			t.Fatalf("%q: %q, %v; want %q", path, names, err, want)
		}
	}
	for _, directory := range []string{filepath.Dir(root), root} {
		if err := os.Chmod(directory, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	expect(root)
	expect(filepath.Join(root, "missing"))
	names := []string{"\nleading", "-n", "..two", ".hidden", "a\nb", "back\\slash", "plain"}
	for _, name := range names {
		if err := os.WriteFile(filepath.Join(root, name), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("nowhere", filepath.Join(root, "~dangling")); err != nil {
		t.Fatal(err)
	}
	expect(root, append(names, "~dangling")...)
	for _, name := range []string{"a\nb", "~dangling"} {
		expect(filepath.Join(root, name), filepath.Join(root, name))
	}

	// The names in it can be used, but not listed.
	if err := os.Chmod(root, 0o111); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(root, 0o755) })
	if names, err := list(root); err == nil || !strings.Contains(err.Error(), "ermission denied") {
		t.Fatalf("an unreadable directory: %q, %v", names, err)
	}
}
