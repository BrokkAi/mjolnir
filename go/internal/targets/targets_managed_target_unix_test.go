//go:build unix

package targets

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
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

func TestGitDirectoriesAreFoundWhateverTheirNames(t *testing.T) {
	root := t.TempDir()
	repository := func(name string) string {
		t.Helper()
		directory := filepath.Join(root, name)
		for _, below := range []string{"objects", "refs/remotes/origin", "logs"} {
			if err := os.MkdirAll(filepath.Join(directory, below), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		for _, file := range []string{"HEAD", "logs/HEAD", "refs/remotes/origin/HEAD"} {
			if err := os.WriteFile(filepath.Join(directory, file), nil, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		return name
	}
	want := []string{repository("HEAD"), repository("objects"), repository("refs"), repository("\nleading\n"), repository("foo"), repository("foo/src/modules/bar"), repository("foo/worktrees/side/modules/in ner")}
	slices.Sort(want)
	if err := os.Rename(filepath.Join(root, "objects/refs"), filepath.Join(root, "objects/reftable")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("foo", filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	unreadable := filepath.Join(root, "foo", "hidden")
	if err := os.Mkdir(unreadable, 0o755); err != nil {
		t.Fatal(err)
	}
	// The other user reads these, whatever this one's umask is.
	for _, directory := range []string{filepath.Dir(root), root} {
		if output, err := exec.Command("chmod", "-R", "a+rX", directory).CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, output)
		}
	}
	find := func(target core.ManagedWorktreeTarget, path string) ([]string, error) {
		found, err := GitDirsOnManagedTarget(remoteShellExecutor{}, target, path, "find")
		slices.Sort(found)
		return found, err
	}
	remote := core.ManagedWorktreeTargetSsh{Destination: "host.test"}
	for _, target := range []core.ManagedWorktreeTarget{core.ManagedWorktreeTargetLocal{}, remote} {
		for path, want := range map[string][]string{
			root:                             want,
			filepath.Join(root, "foo") + "/": {".", "src/modules/bar", "worktrees/side/modules/in ner"},
			filepath.Join(root, "missing"):   nil,
			filepath.Join(root, "link"):      nil,
			filepath.Join(root, "foo/HEAD"):  nil,
		} {
			if found, err := find(target, path); err != nil || !slices.Equal(found, want) {
				t.Fatalf("%T %q: %q, %v; want %q", target, path, found, err, want)
			}
		}
	}
	if err := os.Chmod(unreadable, 0o111); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(unreadable, 0o755) })
	if found, err := find(remote, root); err == nil {
		t.Fatalf("a directory that cannot be read: %q", found)
	}
}
