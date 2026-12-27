//go:build unix

package controller

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// Each command on an SSH container costs an SSH session and a container exec,
// so the whole reading must be one command, and its two listings must come
// back apart: real git, through the real remote command line and drain.
// Hard-won: #2101: four commands per reading made git-status take 1.8 s at the median.
func TestGitStatusOfAnSSHContainerIsReadInOneCommand(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	// The container is this machine: its engine runs `exec -i <id> <argv>` here.
	installGitStatusPodman(t)
	const id = "0123456789abcdef0123456789abcdef"
	container, err := core.ResourceName(id)
	requireNoError(t, err)
	read := func(directory string) core.SessionGitStatus {
		t.Helper()
		session := RawSessionOn("podman", directory)
		session.State = core.SessionStateRunning
		session.Target = core.TargetLocatorSshPodman{
			Host:             "builder.test",
			ContainerID:      container,
			WorkspaceStorage: core.PodmanWorkspaceLocatorHostPath{Path: "/retained", Helper: []string{}, Resource: "retained"},
		}
		config := ResumeCompatibilityConfig()
		config.Profiles[session.LastProfile] = core.NewHarnessProfile(session.HarnessKind, "/profile")
		config.Targets["podman"] = core.TargetTemplateSshPodman{SSH: core.SshConnection{Host: "builder.test"}}
		calls := 0
		status, _, err := worktreeTestsController(config, session).SessionGitStatus(id, &ctlTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
			calls++
			return localRemoteShell{}.Execute(command)
		}})
		requireNoError(t, err)
		// Only a failed reading asks where Git stopped.
		if calls > 2 || calls != 1 && !strings.HasPrefix(status.Branch, "unavailable: ") {
			t.Errorf("%d commands reached the target, want one plus at most one diagnosis", calls)
		}
		return status
	}
	describe := func(status core.SessionGitStatus) string {
		text := status.Branch
		for _, file := range status.Changed {
			text += fmt.Sprintf("|%s %s", file.Status, file.Path)
			if file.Added != nil && file.Removed != nil {
				text += fmt.Sprintf(" +%d-%d", *file.Added, *file.Removed)
			}
		}
		return text
	}
	expect := func(state, directory, want string) {
		t.Helper()
		if got := describe(read(directory)); got != want {
			t.Errorf("%s: %q, want %q", state, got, want)
		}
	}
	write := func(path, content string) {
		t.Helper()
		requireNoError(t, os.WriteFile(path, []byte(content), 0o644))
	}

	// A path the shell must not read as syntax.
	repository := filepath.Join(t.TempDir(), `it's a "$HOME" 日本`)
	requireNoError(t, os.Mkdir(repository, 0o755))
	expect("plain folder", repository, "not a git checkout")

	// The wording depends on Git's version. A submodule's missing repository
	// does not make the checkout around it a plain folder. It is not one Git
	// cannot read, so Git's message stands (#3292).
	unavailable := func(state, directory string) {
		t.Helper()
		if got := describe(read(directory)); !strings.HasPrefix(got, "unavailable: fatal: ") {
			t.Errorf("%s: %q, want the reason it is unavailable", state, got)
		}
	}
	gone, super := filepath.Join(t.TempDir(), "gone"), filepath.Join(t.TempDir(), "super")
	module := filepath.Join(super, "module")
	requireNoError(t, os.MkdirAll(gone, 0o755))
	write(filepath.Join(gone, ".git"), "gitdir: "+gone+"/unmounted\n")
	unavailable("repository gone", gone)
	requireNoError(t, os.MkdirAll(module, 0o755))
	for _, directory := range []string{module, super} {
		store.TestGit(directory, []string{"init", "--initial-branch=main"})
		store.TestGit(directory, []string{"add", "."})
		store.TestGit(directory, []string{"-c", "user.name=Hel Tests", "-c", "user.email=hel@example.invalid", "commit", "--allow-empty", "-m", "base"})
	}
	requireNoError(t, os.RemoveAll(filepath.Join(module, ".git")))
	write(filepath.Join(module, ".git"), "gitdir: ../.git/modules/module\n")
	unavailable("submodule repository gone", super)

	store.TestGit(repository, []string{"init", "--initial-branch=main"})
	store.TestGit(repository, []string{"config", "user.name", "Hel Tests"})
	store.TestGit(repository, []string{"config", "user.email", "hel@example.invalid"})
	write(filepath.Join(repository, "before.txt"), "one\ntwo\nthree\nfour\n")
	write(filepath.Join(repository, "名前.txt"), "x\n")
	store.TestGit(repository, []string{"add", "名前.txt"})
	expect("no commit", repository, "main|A  名前.txt|?? before.txt")

	store.TestGit(repository, []string{"add", "."})
	store.TestGit(repository, []string{"commit", "-m", "base"})
	expect("clean", repository, "main")

	// The rename comes first in the count listing, whose record then starts
	// with an empty path right after the boundary.
	store.TestGit(repository, []string{"mv", "before.txt", "after.txt"})
	write(filepath.Join(repository, "名前.txt"), "x\ny\n")
	expect("rename", repository, "main|R  after.txt +0-0| M 名前.txt +1-0")

	// More than a pipe holds, on both sides of the boundary.
	bulk := strings.Repeat("d", 150)
	for index := range 600 {
		write(filepath.Join(repository, fmt.Sprintf("%s-%03d", bulk, index)), "new\n")
	}
	store.TestGit(repository, []string{"add", "."})
	status := read(repository)
	added, removed := status.Totals()
	if len(status.Changed) != 602 || added != 601 || removed != 0 {
		t.Errorf("%d files, +%d-%d; want 602 files, +601-0", len(status.Changed), added, removed)
	}
}

func installGitStatusPodman(t *testing.T) {
	engines := t.TempDir()
	t.Setenv("TEST_WORKER", core.TestWorkerExecutable())
	t.Setenv("PATH", engines+string(os.PathListSeparator)+os.Getenv("PATH"))
	requireNoError(t, os.WriteFile(filepath.Join(engines, "podman"), []byte(`#!/bin/sh
shift 3
if [ "$1" = /var/lib/hel/workers/0123456789abcdef0123456789abcdef/hel ]; then
 shift
 exec "$TEST_WORKER" "$@"
fi
exec "$@"
`), 0755))
}

func TestGitStatusNamesTheSubmodulesGitCannotRead(t *testing.T) {
	if rerunUnprivileged(t) {
		return
	}
	installGitStatusPodman(t)
	const id = "0123456789abcdef0123456789abcdef"
	container, err := core.ResourceName(id)
	requireNoError(t, err)
	checkout := t.TempDir()
	for _, dir := range []string{"sub", "other", "."} {
		path := filepath.Join(checkout, dir)
		requireNoError(t, os.MkdirAll(path, 0755))
		store.TestGit(path, []string{"init", "--initial-branch=main"})
		store.TestGit(path, []string{"add", "."})
		store.TestGit(path, []string{"-c", "user.name=Tests", "-c", "user.email=test@example.invalid", "commit", "--allow-empty", "-m", "base"})
	}
	hide := func(dir string) {
		path := filepath.Join(checkout, dir, ".git")
		requireNoError(t, os.RemoveAll(path))
		requireNoError(t, os.WriteFile(path, []byte("gitdir: ../.git/modules/"+dir+"\n"), 0))
	}
	hide("sub")
	session := RawSessionOn("podman", checkout)
	session.State = core.SessionStateRunning
	session.Target = core.TargetLocatorSshPodman{
		Host:             "builder.test",
		ContainerID:      container,
		WorkspaceStorage: core.PodmanWorkspaceLocatorHostPath{Path: "/retained", Helper: []string{}, Resource: "retained"},
	}
	config := ResumeCompatibilityConfig()
	config.Profiles[session.LastProfile] = core.NewHarnessProfile(session.HarnessKind, "/profile")
	config.Targets["podman"] = core.TargetTemplateSshPodman{SSH: core.SshConnection{Host: "builder.test"}}

	read := func(failure *core.CommandOutput, want string) {
		t.Helper()
		calls := 0
		status, _, err := worktreeTestsController(config, session).SessionGitStatus(id, &ctlTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
			calls++
			if calls == 2 && failure != nil {
				if failure.Status == -1 {
					return core.CommandOutput{}, context.DeadlineExceeded
				}
				return *failure, nil
			}
			return localRemoteShell{}.Execute(command)
		}})
		requireNoError(t, err)
		if status.Branch != want || calls != 2 {
			t.Errorf("failure %+v: %q in %d calls, want %q in two", failure, status.Branch, calls, want)
		}
	}
	for _, failure := range []core.CommandOutput{{Status: -1}, {Status: 2, Stderr: []byte("usage")}, {Stdout: []byte("sub\x00\x00")}, {Stdout: []byte("sub")}} {
		read(&failure, "unavailable: fatal: error opening 'sub/.git': Permission denied")
	}
	hide("other")
	read(nil, `unavailable: Git cannot read repositories "other", "sub"`)
}

// Losing the SSH caller must stop the worker and the descendants of its
// current Git command even while the container exec keeps draining output.
func TestGitStatusStopsCancelsGitOnStdinEOF(t *testing.T) {
	repo := t.TempDir()
	git := func(args ...string) string { return store.TestGit(repo, args) }
	git("init", "--initial-branch=main")
	file := filepath.Join(repo, "file")
	requireNoError(t, os.WriteFile(file, []byte("one"), 0644))
	git("add", "file")
	git("-c", "user.name=Tests", "-c", "user.email=test@example.invalid", "commit", "-m", "base")
	// Git stops at a repository in place of the tracked file f whose
	// packed-refs it cannot parse, which is named only once the status of
	// everything else finishes.
	git("update-index", "--add", "--cacheinfo", "100644,"+git("hash-object", "-w", "file")+",f")
	git("init", "f")
	requireNoError(t, os.WriteFile(filepath.Join(repo, "f", ".git", "packed-refs"), []byte("garbage\n"), 0644))

	// The exclusion status compares a modified file of the same size.
	// The filter holds the FIFO open for its lifetime. EOF proves that
	// the filter exited even if its parent has not yet reaped it.
	fifo := filepath.Join(t.TempDir(), "filter")
	requireNoError(t, unix.Mkfifo(fifo, 0600))
	reader, err := unix.Open(fifo, unix.O_RDONLY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	requireNoError(t, err)
	defer func() { requireNoError(t, unix.Close(reader)) }()
	// Prevent an early EOF before Git starts the filter.
	writer, err := os.OpenFile(fifo, os.O_WRONLY|unix.O_NONBLOCK, 0)
	requireNoError(t, err)
	t.Cleanup(func() { _ = writer.Close() })
	t.Setenv("FILTER_FIFO", fifo)
	git("config", "filter.block.clean", `exec 3>"$FILTER_FIFO"; printf x >&3; exec sleep 60`)
	git("config", "filter.block.required", "true")
	requireNoError(t, os.WriteFile(filepath.Join(repo, ".gitattributes"), []byte("/file filter=block\n"), 0644))
	requireNoError(t, os.WriteFile(file, []byte("two"), 0644))
	old := time.Unix(1000000000, 0)
	requireNoError(t, os.Chtimes(file, old, old))

	child, err := core.SupervisedPipeChildSpawn(exec.Command(core.TestWorkerExecutable(), "worker", "git-status-stops", "--repository", repo))
	requireNoError(t, err)
	defer child.Close()
	// Darwin does not support Go read deadlines on named pipes.
	readFilter := func(deadline time.Time) int {
		t.Helper()
		poll := []unix.PollFd{{Fd: int32(reader), Events: unix.POLLIN}}
		for {
			n, err := unix.Poll(poll, int(max(time.Until(deadline).Milliseconds(), 0)))
			if err == unix.EINTR {
				continue
			}
			requireNoError(t, err)
			if n == 0 {
				t.Fatalf("timed out waiting for filter, worker stderr %s", child.Stderr())
			}
			var data [1]byte
			n, err = unix.Read(reader, data[:])
			requireNoError(t, err)
			return n
		}
	}
	if readFilter(time.Now().Add(30*time.Second)) != 1 {
		t.Fatal("filter exited before reporting readiness")
	}
	requireNoError(t, writer.Close())
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	requireNoError(t, child.TakeStdin().Close())
	state, err := child.Wait(ctx)
	if err != nil || state.Success() {
		t.Fatalf("worker after EOF: %v, %v, stderr %s", state, err, child.Stderr())
	}
	deadline, _ := ctx.Deadline()
	if readFilter(deadline) != 0 {
		t.Fatal("expected EOF from the filter")
	}
}
