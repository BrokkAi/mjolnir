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
