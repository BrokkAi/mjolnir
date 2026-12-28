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
	return core.CommandOutput{Status: shell.ProcessState.ExitCode(), Stdout: output.Stdout, Stderr: output.Stderr}, nil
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
	elsewhere := t.TempDir()
	if err := os.Symlink(filepath.Join(root, "foo"), filepath.Join(elsewhere, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(elsewhere, "foo"), 0o755); err != nil {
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
	foo := []string{".", "src/modules/bar", "worktrees/side/modules/in ner"}
	remote := core.ManagedWorktreeTargetSsh{Destination: "host.test"}
	for _, target := range []core.ManagedWorktreeTarget{core.ManagedWorktreeTargetLocal{}, remote} {
		for path, want := range map[string][]string{
			root:                             want,
			filepath.Join(root, "foo") + "/": foo,
			filepath.Join(root, "missing"):   nil,
			filepath.Join(root, "link"):      nil,
			filepath.Join(root, "foo/HEAD"):  nil,
			// The host follows a link before the `..` after it, and a link
			// that a separator ends (#2699).
			elsewhere + "/link/../foo":        foo,
			filepath.Join(root, "link") + "/": foo,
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

// Cleanup deletes what it takes for missing or empty, so a path that this user
// cannot look at must be neither (#2549).
func TestAPathBelowADirectoryThatCannotBeSearchedIsNotMissing(t *testing.T) {
	root := t.TempDir()
	// The second name ends like the message for a missing path.
	names := []string{"repo", "x: No such file or directory"}
	for _, name := range names {
		for _, below := range []string{"objects/pack", "refs/heads"} {
			if err := os.MkdirAll(filepath.Join(root, "locked", name, below), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(root, "locked", name, "HEAD"), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// A directory that holds only files can be listed without searching it.
	logs := filepath.Join(root, "open/repo/logs")
	for _, directory := range []string{logs, filepath.Join(root, "open/repo/objects"), filepath.Join(root, "open/repo/refs")} {
		if err := os.MkdirAll(directory, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, file := range []string{filepath.Join(root, "open/repo/HEAD"), filepath.Join(logs, "HEAD")} {
		if err := os.WriteFile(file, nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("nowhere", filepath.Join(root, "dangling")); err != nil {
		t.Fatal(err)
	}
	// The other user reads these, whatever this one's umask is.
	for _, directory := range []string{filepath.Dir(root), root} {
		if output, err := exec.Command("chmod", "-R", "a+rX", directory).CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, output)
		}
	}
	// Root owns the directories in a root run, so the other user needs its own
	// permission to list them.
	for _, directory := range []string{filepath.Join(root, "locked"), logs} {
		if err := os.Chmod(directory, 0o644); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(directory, 0o755) })
	}

	for _, target := range []core.ManagedWorktreeTarget{core.ManagedWorktreeTargetLocal{}, core.ManagedWorktreeTargetSsh{Destination: "host.test"}} {
		executor := remoteShellExecutor{}
		// Code that runs in this process as root can search every directory, so
		// it must find what is there.
		_, local := target.(core.ManagedWorktreeTargetLocal)
		searchable := local && os.Geteuid() == 0
		check := func(what, path string, found bool, err error) {
			t.Helper()
			if (err == nil) != searchable || found != searchable {
				t.Errorf("%T %s %q: found = %t, %v", target, what, path, found, err)
			}
		}
		for _, name := range names {
			path := filepath.Join(root, "locked", name)
			exists, err := PathExistsOnManagedTarget(executor, target, path)
			check("exists", path, exists, err)
			entryExists, err := PathEntryExistsOnManagedTarget(executor, target, path)
			check("entry exists", path, entryExists, err)
			listed, err := ListPathOnManagedTarget(executor, target, path, "list")
			check("list", path, len(listed) != 0, err)
			gitDirs, err := GitDirsOnManagedTarget(executor, target, path, "find")
			check("Git directories", path, len(gitDirs) != 0, err)
		}
		entryExists, err := PathEntryExistsOnManagedTarget(executor, target, filepath.Join(root, "open"))
		if err != nil || !entryExists {
			t.Errorf("%T existing entry: exists = %t, %v", target, entryExists, err)
		}
		gitDirs, err := GitDirsOnManagedTarget(executor, target, filepath.Join(root, "open"), "find")
		check("Git directories", "open", len(gitDirs) != 0, err)

		for _, name := range []string{"missing", "missing/below", "dangling"} {
			path := filepath.Join(root, name)
			if exists, err := PathExistsOnManagedTarget(executor, target, path); exists || err != nil {
				t.Errorf("%T %s: exists = %t, %v", target, name, exists, err)
			}
			entryExists, err := PathEntryExistsOnManagedTarget(executor, target, path)
			wantEntry := name == "dangling"
			if err != nil || entryExists != wantEntry {
				t.Errorf("%T %s: entry exists = %t, %v; want %t", target, name, entryExists, err, wantEntry)
			}
			listed, err := ListPathOnManagedTarget(executor, target, path, "list")
			if err != nil || (len(listed) != 0) != (name == "dangling") {
				t.Errorf("%T %s: %q, %v", target, name, listed, err)
			}
		}
	}
}

// GNU ls can be told to quote the names it prints (#2613), and BusyBox ls
// prints `?` for each byte outside ASCII in the C locale (#2697). Names from
// an SSH host are the ones there, and completions the ones this computer finds.
func TestNamesFromAnSSHHostAreTheOnesThere(t *testing.T) {
	root := t.TempDir()
	want := []string{".git", " sp ace ", "it's", `dou"ble`, `back\slash`, "café", "$HOME", "*", "-dash", "new\nline"}
	for _, name := range want {
		if err := os.WriteFile(filepath.Join(root, name), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"répertoire", ".hidden"} {
		if err := os.Mkdir(filepath.Join(root, name), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for name, to := range map[string]string{"lien": "répertoire", "dangling": "missing"} {
		if err := os.Symlink(to, filepath.Join(root, name)); err != nil {
			t.Fatal(err)
		}
	}
	want = append(want, "répertoire", ".hidden", "lien", "dangling")
	slices.Sort(want)
	ls, err := exec.LookPath("ls")
	if err != nil {
		t.Fatal(err)
	}
	busybox := t.TempDir()
	if err := os.WriteFile(filepath.Join(busybox, "ls"), []byte("#!/bin/sh\n"+core.PosixQuote(ls)+` "$@" | LC_ALL=C tr -c '\n -~' '?'`+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	// The other user reads these, whatever this one's umask is.
	for _, directory := range []string{filepath.Dir(root), filepath.Dir(busybox)} {
		if output, err := exec.Command("chmod", "-R", "a+rX", directory).CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, output)
		}
	}
	host := core.SshTarget{Destination: "host.test"}
	for _, setting := range [][2]string{{"QUOTING_STYLE", "shell-always"}, {"QUOTING_STYLE", "c"}, {"PATH", busybox + ":" + os.Getenv("PATH")}, {"SHELLOPTS", "noglob"}, {"BASHOPTS", "failglob"}, {"CDPATH", "/"}} {
		t.Run(setting[0]+"="+setting[1], func(t *testing.T) {
			t.Setenv(setting[0], setting[1])
			names, err := ListPathOnManagedTarget(remoteShellExecutor{}, core.ManagedWorktreeTargetSsh{Destination: host.Destination}, root, "list")
			slices.Sort(names)
			if err != nil || !slices.Equal(names, want) {
				t.Errorf("listed %q, %v; want %q", names, err, want)
			}
			for _, prefix := range []string{root + "/", root + "/caf", root + "/r", root + "/.h", root + "/*", root + "/répertoire/", filepath.Dir(root) + "/0"} {
				for _, kind := range []core.CompletionKind{core.CompletionKindAny, core.CompletionKindDirectories} {
					completions, err := core.SSHCompletions(&host, prefix, kind, remoteShellExecutor{})
					if local := core.LocalCompletions(prefix, kind); err != nil || !slices.Equal(completions, local) {
						t.Errorf("completions of %s (%v): %q, %v; this computer finds %q", prefix, kind, completions, err, local)
					}
				}
			}
		})
	}
}
