//go:build unix

package controller

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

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
	engines := t.TempDir()
	requireNoError(t, os.WriteFile(filepath.Join(engines, "podman"), []byte("#!/bin/sh\nshift 3\nexec \"$@\"\n"), 0o755))
	t.Setenv("PATH", engines+string(os.PathListSeparator)+os.Getenv("PATH"))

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
		if calls != 1 && !strings.HasPrefix(status.Branch, "unavailable: ") {
			t.Errorf("%d commands reached the target, want 1", calls)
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

// Git stops reading a checkout with status 128 at a submodule whose .git file
// it cannot open, or whose HEAD it reads from a packed-refs it cannot read,
// and says so with a path that can be the host's. The branch text names the
// submodule from the checkout instead, at whatever depth Git stopped, and
// keeps Git's words when the stop is not a submodule's. Real Git, as a user
// whom file permissions stop, through the container command line.
func TestGitStatusNamesTheSubmodulesGitCannotRead(t *testing.T) {
	if rerunUnprivileged(t) {
		return
	}
	engines := t.TempDir()
	requireNoError(t, os.WriteFile(filepath.Join(engines, "podman"), []byte("#!/bin/sh\nshift 3\nexec \"$@\"\n"), 0o755))
	t.Setenv("PATH", engines+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	const id = "0123456789abcdef0123456789abcdef"
	container, err := core.ResourceName(id)
	requireNoError(t, err)
	git := func(directory string, args ...string) {
		t.Helper()
		store.TestGit(directory, append([]string{"-c", "user.name=Hel Tests", "-c", "user.email=hel@example.invalid", "-c", "protocol.file.allow=always"}, args...))
	}
	committed := func(directory string) {
		t.Helper()
		requireNoError(t, os.MkdirAll(directory, 0o755))
		requireNoError(t, os.WriteFile(filepath.Join(directory, "file"), []byte("one\n"), 0o644))
		git(directory, "init", "--initial-branch=main")
		git(directory, "add", ".")
		git(directory, "commit", "-m", "base")
	}
	upstream := filepath.Join(t.TempDir(), "upstream")
	committed(upstream)
	git(upstream, "pack-refs", "--all")
	for _, test := range []struct {
		state string
		// What to make unreadable, from the checkout.
		unreadable []string
		// The folder of the checkout the session works in.
		folder string
		// What else the checkout has.
		setup func(t *testing.T, checkout string)
		// The checkout's folder name, when not "checkout".
		name string
		// Whether the commands after the status fail to run.
		unreachable bool
		want        string
	}{
		{state: "unreadable .git file", unreadable: []string{"sub/.git"}, want: `unavailable: Git cannot read submodule "sub"`},
		{state: "unreadable packed-refs holding the branch", unreadable: []string{".git/modules/sub/packed-refs"}, want: `unavailable: Git cannot read submodule "sub"`},
		{state: "unreadable Git directory", unreadable: []string{".git/modules/sub"}, want: `unavailable: Git cannot read submodule "sub"`},
		{state: "unreadable nested .git file", unreadable: []string{"sub/inner/.git"}, want: `unavailable: Git cannot read submodule "sub/inner"`},
		{state: "two unreadable .git files", unreadable: []string{"sub/.git", "other/.git"}, want: `unavailable: Git cannot read submodules "other", "sub"`},
		{state: "unreadable .git file seen from a folder", unreadable: []string{"sub/.git"}, folder: "dir", want: `unavailable: Git cannot read submodule "sub"`},
		// Git's own stops, which a submodule's would hide.
		{state: "unreadable index", unreadable: []string{".git/index", "sub/.git"}, want: "unavailable: fatal: .git/index: index file open failed: Permission denied"},
		{state: "unreadable packed-refs of the checkout", unreadable: []string{".git/packed-refs", "sub/.git"}, want: "unavailable: fatal: couldn't read "},
		{state: "unreadable .git file in a checkout whose name ends in a newline", unreadable: []string{"sub/.git"}, name: "checkout\n", want: `unavailable: Git cannot read submodule "sub"`},
		{state: "failing clean filter on a tracked file", unreadable: []string{"sub/.git"}, setup: failingCleanFilter("."), want: "unavailable: error: external filter "},
		{state: "failing clean filter in a readable submodule", setup: failingCleanFilter("sub"), want: "unavailable: error: external filter "},
		{state: "failing clean filter in a submodule beside an unreadable .git file", unreadable: []string{"sub/inner/.git"}, setup: failingCleanFilter("sub"), want: "unavailable: error: external filter "},
		// Asking where Git stopped only refines its message.
		{state: "unreadable .git file and a target that stops answering", unreadable: []string{"sub/.git"}, unreachable: true, want: "unavailable: fatal: error opening 'sub/.git': Permission denied"},
	} {
		t.Run(test.state, func(t *testing.T) {
			checkout := filepath.Join(t.TempDir(), "checkout")
			committed(checkout)
			requireNoError(t, os.Mkdir(filepath.Join(checkout, "dir"), 0o755))
			requireNoError(t, os.WriteFile(filepath.Join(checkout, "dir", "file"), []byte("one\n"), 0o644))
			git(checkout, "submodule", "add", upstream, "sub")
			git(checkout, "submodule", "add", upstream, "other")
			git(filepath.Join(checkout, "sub"), "submodule", "add", upstream, "inner")
			git(filepath.Join(checkout, "sub"), "commit", "-m", "inner")
			git(filepath.Join(checkout, "sub"), "pack-refs", "--all")
			git(checkout, "add", ".")
			git(checkout, "commit", "-m", "submodules")
			git(checkout, "pack-refs", "--all")
			if test.setup != nil {
				test.setup(t, checkout)
			}
			if test.name != "" {
				// Git's submodule command takes no such folder; Git reads one.
				renamed := filepath.Join(filepath.Dir(checkout), test.name)
				requireNoError(t, os.Rename(checkout, renamed))
				checkout = renamed
			}
			for _, path := range test.unreadable {
				path = filepath.Join(checkout, path)
				requireNoError(t, os.Chmod(path, 0))
				t.Cleanup(func() { requireNoError(t, os.Chmod(path, 0o755)) })
			}
			session := RawSessionOn("podman", filepath.Join(checkout, test.folder))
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
				if test.unreachable && calls > 1 {
					return core.CommandOutput{}, context.DeadlineExceeded
				}
				return localRemoteShell{}.Execute(command)
			}})
			requireNoError(t, err)
			if status.Branch != test.want && !(strings.HasSuffix(test.want, " ") && strings.HasPrefix(status.Branch, test.want)) {
				t.Errorf("branch %q, want %q", status.Branch, test.want)
			}
		})
	}
}

// failingCleanFilter makes Git stop with its own error at the tracked file
// of the repository at path in the checkout, which it compares before any
// submodule there: the file keeps its size and gets an older time, so Git
// must filter it to compare it.
func failingCleanFilter(path string) func(t *testing.T, checkout string) {
	return func(t *testing.T, checkout string) {
		t.Helper()
		repository := filepath.Join(checkout, path)
		attributes := filepath.Join(t.TempDir(), "attributes")
		requireNoError(t, os.WriteFile(attributes, []byte("/file filter=broken\n"), 0o644))
		store.TestGit(repository, []string{"config", "core.attributesFile", attributes})
		store.TestGit(repository, []string{"config", "filter.broken.clean", "false"})
		store.TestGit(repository, []string{"config", "filter.broken.required", "true"})
		file := filepath.Join(repository, "file")
		requireNoError(t, os.WriteFile(file, []byte("two\n"), 0o644))
		old := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
		requireNoError(t, os.Chtimes(file, old, old))
	}
}
