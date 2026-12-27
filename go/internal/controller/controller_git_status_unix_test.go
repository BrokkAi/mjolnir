//go:build unix

package controller

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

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
		status, err := worktreeTestsController(config, session).SessionGitStatus(id, &ctlTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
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
	// does not make the checkout around it a plain folder, and is named.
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
	expect("submodule repository gone", super, `unavailable: Git cannot read submodule "module"`)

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
		status, err := worktreeTestsController(config, session).SessionGitStatus(id, &ctlTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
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
	read(nil, `unavailable: Git cannot read submodules "other", "sub"`)
}
