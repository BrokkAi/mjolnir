// The `#[cfg(test)]` items of mj-controller/src/controller/worktree.rs, and the
// helpers of its `worktree/tests.rs` that more than one group of tests uses.

package controller

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/mjimport"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// prepareManagedRawWorktree is the `#[cfg(test)]` prepare_managed_raw_worktree:
// plan the session's checkout and create it.
func (c *Controller) prepareManagedRawWorktree(sessionID string, executor core.CommandExecutor) (bool, error) {
	checkout, prepared, err := c.planManagedRawWorktree(sessionID, executor, core.FixedGithubToken(nil))
	if err != nil {
		return false, err
	}
	if prepared {
		if err := checkout.Execute(executor); err != nil {
			return false, err
		}
	}
	return prepared, nil
}

// cleanupNewSessionWorktreeAfterFailure is the `#[cfg(test)]`
// cleanup_new_session_worktree_after_failure. ctx carries the session's worker
// permit, as Rust's `worker_test_scope` does for the closure it runs.
func (c *Controller) cleanupNewSessionWorktreeAfterFailure(ctx context.Context, sessionID string, executor core.CommandExecutor) error {
	session := c.State.Sessions.GetShared(sessionID)
	if session == nil {
		return nil
	}
	checkout, err := c.State.Checkout(sessionID)
	if err != nil {
		return err
	}
	if _, managed := checkout.(core.CheckoutManagedWorktree); !managed {
		return nil
	}
	// A session that never started has a branch Mjolnir just created and
	// nobody has worked on, so the rollback takes the branch too.
	return retireSessionEnvironment(ctx, session, &c.Config, executor, BranchDispositionDelete)
}

// planRawToWorkspace is the `#[cfg(test)]` plan_raw_to_workspace: resolve where
// a raw session's checkout lives and which accepted bundle repository it
// represents. Reads Git; changes nothing.
func planRawToWorkspace(session *core.SessionRecord, executor core.CommandExecutor) (rawToWorkspaceConversion, error) {
	checkout := session.RecordCheckout()
	var project core.ProjectBundleSnapshot
	if session.Project != nil {
		project = *session.Project
	} else {
		projectDirectory, ok := checkout.ProjectDirectory()
		if !ok {
			return rawToWorkspaceConversion{}, errors.New("a raw session has no project directory")
		}
		var repository string
		switch checkout := checkout.(type) {
		case core.CheckoutManagedWorktree:
			repository = checkout.Worktree.SourceRepository
		case core.CheckoutAttached, core.CheckoutBorrowed:
			inspection, err := inspectRawProject(executor, core.ManagedWorktreeTargetLocal{}, projectDirectory)
			if err != nil {
				return rawToWorkspaceConversion{}, err
			}
			repository = inspection.sourceRepository
		default:
			return rawToWorkspaceConversion{}, errors.New("a bundle workspace cannot be converted as a raw checkout")
		}
		repository, err := core.CanonicalRepository(repository)
		if err != nil {
			return rawToWorkspaceConversion{}, err
		}
		destination, ok := core.HostPathFileName(projectDirectory)
		if !ok {
			return rawToWorkspaceConversion{}, errors.New("a raw project directory cannot be the filesystem root")
		}
		project, err = mjimport.Snapshot(&core.ProjectBundle{
			PrimaryRepo: "project",
			Repositories: []core.ProjectRepository{{
				ID:           "project",
				Github:       nil,
				Local:        &repository,
				Destination:  destination,
				GitRef:       nil,
				MbxNamespace: nil,
			}},
		}, executor, false)
		if err != nil {
			return rawToWorkspaceConversion{}, err
		}
	}
	return planRawToWorkspaceWithCheckout(checkout, &project, false, executor)
}

// rawConversionPreview is the `#[cfg(test)]` raw_conversion_preview: describe a
// raw-to-workspace conversion for a person to confirm. Reads Git and asks the
// remote for its default branch; changes nothing.
func rawConversionPreview(session *core.SessionRecord, conversion *rawToWorkspaceConversion, executor core.CommandExecutor) (core.RawConversionPreview, error) {
	return rawConversionPreviewWithCheckout(session, conversion, executor)
}

// rawCheckoutPosition is the `#[cfg(test)]` raw_checkout_position: read where a
// raw session's checkout stands right now, on whichever host owns it.
func rawCheckoutPosition(session *core.SessionRecord, config *core.Config, projectDirectory string, executor core.CommandExecutor) (checkoutPosition, error) {
	checkout := session.RecordCheckout()
	if _, managed := checkout.(core.CheckoutManagedWorktree); !managed {
		checkout = core.CheckoutAttached{Path: projectDirectory}
	}
	return rawCheckoutPositionWithCheckout(session, checkout, config, projectDirectory, false, executor)
}

// addNetworkRemote gives a checkout the network remote a conversion requires.
// Planning never contacts it.
func addNetworkRemote(checkout string) {
	store.TestGit(checkout, []string{"remote", "add", "origin", FixtureFetchURL})
}

func fixtureNetworkSource() core.NetworkGitSource {
	return core.NetworkGitSource{
		FetchURL: FixtureFetchURL,
		PushURLs: []string{FixtureFetchURL},
	}
}

// branchExists is whether the repository still has the session's branch.
func branchExists(repository string, branch string) bool {
	output, err := core.Capture(context.Background(), exec.Command("git", "-C", repository, "show-ref", "--verify", "refs/heads/"+branch))
	if err != nil {
		panic(fmt.Sprintf("run git show-ref in %s: %v", repository, err))
	}
	return output.Status.Success()
}

// commitOnSessionBranch commits one file on the session's branch, inside its
// own checkout.
func commitOnSessionBranch(worktree *core.ManagedWorktree) {
	if err := os.WriteFile(filepath.Join(worktree.WorktreeRoot, "session.txt"), []byte("session\n"), 0o666); err != nil {
		panic(err)
	}
	store.TestGit(worktree.WorktreeRoot, []string{"add", "."})
	store.TestGit(worktree.WorktreeRoot, []string{"commit", "-m", "session work"})
}
