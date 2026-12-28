//go:build unix

package controller

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

func TestAManagedWorktreeOnAnSSHHostWithHiddenNestedSubmoduleWorkIsNotClean(t *testing.T) {
	runSSHOnThisComputer(t)
	hiddenNestedSubmoduleWorkIsNotClean(t, SSHWorktreeTarget())
}

func TestAManagedWorktreeOnAnSSHHostWhoseSubmoduleHoldsTheOnlyCopyOfWorkIsNotClean(t *testing.T) {
	runSSHOnThisComputer(t)
	onlyCopyInASubmoduleIsNotClean(t, SSHWorktreeTarget())
}

func TestMoveBackToADeletedSSHWorktree(t *testing.T) {
	runSSHOnThisComputer(t)
	checkMoveBackToADeletedWorktree(t, "ssh-bare")
}

func TestADeletedWorktreeOnAnSSHHostIsRecreatedWithoutTouchingOthers(t *testing.T) {
	runSSHOnThisComputer(t)
	checkRecreatingADeletedWorktree(t, SSHWorktreeTarget())
}

func TestTearingDownADeletedWorktreeOnAnSSHHostKeepsItsSubmoduleRepositories(t *testing.T) {
	runSSHOnThisComputer(t)
	checkTearingDownADeletedWorktreeKeepsItsSubmoduleRepositories(t, SSHWorktreeTarget())
}

// `git submodule add` creates the repository before it refuses such a name.
func TestAnUnsavedCommitOnAnSSHHostIsFoundInASubmoduleWhoseNameHoldsNewlines(t *testing.T) {
	runSSHOnThisComputer(t)
	checkout := filepath.Join(t.TempDir(), "checkout")
	store.TestGit(filepath.Dir(checkout), []string{"clone", CommittedRepository(t), checkout})
	modules := t.TempDir()
	gitDir := filepath.Join(modules, "\na\nb")
	requireNoError(t, os.Rename(filepath.Join(checkout, ".git"), gitDir))
	expect := func(want bool) {
		t.Helper()
		unsaved, err := gitDirsHoldUnsavedCommits(core.ProcessExecutor{}, SSHWorktreeTarget(), modules, "")
		requireNoError(t, err)
		if unsaved != want {
			t.Fatalf("unsaved = %t, want %t", unsaved, want)
		}
	}
	expect(false)
	store.TestGit(gitDir, []string{"--work-tree=.", "-c", "user.name=Hel Tests", "-c", "user.email=hel@example.invalid", "commit", "--allow-empty", "-m", "work"})
	expect(true)
}

func TestManagedCloneAnchorsLocalOriginPathsContainingNewlines(t *testing.T) {
	root := t.TempDir()
	origin := filepath.Join(root, "origin\nrepository.git")
	seed := CommittedRepository(t)
	store.TestGit(root, []string{"clone", "--bare", seed, origin})
	parent := store.TestGit(origin, []string{"rev-parse", "HEAD"})
	store.TestGit(origin, []string{"branch", "later", parent})

	for _, variant := range []string{"absolute", "relative", "multiple"} {
		t.Run(variant, func(t *testing.T) {
			source := filepath.Join(root, "source-"+variant)
			store.TestGit(root, []string{"clone", "--no-local", origin, source})
			configured, want := origin, origin
			if variant == "relative" {
				var err error
				configured, err = filepath.Rel(source, origin)
				requireNoError(t, err)
				want = source + "/" + configured
			}
			store.TestGit(source, []string{"remote", "set-url", "origin", configured})
			urls := []string{want}
			if variant == "multiple" {
				const secondary = "https://example.com/secondary.git"
				store.TestGit(source, []string{"remote", "set-url", "--add", "origin", secondary})
				urls = append(urls, secondary)
			}

			clone := cloneWithConfiguredOrigin(t, source)
			checkManagedOriginURLs(t, clone, urls...)
			if out := worktreeTestsCapture(t, clone, "fetch", "origin", "refs/heads/later"); !out.Status.Success() {
				t.Fatalf("fetch from newline path %q: %s", origin, out.Stderr)
			}
			if got := store.TestGit(clone, []string{"rev-parse", "FETCH_HEAD"}); got != parent {
				t.Fatalf("fetched %q, want %q", got, parent)
			}
		})
	}
}

func checkManagedOriginURLs(t *testing.T, clone string, urls ...string) {
	t.Helper()
	out := worktreeTestsCapture(t, clone, "config", "--null", "--get-all", "remote.origin.url")
	if !out.Status.Success() {
		t.Fatalf("read origin URLs: %s", out.Stderr)
	}
	if got, want := string(out.Stdout), strings.Join(urls, "\x00")+"\x00"; got != want {
		t.Fatalf("origin URLs = %q, want %q", got, want)
	}
}

func TestManagedClonePreservesTildeOrigin(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	for _, url := range []string{"~/mirror.git", "~user/mirror.git"} {
		t.Run(url, func(t *testing.T) {
			source := CommittedRepository(t)
			store.TestGit(source, []string{"remote", "add", "origin", url})
			clone := cloneWithConfiguredOrigin(t, source)
			checkManagedOriginURLs(t, clone, url)
			if url == "~/mirror.git" {
				mirror := filepath.Join(home, "mirror.git")
				store.TestGit(home, []string{"clone", "--bare", source, mirror})
				store.TestGit(clone, []string{"fetch", "origin", "HEAD"})
				store.TestGit(clone, []string{"push", "origin", "HEAD:refs/heads/pushed"})
				if got, want := store.TestGit(mirror, []string{"rev-parse", "refs/heads/pushed"}), store.TestGit(source, []string{"rev-parse", "HEAD"}); got != want {
					t.Fatalf("pushed %q, want %q", got, want)
				}
			}
		})
	}
}

func runSSHOnThisComputer(t *testing.T) {
	t.Helper()
	programs := t.TempDir()
	requireNoError(t, os.WriteFile(filepath.Join(programs, "ssh"), []byte(standInSSH), 0o755))
	t.Setenv("HOST_BIN", programs)
	t.Setenv("PATH", programs+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// unprivilegedExecutor runs a command as a user whom file permissions stop,
// which they do not when this user is root. It runs the command line meant for
// an SSH host on this computer, with what a host adds to its standard error.
// That user's home is home.
type unprivilegedExecutor struct {
	core.ProcessExecutor
	home string
}

const sshHostNoise = "*** Authorized users only. Permission denied to others. ***\n"

func (executor unprivilegedExecutor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	run := exec.Command(command.Program, command.Args...)
	noise := ""
	if command.Program == "ssh" {
		run, noise = exec.Command("sh", "-c", command.Args[len(command.Args)-1]), sshHostNoise
	}
	run.Dir = "/"
	if os.Geteuid() == 0 {
		run.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: 65534, Gid: 65534}}
	}
	run.Env = otherUserGitEnvironment(os.Environ(), executor.home)
	output, err := core.Capture(context.Background(), run)
	if err != nil {
		return core.CommandOutput{}, err
	}
	return core.CommandOutput{Status: run.ProcessState.ExitCode(), Stdout: output.Stdout, Stderr: append([]byte(noise), output.Stderr...)}, nil
}

// otherUserGitEnvironment is environment for Git run as another user: none
// of the variables through which Git reads configuration, which can name
// files only this user can read (#2884), and no system file. Git looks for
// the global files where it does for any user, under that user's home and
// XDG_CONFIG_HOME (#2895).
func otherUserGitEnvironment(environment []string, home string) []string {
	environment = slices.DeleteFunc(slices.Clone(environment), func(variable string) bool {
		return strings.HasPrefix(variable, "HOME=") || strings.HasPrefix(variable, "GIT_CONFIG=") || strings.HasPrefix(variable, "GIT_CONFIG_")
	})
	return append(environment, "HOME="+home, "GIT_CONFIG_NOSYSTEM=1")
}

func TestTheOtherUserGetsNoGitConfigurationFromTheEnvironment(t *testing.T) {
	kept := []string{"XDG_CONFIG_HOME=/x", "PATH=/bin", "GIT_CONFIGURATOR=1", "HOMEPAGE=/p"}
	environment := append([]string{"HOME=/home/me", "GIT_CONFIG=/f", "GIT_CONFIG_GLOBAL=/f", "GIT_CONFIG_SYSTEM=/f", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_PARAMETERS='include.path=/f'", "GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=include.path", "GIT_CONFIG_VALUE_0=/f"}, kept...)
	want := append(slices.Clone(kept), "HOME=/home/other", "GIT_CONFIG_NOSYSTEM=1")
	if got := otherUserGitEnvironment(environment, "/home/other"); !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

// Git leaves out what it cannot read and calls the rest clean, and cleanup
// deletes a clean worktree (#2549).
func TestAManagedWorktreeThatGitCannotReadIsNotClean(t *testing.T) {
	// Neither user has global configuration unless a case gives the other one
	// some.
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(os.DevNull, "none"))
	write := func(path string) {
		requireNoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		requireNoError(t, os.WriteFile(path, []byte("unsaved\n"), 0o644))
	}
	type answer struct{ dirty, unknown bool }
	// Git LFS and other clean filters write to standard error as they read a
	// file, and Git still exits with status 0 (#2740).
	noisyFilter := func(t *testing.T, worktree string) {
		store.TestGit(worktree, []string{"config", "filter.noisy.clean", "echo 'filtering a file' >&2; cat"})
		common := store.TestGit(worktree, []string{"rev-parse", "--path-format=absolute", "--git-common-dir"})
		requireNoError(t, os.WriteFile(filepath.Join(common, "info", "attributes"), []byte("* filter=noisy\n"), 0o644))
		// Git reads a file through its filter when its time differs from the index's.
		later := time.Now().Add(time.Hour)
		requireNoError(t, os.Chtimes(filepath.Join(worktree, ".gitmodules"), later, later))
	}
	unreadableConfiguration := func(t *testing.T, _ string) {
		config := filepath.Join(t.TempDir(), "config")
		requireNoError(t, os.MkdirAll(filepath.Join(config, "git"), 0o755))
		requireNoError(t, os.Chmod(config, 0))
		t.Cleanup(func() { _ = os.Chmod(config, 0o755) })
		t.Setenv("XDG_CONFIG_HOME", config)
	}
	for _, test := range []struct {
		state string
		// The folder in the worktree that gets the mode.
		folder string
		mode   os.FileMode
		work   []string
		// What else the worktree or its user has.
		setup func(t *testing.T, worktree string)
		want  answer
	}{
		{state: "nothing unsaved", want: answer{}},
		{state: "nothing unsaved and a clean filter that writes to standard error", setup: noisyFilter, want: answer{}},
		{state: "nothing unsaved and configuration Git cannot read", setup: unreadableConfiguration, want: answer{}},
		{state: "a changed file in a folder that cannot be searched and a clean filter that writes to standard error", folder: "nested", mode: 0o600, work: []string{"nested/file.txt"}, setup: noisyFilter, want: answer{unknown: true}},
		{state: "a new file in a folder that cannot be listed and a clean filter that writes to standard error", folder: "new", work: []string{"new/file"}, setup: noisyFilter, want: answer{unknown: true}},
		{state: "a changed file in a folder that cannot be searched", folder: "nested", mode: 0o600, work: []string{"nested/file.txt"}, want: answer{unknown: true}},
		{state: "a new file in a folder that cannot be listed", folder: "new", work: []string{"new/file"}, want: answer{unknown: true}},
		{state: "a new file in a submodule below a folder that cannot be searched", folder: "lib", mode: 0o600, work: []string{"lib/sub/new"}, want: answer{unknown: true}},
		{state: "a worktree below a folder that cannot be searched", folder: "..", mode: 0o600, work: []string{"new"}, want: answer{unknown: true}},
		{state: "a new file beside a folder that cannot be searched", folder: "nested", mode: 0o600, work: []string{"new"}, want: answer{dirty: true}},
	} {
		for host, target := range map[string]core.ManagedWorktreeTarget{"local": core.ManagedWorktreeTargetLocal{}, "SSH": SSHWorktreeTarget()} {
			t.Run(test.state+"/"+host, func(t *testing.T) {
				submodule, repository, home := CommittedRepository(t), CommittedRepository(t), t.TempDir()
				store.TestGit(repository, []string{"-c", "protocol.file.allow=always", "submodule", "add", submodule, "lib/sub"})
				store.TestGit(repository, []string{"commit", "-m", "add a submodule"})
				worktree := core.ManagedWorktree{
					Kind:                   core.ManagedCheckoutKindWorktree,
					SourceProjectDirectory: repository,
					SourceRepository:       repository,
					WorktreeRoot:           filepath.Join(repository, ".mj/worktrees/unreadable"),
					Branch:                 "mj/unreadable",
					Target:                 core.ManagedWorktreeTargetLocal{},
				}
				requireNoError(t, createManagedWorktree(core.ProcessExecutor{}, &worktree, nil, primaryCheckoutRequirementClean, nil))
				store.TestGit(worktree.WorktreeRoot, []string{"-c", "protocol.file.allow=always", "submodule", "update", "--init"})
				worktree.Target = target
				for _, path := range test.work {
					write(filepath.Join(worktree.WorktreeRoot, path))
				}
				if test.setup != nil {
					test.setup(t, worktree.WorktreeRoot)
				}
				if os.Geteuid() == 0 {
					// Git refuses another user's repository.
					requireNoError(t, filepath.WalkDir(filepath.Dir(repository), func(path string, _ fs.DirEntry, err error) error {
						if err != nil {
							return err
						}
						return os.Lchown(path, 65534, 65534)
					}))
				}
				if test.folder != "" {
					folder := filepath.Join(worktree.WorktreeRoot, test.folder)
					requireNoError(t, os.Chmod(folder, test.mode))
					t.Cleanup(func() { _ = os.Chmod(folder, 0o755) })
				}

				dirty, err := managedWorktreeCheckoutIsDirty(unprivilegedExecutor{home: home}, &worktree)
				if got := (answer{dirty, err != nil}); got != test.want {
					t.Fatalf("got %+v, want %+v: %v", got, test.want, err)
				}
			})
		}
	}
}

// Work in a session can leave its branch with no commit, and the session must
// still open its checkout on an SSH host. A project for a new session there
// needs one, and a HEAD that cannot be read is refused for both.
func TestASessionsOwnSSHCheckoutMayHaveABranchWithNoCommit(t *testing.T) {
	host := &ctlTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
		if command.Program != "ssh" {
			t.Errorf("program = %q, want ssh", command.Program)
		}
		shell := core.NewCommandSpec("sh", []string{"-c", command.Args[len(command.Args)-1]})
		return core.ProcessExecutor{}.Execute(&shell)
	}}
	config := core.DefaultConfig()
	config.Targets["builder"] = core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "builder"}}
	t.Run("tracking a deleted remote", func(t *testing.T) {
		directory := CommittedRepository(t)
		store.TestGit(directory, []string{"remote", "add", "origin", "https://github.com/acme/repo.git"})
		branch := store.TestGit(directory, []string{"branch", "--show-current"})
		store.TestGit(directory, []string{"config", "branch." + branch + ".remote", "missing"})
		controller := worktreeTestsController(config, RawSessionOn("builder", directory))
		err := controller.ValidateProjectDirectory("builder", directory, host)
		refusal, ok := core.RefusalOf(err)
		if !ok || refusal.Kind() != core.RefusalKindPrecondition || !errors.As(err, new(core.LocalRemoteRepair)) {
			t.Fatalf("expected tracking repair refusal, got %v", err)
		}
		// The refusal's own sentence is all a client reads.
		want := "Branch " + branch + " tracks missing remote missing. Set its tracking remote to origin."
		if refusal.Message() != want {
			t.Errorf("refusal = %q, want %q", refusal.Message(), want)
		}
	})
	t.Run("Git missing", func(t *testing.T) {
		directory := t.TempDir()
		controller := worktreeTestsController(config, RawSessionOn("builder", directory))
		unavailable := &ctlTestExecutor{execute: func(*core.CommandSpec) (core.CommandOutput, error) {
			return core.CommandOutput{Status: 127, Stderr: []byte("git: command not found")}, nil
		}}
		err := controller.ValidateProjectDirectory("builder", directory, unavailable)
		if _, ok := core.RefusalOf(err); ok || !errors.As(err, new(core.ProjectWithoutGitHeadError)) {
			t.Errorf("expected private Git failure, got %v", err)
		}
	})
	for _, test := range []struct {
		name                   string
		prepare                func(directory string)
		existing, new, refused bool
		// refusal is the words of a refusal that is not about HEAD.
		refusal string
	}{
		{name: "branch with a commit", prepare: func(string) {}, existing: true, new: true},
		{name: "branch with no commit", refused: true, existing: true, prepare: func(directory string) {
			store.TestGit(directory, []string{"checkout", "-q", "--orphan", "pages"})
		}},
		{name: "damaged branch", prepare: func(directory string) {
			branch := store.TestGit(directory, []string{"symbolic-ref", "HEAD"})
			requireNoError(t, os.WriteFile(filepath.Join(directory, ".git", branch), nil, 0o666))
		}},
		{name: "missing tag", refused: true, prepare: func(directory string) {
			store.TestGit(directory, []string{"symbolic-ref", "HEAD", "refs/tags/missing"})
		}},
		{name: "not a repository", refused: true, prepare: func(directory string) {
			requireNoError(t, os.RemoveAll(filepath.Join(directory, ".git")))
		}},
		{name: "missing directory", refused: true, prepare: func(directory string) { requireNoError(t, os.RemoveAll(directory)) }},
		{name: "folder whose .git is bare", refused: true, prepare: func(directory string) {
			store.TestGit(directory, []string{"config", "core.bare", "true"})
		}, refusal: "the directory is a bare Git repository or a Git directory, not a checkout; choose the directory of a checkout"},
	} {
		t.Run(test.name, func(t *testing.T) {
			directory := CommittedRepository(t)
			store.TestGit(directory, []string{"remote", "add", "origin", "https://github.com/acme/repo.git"})
			test.prepare(directory)
			session := RawSessionOn("builder", directory)
			controller := worktreeTestsController(config, session)
			if err := controller.validateExistingProjectDirectory(&session, "builder", directory, host); (err == nil) != test.existing {
				t.Errorf("the session's own checkout: accepted = %t, want %t: %v", err == nil, test.existing, err)
			}
			err := controller.ValidateProjectDirectory("builder", directory, host)
			refusal, ok := core.RefusalOf(err)
			if ok != test.refused || ok && refusal.Kind() != core.RefusalKindUnusable {
				t.Fatalf("unexpected refusal classification: %v", err)
			}
			if test.name == "missing tag" {
				message := refusal.MessageIn(l10n.For("fr"))
				if message == refusal.Message() || !strings.Contains(message, "HEAD") || strings.Contains(message, directory) || strings.Contains(message, "refs/tags/missing") {
					t.Errorf("expected localized HEAD guidance without the private path or ref, got %q", message)
				}
			}
			if test.refusal != "" {
				if refusal.Message() != test.refusal {
					t.Errorf("refusal = %q, want %q", refusal.Message(), test.refusal)
				}
			} else if test.refused && test.name != "missing directory" && !errors.As(err, new(core.ProjectWithoutGitHeadError)) {
				t.Errorf("lost HEAD diagnostic: %v", err)
			}
			if (err == nil) != test.new {
				t.Errorf("a new session's project: accepted = %t, want %t: %v", err == nil, test.new, err)
			}
		})
	}
}

// rerunUnprivileged runs the test again as a user whom file permissions stop,
// since they do not stop root. It reports whether it did.
func rerunUnprivileged(t *testing.T) bool {
	t.Helper()
	if os.Geteuid() != 0 || os.Getenv("MJ_TEST_UNPRIVILEGED") != "" {
		return false
	}
	dir, err := os.MkdirTemp("", "controller-")
	requireNoError(t, err)
	t.Cleanup(func() { requireNoError(t, os.RemoveAll(dir)) })
	requireNoError(t, os.Chmod(dir, 0o755))
	executable, err := os.Executable()
	requireNoError(t, err)
	program, err := os.ReadFile(executable)
	requireNoError(t, err)
	binary := filepath.Join(dir, "test")
	requireNoError(t, os.WriteFile(binary, program, 0o755))
	requireNoError(t, os.Chmod(binary, 0o755))
	home, tmp := filepath.Join(dir, "home"), filepath.Join(dir, "tmp")
	for _, path := range []string{home, tmp} {
		requireNoError(t, os.Mkdir(path, 0o700))
		requireNoError(t, os.Chmod(path, os.ModeSticky|0o777))
	}
	run := exec.Command(binary, "-test.run=^"+t.Name()+"$", "-test.v", "-test.count=1")
	run.Dir = dir
	run.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: 65534, Gid: 65534}}
	run.Env = append(otherUserGitEnvironment(os.Environ(), home), "MJ_TEST_UNPRIVILEGED=1", "TMPDIR="+tmp, "XDG_CONFIG_HOME="+filepath.Join(os.DevNull, "none"))
	output, err := core.RunWithInput(run, nil)
	requireNoError(t, err)
	t.Logf("%s%s", output.Stdout, output.Stderr)
	if !output.Status.Success() {
		t.Fatal(output.Status)
	}
	return true
}

// A directory that cannot be searched says nothing about whether the
// checkout is there, so the planner reports a failure, not a refusal.
func TestRawConversionPermissionFailureStaysInternal(t *testing.T) {
	if rerunUnprivileged(t) {
		return
	}
	repo, _, _ := CheckoutWithNetworkRemote(t)
	parent := t.TempDir()
	path := filepath.Join(parent, "checkout")
	requireNoError(t, os.Rename(repo, path))
	session := acceptedRawSession(t, path)
	requireNoError(t, os.Chmod(parent, 0))
	t.Cleanup(func() { requireNoError(t, os.Chmod(parent, 0o700)) })
	if _, err := os.Stat(path); !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("stat of the checkout gave %v, want permission denied", err)
	}
	_, err := planRawToWorkspaceForSession(&session, session.RecordCheckout(), &core.Config{}, core.ProcessExecutor{})
	if _, refused := core.RefusalOf(err); err == nil || refused {
		t.Fatalf("want a plain failure, got %v", err)
	}
}

func TestDeletingAnSSHWorktreeRespectsBranchesHeldByGitOperations(t *testing.T) {
	runSSHOnThisComputer(t)
	checkDeletingAWorktreeRespectsBranchesHeldByGitOperations(t, SSHWorktreeTarget())
}

func TestManagedWorktreeBranchInUseThroughSymbolicRefsOnSSH(t *testing.T) {
	runSSHOnThisComputer(t)
	checkManagedWorktreeBranchInUseThroughSymbolicRefs(t, SSHWorktreeTarget())
}

func TestTheBranchInUseCheckOnAnSSHHostAgreesWithGitOnWorktreeStates(t *testing.T) {
	runSSHOnThisComputer(t)
	checkTheBranchInUseCheckAgreesWithGitOnWorktreeStates(t, SSHWorktreeTarget())
}

// Git removes and creates an operation's files as it ends and starts, and
// removes a registration with its worktree, at any moment of a scan of an SSH
// host. What is there and cannot be read still fails the scan.
func TestTheWorktreeStateScanOnAnSSHHostSkipsWhatGitRemovesAndRefusesWhatItCannotRead(t *testing.T) {
	realCat, err := exec.LookPath("cat")
	requireNoError(t, err)
	const remove = `rm -rf -- "$target"; exec "$real" "$@"`
	for _, test := range []struct {
		name string
		// When cat reads target, a path in the worktrees folder, or a file
		// below it, it runs action instead, with $real the real cat.
		target, action string
		// unreadable, a path in the worktrees folder, gets mode.
		unreadable string
		mode       os.FileMode
		// released is whether a-other's state is gone after the scan.
		released, fails bool
	}{
		{name: "an operation file Git removes", target: "a-other/rebase-merge/head-name", action: remove, released: true},
		{name: "a registration Git removes", target: "a-other", action: remove, released: true},
		{name: "an operation file Git creates", target: "a-other/rebase-apply/head-name",
			action: `"$real" "$@" && exit; status=$?; mkdir -p -- "${target%/*}"; echo refs/heads/a-other >"$target"; exit "$status"`},
		{name: "an operation file that fails as it is read", target: "a-other/rebase-merge/head-name",
			action: `printf 'cat: %s: Input/output error\n' "$target" >&2; rm -f -- "$target"; exit 1`, fails: true},
		{name: "an operation file that cannot be read", unreadable: "a-other/rebase-merge/head-name", fails: true},
		{name: "a registration that cannot be searched", unreadable: "a-other", fails: true},
		{name: "a registrations folder that cannot be listed", unreadable: ".", mode: 0o300, fails: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			repository := CommittedRepository(t)
			common := store.TestGit(repository, []string{"rev-parse", "--path-format=absolute", "--git-common-dir"})
			for _, name := range []string{"a-other", "z-kept"} {
				store.TestGit(repository, []string{"branch", name})
				store.TestGit(repository, []string{"worktree", "add", "--detach", filepath.Join(t.TempDir(), name), "HEAD"})
				headName := filepath.Join(common, "worktrees", name, "rebase-merge", "head-name")
				requireNoError(t, os.MkdirAll(filepath.Dir(headName), 0o755))
				requireNoError(t, os.WriteFile(headName, []byte("refs/heads/"+name+"\n"), 0o644))
			}
			var executor core.CommandExecutor = core.ProcessExecutor{}
			if test.target != "" {
				runSSHOnThisComputer(t)
				programs := t.TempDir()
				requireNoError(t, os.WriteFile(filepath.Join(programs, "cat"), []byte("#!/bin/sh\n"+
					"real='"+realCat+"' target='"+filepath.Join(common, "worktrees", test.target)+"'\n"+
					"for path; do :; done\n"+
					"case $path in \"$target\" | \"$target\"/*) ;; *) exec \"$real\" \"$@\" ;; esac\n"+
					test.action+"\n"), 0o755))
				t.Setenv("PATH", programs+string(os.PathListSeparator)+os.Getenv("PATH"))
			} else {
				if os.Geteuid() == 0 {
					requireNoError(t, filepath.WalkDir(filepath.Dir(repository), func(path string, _ fs.DirEntry, err error) error {
						if err != nil {
							return err
						}
						return os.Lchown(path, 65534, 65534)
					}))
				}
				unreadable := filepath.Join(common, "worktrees", test.unreadable)
				requireNoError(t, os.Chmod(unreadable, test.mode))
				t.Cleanup(func() { _ = os.Chmod(unreadable, 0o755) })
				executor = unprivilegedExecutor{home: t.TempDir()}
			}

			dirs, err := targets.ReadWorktreeGitDirsOnManagedTarget(executor, SSHWorktreeTarget(), common, "scan the worktrees")
			if test.fails {
				if err == nil {
					t.Fatal("the scan read past a file it could not read")
				}
				return
			}
			requireNoError(t, err)
			if held := core.WorktreeGitDirsHolding(dirs, "refs/heads/a-other"); (len(held) == 0) != test.released {
				t.Errorf("a-other holds its branch: %+v", held)
			}
			if held := core.WorktreeGitDirsHolding(dirs, "refs/heads/z-kept"); len(held) != 1 {
				t.Errorf("the scan stopped early: %+v", dirs)
			}
		})
	}
}

func TestManagedCloneRelativeOriginOnSSH(t *testing.T) {
	runSSHOnThisComputer(t)
	checkManagedCloneRelativeOrigin(t, SSHWorktreeTarget())
}
