package controller

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func publicationClone(t *testing.T) core.SessionRecord {
	t.Helper()
	source, origin := CommittedRepository(t), t.TempDir()
	store.TestGit(origin, []string{"init", "--bare", "--initial-branch=master"})
	store.TestGit(source, []string{"remote", "add", "origin", origin})
	store.TestGit(source, []string{"push", "-u", "origin", "master"})
	base := store.TestGit(source, []string{"rev-parse", "HEAD"})
	id := "0123456789abcdef0123456789abcdef"
	root := filepath.Join(source, ".mj/clones", id)
	session := RawSessionOn("localhost", root)
	session.ManagedWorktree = &core.ManagedWorktree{
		Kind:                   core.ManagedCheckoutKindClone,
		SourceProjectDirectory: source,
		SourceRepository:       source,
		WorktreeRoot:           root,
		Branch:                 "master",
		Target:                 core.ManagedWorktreeTargetLocal{},
		BaseCommit:             &base,
	}
	return session
}

func checkPublication(t *testing.T, session *core.SessionRecord, want core.PublicationState) core.PublicationAssessment {
	t.Helper()
	config := core.DefaultConfig()
	result, err := AssessClonePublication(session, session.ManagedWorktree, &config)
	requireNoError(t, err)
	if result.State != want || result.RecoverySHA256 != session.RecoverySHA256() || result.CheckedAt == "" {
		reason := ""
		if result.Reason != nil {
			reason = *result.Reason
		}
		t.Fatalf("assessment = %+v (%s), want %s for %s", result, reason, want, session.RecoverySHA256())
	}
	return result
}

// Hard-won: plan review of d8b2a19: legacy publication reader judged OriginDelta archives by empty legacy fields
func TestStoppedOriginDeltaWithStagedChangesAtAPublishedHead(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	session := publicationClone(t)
	source := session.ManagedWorktree.SourceRepository
	PublicationTestDeltaArchive(t.TempDir(), &session)
	checkPublication(t, &session, core.PublicationStatePublished)
	requireNoError(t, os.WriteFile(filepath.Join(source, "nested/file.txt"), []byte("staged draft\n"), 0o666))
	store.TestGit(source, []string{"add", "nested/file.txt"})
	PublicationTestDeltaArchive(t.TempDir(), &session)
	if !checkPublication(t, &session, core.PublicationStateUnpublished).Dirty {
		t.Fatal("staged changes were missed")
	}
}

func TestPublicationFollowsRemoteAncestryButRequiresTheSavedTag(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	session := publicationClone(t)
	source := session.ManagedWorktree.SourceRepository
	store.TestGit(source, []string{"tag", "keep"})
	PublicationTestDeltaArchive(t.TempDir(), &session)
	// A pushed commit doesn't prove that its local tag was published.
	checkPublication(t, &session, core.PublicationStateUnknown)
	store.TestGit(source, []string{"commit", "--allow-empty", "-m", "advance master"})
	store.TestGit(source, []string{"push", "origin", "master", "refs/tags/keep"})
	checkPublication(t, &session, core.PublicationStatePublished)
	store.TestGit(source, []string{"push", "--force", "origin", "HEAD:refs/tags/keep"})
	checkPublication(t, &session, core.PublicationStateUnknown)
}

func TestPublicationIgnoresLocalReplacementAncestry(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	session := publicationClone(t)
	source := session.ManagedWorktree.SourceRepository
	store.TestGit(source, []string{"commit", "--allow-empty", "-m", "published tip"})
	store.TestGit(source, []string{"push"})
	store.TestGit(source, []string{"checkout", "-b", "private", "HEAD~1"})
	store.TestGit(source, []string{"commit", "--allow-empty", "-m", "local work"})
	PublicationTestDeltaArchive(t.TempDir(), &session)
	// A replacement in the source checkout makes private look like
	// an ancestor of master without publishing it to the remote.
	store.TestGit(source, []string{"replace", "--graft", "master", "private"})
	store.TestGit(source, []string{"merge-base", "--is-ancestor", "private", "master"})
	checkPublication(t, &session, core.PublicationStateUnknown)

	// Git still reads legacy grafts even with --no-replace-objects.
	store.TestGit(source, []string{"replace", "-d", "master"})
	tip := store.TestGit(source, []string{"rev-parse", "master"})
	local := store.TestGit(source, []string{"rev-parse", "private"})
	info := filepath.Join(source, ".git", "info")
	requireNoError(t, os.MkdirAll(info, 0o755))
	requireNoError(t, os.WriteFile(filepath.Join(info, "grafts"), []byte(tip+" "+local+"\n"), 0o600))
	checkPublication(t, &session, core.PublicationStateUnknown)
}

func TestPublicationRejectsAmbiguousOrigin(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	session := publicationClone(t)
	source := session.ManagedWorktree.SourceRepository
	origin := store.TestGit(source, []string{"remote", "get-url", "origin"})
	store.TestGit(source, []string{"commit", "--allow-empty", "-m", "absent from saved origin"})
	PublicationTestDeltaArchive(t.TempDir(), &session)
	// ls-remote contacts the first URL, while config --get returns the last.
	other := t.TempDir()
	store.TestGit(other, []string{"init", "--bare"})
	store.TestGit(source, []string{"push", other, "master"})
	store.TestGit(source, []string{"remote", "set-url", "origin", other})
	store.TestGit(source, []string{"remote", "set-url", "--add", "origin", origin})
	checkPublication(t, &session, core.PublicationStateUnknown)
}

func TestPublicationKeepsEditsInLinkedWorktrees(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	session := publicationClone(t)
	source := session.ManagedWorktree.SourceRepository
	linked := filepath.Join(t.TempDir(), "linked")
	store.TestGit(source, []string{"worktree", "add", "-b", "lane", linked, "HEAD"})
	requireNoError(t, os.WriteFile(filepath.Join(linked, "nested/file.txt"), []byte("linked draft\n"), 0o666))
	PublicationTestDeltaArchive(t.TempDir(), &session)
	if !checkPublication(t, &session, core.PublicationStateUnpublished).Dirty {
		t.Fatal("local changes in a linked worktree were missed")
	}
}

func TestPublicationRequiresTheSavedSubmodulePosition(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	session := publicationClone(t)
	source := session.ManagedWorktree.SourceRepository
	module := CommittedRepository(t)
	store.TestGit(module, []string{"commit", "--allow-empty", "-m", "new module tip"})
	store.TestGit(source, []string{"-c", "protocol.file.allow=always", "submodule", "add", module, "sub"})
	store.TestGit(source, []string{"commit", "-am", "pin module"})
	store.TestGit(source, []string{"push"})
	// Both commits are on the module remote, but the suspended checkout
	// points to a different commit than the published parent records.
	store.TestGit(filepath.Join(source, "sub"), []string{"checkout", "--detach", "HEAD~1"})
	PublicationTestDeltaArchive(t.TempDir(), &session)
	if !checkPublication(t, &session, core.PublicationStateUnpublished).Dirty {
		t.Fatal("submodule position diverged from the published parent")
	}
}

func TestPublicationChecksTheArchiveEvenWhenResumeChoosesTheMirror(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	writer := store.InstallIsolatedTestWriter()
	t.Cleanup(func() { requireNoError(t, writer.Shutdown()) })
	session := publicationClone(t)
	state := core.NewStateState()
	state.Sessions.Insert(session.ID, session)
	requireNoError(t, store.SaveState(&state))
	source := session.ManagedWorktree.SourceRepository
	manifest := PublicationTestMirror(&session)
	publishTestGeneration(t, session.ID, 1, "build", mustMarshalManifest(t, &manifest))
	record, err := store.ReadDurableSessionRecord(session.ID)
	requireNoError(t, err)
	checkPublication(t, record, core.PublicationStateUnknown)
	sealed, err := store.DatabaseWriterExecute(writer.Writer(), "seal test mirror", func(conn *store.Connection) (bool, error) {
		return store.SealPublishedGeneration(conn, session.ID, 1)
	})
	requireNoError(t, err)
	if !sealed {
		t.Fatal("mirror was not sealed")
	}
	record, err = store.ReadDurableSessionRecord(session.ID)
	requireNoError(t, err)
	checkPublication(t, record, core.PublicationStatePublished)

	// Both copies are discarded together. A clean, newer mirror cannot
	// authorize losing a stash held only by the older archive.
	requireNoError(t, os.WriteFile(filepath.Join(source, "nested/file.txt"), []byte("only in stash\n"), 0o600))
	store.TestGit(source, []string{"stash", "push", "-m", "draft"})
	PublicationTestDeltaArchive(t.TempDir(), record)
	record.Checkpoint.CreatedAt = "2000-01-01T00:00:00Z"
	config := core.DefaultConfig()
	selection, err := selectRestoreSource(record, &config, restoreScopeFullRestore, nil)
	requireNoError(t, err)
	requireMirrorSource(t, selection)
	if !checkPublication(t, record, core.PublicationStateUnpublished).Stashed {
		t.Fatal("stash held by older archive was missed")
	}
	requireNoError(t, os.WriteFile(record.Checkpoint.ArchivePath, []byte("damaged"), 0o600))
	selection, err = selectRestoreSource(record, &config, restoreScopeFullRestore, nil)
	requireNoError(t, err)
	requireMirrorSource(t, selection)
	checkPublication(t, record, core.PublicationStateUnknown)
}

func TestRetainedClonePublicationRechecksRemoteAndUncommittedFiles(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	skipWhenUnported(t, func() {
		session := publicationClone(t)
		checkout := session.ManagedWorktree
		archiveDir := t.TempDir()
		requireNoError(t, createManagedWorktree(core.ProcessExecutor{}, checkout, nil, primaryCheckoutRequirementAny))
		assess := func(want core.PublicationState) core.PublicationAssessment {
			snapshot, err := checkpoint.CollectGitSnapshot(
				checkpoint.SystemGit{},
				checkout.WorktreeRoot,
				&checkpoint.GitCollectionSpec{
					ID:                  "project",
					RelativeDestination: "project",
					History:             checkpoint.GitHistoryModeCloneFrom(*checkout.BaseCommit),
					OriginOverride:      nil,
				},
			)
			requireNoError(t, err)
			input := CheckpointArchiveInput(session.ID, 0, []checkpoint.RepositorySnapshot{snapshot}, nil)
			checkpointArg := WriteCheckpointArchiveInput(archiveDir, session.ID, input)
			session.Checkpoint = &checkpointArg
			return checkPublication(t, &session, want)
		}
		assess(core.PublicationStatePublished)
		requireNoError(t, os.WriteFile(filepath.Join(checkout.WorktreeRoot, "nested/file.txt"), []byte("new work\n"), 0o666))
		store.TestGit(checkout.WorktreeRoot, []string{"commit", "-am", "new work"})
		assess(core.PublicationStateUnknown)
		store.TestGit(checkout.WorktreeRoot, []string{"push"})
		assess(core.PublicationStatePublished)
		separatePush := t.TempDir()
		store.TestGit(separatePush, []string{"init", "--bare", "--initial-branch=master"})
		store.TestGit(checkout.WorktreeRoot, []string{"config", "remote.origin.pushurl", separatePush})
		assess(core.PublicationStateUnknown)
		store.TestGit(checkout.WorktreeRoot, []string{"push"})
		assess(core.PublicationStateUnknown)
		requireNoError(t, os.WriteFile(filepath.Join(checkout.WorktreeRoot, "new-untracked.txt"), []byte("draft\n"), 0o666))
		dirty := assess(core.PublicationStateUnpublished)
		if !dirty.Dirty {
			t.Fatal("an untracked file is not dirty")
		}
		store.TestGit(checkout.WorktreeRoot, []string{"stash", "push", "--include-untracked", "-m", "draft"})
		stashed := assess(core.PublicationStateUnpublished)
		if !stashed.Stashed {
			t.Fatal("a stash is not stashed")
		}
	})
}
