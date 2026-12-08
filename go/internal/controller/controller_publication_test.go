// Port of the `#[cfg(test)]` module of mj-controller/src/controller/publication.rs.

package controller

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// Hard-won: plan review of d8b2a19: legacy publication reader judged OriginDelta archives by empty legacy fields
func TestStoppedOriginDeltaWithStagedChangesStaysUnknownAtAPublishedHead(t *testing.T) {
	source := CommittedRepository(t)
	remote := t.TempDir()
	archiveDir := t.TempDir()
	origin := remote
	store.TestGit(source, []string{"clone", "--bare", ".", origin})
	store.TestGit(source, []string{"remote", "add", "origin", origin})
	base := store.TestGit(source, []string{"rev-parse", "HEAD"})
	advertised := store.TestGit(source, []string{"ls-remote", "origin", "refs/heads/*"})
	published := false
	for _, line := range strings.Split(advertised, "\n") {
		if strings.HasPrefix(line, base) {
			published = true
		}
	}
	if !published {
		t.Fatalf("the remote does not advertise %s: %q", base, advertised)
	}
	id := "0123456789abcdef0123456789abcdef"
	checkout := core.ManagedWorktree{
		Kind:                   core.ManagedCheckoutKindClone,
		SourceProjectDirectory: source,
		SourceRepository:       source,
		WorktreeRoot:           filepath.Join(source, ".mj/clones", id),
		Branch:                 "master",
		Target:                 core.ManagedWorktreeTargetLocal{},
		BaseCommit:             &base,
	}
	repository, err := checkpoint.CollectGitMetadataSnapshot(
		checkpoint.SystemGit{},
		source,
		&checkpoint.GitCollectionSpec{
			ID:                  "project",
			RelativeDestination: "project",
			History:             checkpoint.GitHistoryModeNoBundle{},
			OriginOverride:      nil,
		},
	)
	requireNoError(t, err)
	requireNoError(t, os.WriteFile(filepath.Join(source, "nested/file.txt"), []byte("staged draft\n"), 0o666))
	store.TestGit(source, []string{"add", "nested/file.txt"})
	snapshot, err := checkpoint.CaptureWorkspaceSnapshot(
		checkpoint.SystemGit{},
		source,
		checkpoint.CheckoutOwnershipManaged(),
		filepath.Join(archiveDir, "origin-delta.pack"),
		checkpoint.CaptureConsent{
			MoveKeep:   nil,
			Untracked:  core.UntrackedConsent{},
			Operations: core.OperationConsent{},
		},
		nil,
	)
	requireNoError(t, err)
	if snapshot.Metadata.WorkingState == nil {
		t.Fatal("the capture has no working state")
	}
	repository.Metadata.BaseCommit = ""
	repository.Metadata.SavedRefs = map[string]string{}
	repository.Metadata.OriginDelta = &snapshot.Metadata
	repository.OriginDeltaPack = snapshot.Pack
	input := CheckpointArchiveInput(id, 0, []checkpoint.RepositorySnapshot{repository}, nil)
	checkpointArg := WriteCheckpointArchiveInput(archiveDir, id, input)
	session := RawSessionOn("localhost", checkout.WorktreeRoot)
	session.ManagedWorktree = &checkout
	session.Checkpoint = &checkpointArg
	refreshed, ok := RefreshStoppedClonePublicationForWorktree(&session, &checkout)
	if !ok {
		t.Fatal("no publication assessment")
	}
	if refreshed.State != core.PublicationStateUnknown {
		t.Fatalf("state = %q, want unknown", refreshed.State)
	}
	if refreshed.Reason == nil || *refreshed.Reason != "new-format publication assessment is not implemented yet" {
		t.Fatalf("reason = %v", refreshed.Reason)
	}
}

func TestRetainedClonePublicationRechecksRemoteAndUncommittedFiles(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("#1292: a local managed checkout runs mkdir and requires POSIX paths")
	}
	skipWhenUnported(t, func() {
		source := CommittedRepository(t)
		remote := t.TempDir()
		archiveDir := t.TempDir()
		store.TestGit(remote, []string{"init", "--bare", "--initial-branch=master"})
		store.TestGit(source, []string{"remote", "add", "origin", remote})
		store.TestGit(source, []string{"push", "-u", "origin", "master"})
		id := "0123456789abcdef0123456789abcdef"
		base := store.TestGit(source, []string{"rev-parse", "HEAD"})
		checkout := core.ManagedWorktree{
			Kind:                   core.ManagedCheckoutKindClone,
			SourceProjectDirectory: source,
			SourceRepository:       source,
			WorktreeRoot:           filepath.Join(source, ".mj/clones", id),
			Branch:                 "master",
			Target:                 core.ManagedWorktreeTargetLocal{},
			BaseCommit:             &base,
		}
		requireNoError(t, createManagedWorktree(core.ProcessExecutor{}, &checkout, nil, primaryCheckoutRequirementAny))
		session := RawSessionOn("localhost", checkout.WorktreeRoot)
		session.ManagedWorktree = &checkout
		assess := func() core.PublicationAssessment {
			snapshot, err := checkpoint.CollectGitSnapshot(
				checkpoint.SystemGit{},
				checkout.WorktreeRoot,
				&checkpoint.GitCollectionSpec{
					ID:                  "project",
					RelativeDestination: "project",
					History:             checkpoint.GitHistoryModeCloneFrom(base),
					OriginOverride:      nil,
				},
			)
			requireNoError(t, err)
			input := CheckpointArchiveInput(id, 0, []checkpoint.RepositorySnapshot{snapshot}, nil)
			checkpointArg := WriteCheckpointArchiveInput(archiveDir, id, input)
			retained := session
			retained.State = core.SessionStateStopped
			retained.Checkpoint = &checkpointArg
			assessment, ok := RefreshStoppedClonePublicationForWorktree(&retained, &checkout)
			if !ok {
				t.Fatal("no publication assessment")
			}
			return assessment
		}
		if state := assess().State; state != core.PublicationStatePublished {
			t.Fatalf("state = %q, want published", state)
		}
		requireNoError(t, os.WriteFile(filepath.Join(checkout.WorktreeRoot, "nested/file.txt"), []byte("new work\n"), 0o666))
		store.TestGit(checkout.WorktreeRoot, []string{"commit", "-am", "new work"})
		if state := assess().State; state != core.PublicationStateUnknown {
			t.Fatalf("state = %q, want unknown", state)
		}
		store.TestGit(checkout.WorktreeRoot, []string{"push"})
		if state := assess().State; state != core.PublicationStatePublished {
			t.Fatalf("state = %q, want published", state)
		}
		separatePush := t.TempDir()
		store.TestGit(separatePush, []string{"init", "--bare", "--initial-branch=master"})
		store.TestGit(checkout.WorktreeRoot, []string{"config", "remote.origin.pushurl", separatePush})
		if state := assess().State; state != core.PublicationStateUnknown {
			t.Fatalf("state = %q, want unknown", state)
		}
		store.TestGit(checkout.WorktreeRoot, []string{"push"})
		if state := assess().State; state != core.PublicationStateUnknown {
			t.Fatalf("state = %q, want unknown", state)
		}
		requireNoError(t, os.WriteFile(filepath.Join(checkout.WorktreeRoot, "new-untracked.txt"), []byte("draft\n"), 0o666))
		dirty := assess()
		if dirty.State != core.PublicationStateUnpublished {
			t.Fatalf("state = %q, want unpublished", dirty.State)
		}
		if !dirty.Dirty {
			t.Fatal("an untracked file is not dirty")
		}
		store.TestGit(checkout.WorktreeRoot, []string{"stash", "push", "--include-untracked", "-m", "draft"})
		stashed := assess()
		if stashed.State != core.PublicationStateUnpublished {
			t.Fatalf("state = %q, want unpublished", stashed.State)
		}
		if !stashed.Stashed {
			t.Fatal("a stash is not stashed")
		}
	})
}
