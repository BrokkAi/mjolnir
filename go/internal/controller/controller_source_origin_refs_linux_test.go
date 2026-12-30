//go:build linux

package controller

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// Git keeps a refspec's bytes as written, and a branch name need not be
// UTF-8. Another remote's such refspec still contests the refs it maps, so
// it is read, not refused. Linux stores the name as bytes; APFS and NTFS
// cannot hold the ref the refspec names.
func TestAnotherRemotesNonUTF8RefspecLeavesOriginsBranchesUsable(t *testing.T) {
	upstream := sourceOriginUpstream(t)
	source := sourceOriginCheckout(t, upstream, nil, nil)
	config, err := os.OpenFile(filepath.Join(source, ".git", "config"), os.O_APPEND|os.O_WRONLY, 0)
	requireNoError(t, err)
	_, err = config.WriteString("[remote \"other\"]\n\turl = /nonexistent\n\tfetch = +refs/heads/caf\xe9:refs/remotes/other/caf\xe9\n")
	requireNoError(t, err)
	requireNoError(t, config.Close())

	branch, commit, err := managedCloneStartingCommit(source, nil)
	requireNoError(t, err)
	if want := store.TestGit(upstream, []string{"rev-parse", "master"}); branch != "master" || commit != want {
		t.Fatalf("starting point = %s at %s, want master at %s", branch, commit, want)
	}

	base := store.TestGit(source, []string{"rev-parse", "HEAD"})
	checkout := core.ManagedWorktree{
		Kind:                   core.ManagedCheckoutKindClone,
		SourceProjectDirectory: source,
		SourceRepository:       source,
		WorktreeRoot:           filepath.Join(source, ".mj/clones/non-utf8"),
		Branch:                 "master",
		Target:                 core.ManagedWorktreeTargetLocal{},
		BaseCommit:             &base,
	}
	requireNoError(t, createManagedClone(core.ProcessExecutor{}, &checkout, nil))
	if got := store.TestGit(checkout.WorktreeRoot, []string{"rev-parse", "refs/remotes/origin/feature"}); got != store.TestGit(upstream, []string{"rev-parse", "feature"}) {
		t.Fatalf("clone's origin/feature = %s", got)
	}

	for _, message := range []string{"one", "two"} {
		store.TestGit(source, append(sourceOriginIdentity, "commit", "-q", "--allow-empty", "-m", message))
	}
	inspection, err := checkpoint.InspectRawMove(checkpoint.SystemGit{}, core.ProcessExecutor{}, source, checkpoint.CheckoutOwnershipRaw(nil))
	requireNoError(t, err)
	if count := inspection.UnpushedCommits; count != 2 {
		t.Fatalf("unpushed commits = %d, want 2", count)
	}
}
