//go:build unix

package controller

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func TestAManagedWorktreeOnAnSSHHostWithHiddenNestedSubmoduleWorkIsNotClean(t *testing.T) {
	runSSHOnThisComputer(t)
	hiddenNestedSubmoduleWorkIsNotClean(t, SSHWorktreeTarget())
}

func TestAManagedWorktreeOnAnSSHHostWhoseSubmoduleHoldsTheOnlyCopyOfWorkIsNotClean(t *testing.T) {
	runSSHOnThisComputer(t)
	onlyCopyInASubmoduleIsNotClean(t, SSHWorktreeTarget())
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

func runSSHOnThisComputer(t *testing.T) {
	t.Helper()
	programs := t.TempDir()
	requireNoError(t, os.WriteFile(filepath.Join(programs, "ssh"), []byte(standInSSH), 0o755))
	t.Setenv("HOST_BIN", programs)
	t.Setenv("PATH", programs+string(os.PathListSeparator)+os.Getenv("PATH"))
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
	for _, test := range []struct {
		name          string
		prepare       func(directory string)
		existing, new bool
	}{
		{name: "branch with a commit", prepare: func(string) {}, existing: true, new: true},
		{name: "branch with no commit", existing: true, prepare: func(directory string) {
			store.TestGit(directory, []string{"checkout", "-q", "--orphan", "pages"})
		}},
		{name: "damaged branch", prepare: func(directory string) {
			branch := store.TestGit(directory, []string{"symbolic-ref", "HEAD"})
			requireNoError(t, os.WriteFile(filepath.Join(directory, ".git", branch), nil, 0o666))
		}},
		{name: "missing tag", prepare: func(directory string) {
			store.TestGit(directory, []string{"symbolic-ref", "HEAD", "refs/tags/missing"})
		}},
		{name: "not a repository", prepare: func(directory string) {
			requireNoError(t, os.RemoveAll(filepath.Join(directory, ".git")))
		}},
		{name: "missing directory", prepare: func(directory string) { requireNoError(t, os.RemoveAll(directory)) }},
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
			if err := controller.ValidateProjectDirectory("builder", directory, host); (err == nil) != test.new {
				t.Errorf("a new session's project: accepted = %t, want %t: %v", err == nil, test.new, err)
			}
		})
	}
}
