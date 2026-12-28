//go:build linux

package controller

import (
	"path/filepath"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// A branch name and a worktree's path need not be UTF-8, and `git worktree
// list` prints both as raw bytes. Another worktree's such names must not
// stop the check of a session branch (#3434). Linux stores the names as
// bytes; APFS and NTFS cannot hold them.
func TestTheBranchInUseCheckReadsOtherWorktreesNonUTF8Names(t *testing.T) {
	checkTheBranchInUseCheckReadsOtherWorktreesNonUTF8Names(t, core.ManagedWorktreeTargetLocal{})
}

func TestTheBranchInUseCheckOnAnSSHHostReadsOtherWorktreesNonUTF8Names(t *testing.T) {
	runSSHOnThisComputer(t)
	checkTheBranchInUseCheckReadsOtherWorktreesNonUTF8Names(t, SSHWorktreeTarget())
}

func checkTheBranchInUseCheckReadsOtherWorktreesNonUTF8Names(t *testing.T, target core.ManagedWorktreeTarget) {
	t.Helper()
	for _, checkedOut := range []bool{false, true} {
		repository := CommittedRepository(t)
		other := filepath.Join(t.TempDir(), "other-\xff")
		store.TestGit(repository, []string{"worktree", "add", "-b", "feat-\xff", other, "HEAD"})
		store.TestGit(repository, []string{"worktree", "lock", "--reason", "caf\xe9", other})
		store.TestGit(repository, []string{"branch", "mj/session"})
		if checkedOut {
			store.TestGit(repository, []string{"worktree", "add", filepath.Join(t.TempDir(), "session"), "mj/session"})
		}
		worktree := core.ManagedWorktree{SourceRepository: repository, Branch: "mj/session", Target: target}
		used, err := managedWorktreeBranchIsCheckedOut(core.ProcessExecutor{}, &worktree, false)
		if err != nil {
			t.Errorf("checked out %v: %v", checkedOut, err)
		} else if used != checkedOut {
			t.Errorf("checked out %v: the check says %v", checkedOut, used)
		}
	}
}
