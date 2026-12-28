package daemon

import (
	"encoding/json"
	"fmt"
	"os"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// Exercise publication through archive selection and the session deletion
// trigger. A broken fourth copy must not hold up the three published clones.
func TestArchivePublishedCloneRecoveryCopies(t *testing.T) {
	t.Setenv("MJ_WORKER_BINARY", core.TestWorkerExecutable())
	if !resumeInIsolatedLiveParentTest(t) {
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer func() { resumeMust(t, writer.Shutdown()) }()
	workspace, err := store.CreateWorkspace("Publication")
	resumeMust(t, err)
	source, origin := controller.CommittedRepository(t), t.TempDir()
	store.TestGit(origin, []string{"init", "--bare", "--initial-branch=master"})
	store.TestGit(source, []string{"remote", "add", "origin", origin})
	store.TestGit(source, []string{"push", "-u", "origin", "master"})
	base := store.TestGit(source, []string{"rev-parse", "HEAD"})
	archives := core.CurrentDataLayout().SessionsDir()
	resumeMust(t, os.MkdirAll(archives, 0o777))
	var ids []string
	for i, format := range []string{"legacy", "delta", "mirror", "damaged"} {
		id := fmt.Sprintf("%032x", i+1)
		ids = append(ids, id)
		session := stoppedArchiveClone(id, workspace.ID, source)
		session.ManagedWorktree.BaseCommit = &base
		indexArchiveSession(t, &session)
		switch format {
		case "legacy":
			session.Checkpoint = archiveTestCheckpoint(t, id, source, base)
		case "delta", "damaged":
			controller.PublicationTestDeltaArchive(archives, &session)
			if format == "damaged" {
				resumeMust(t, os.WriteFile(session.Checkpoint.ArchivePath, []byte("truncated"), 0o600))
			}
		case "mirror":
			manifest := controller.PublicationTestMirror(&session)
			body, err := core.SerdeJSON(manifest)
			resumeMust(t, err)
			_, err = store.PublishTestGeneration(id, 1, 0, "build", string(body), true)
			resumeMust(t, err)
			sealed, err := store.DatabaseWriterExecute(writer.Writer(), "seal test mirror", func(conn *store.Connection) (bool, error) {
				return store.SealPublishedGeneration(conn, id, 1)
			})
			resumeMust(t, err)
			if !sealed {
				t.Fatal("mirror not sealed")
			}
		}
		resumeSaveSession(t, &session)
	}
	state := testRuntimeStateLoadingTheStore(t)
	count, err := state.archiveAgedSessions(t.Context(), 1)
	resumeMust(t, err)
	for i, id := range ids {
		if i == 3 {
			record := resumeDurableRecord(t, id)
			exists, err := store.MailboxEventExists(id)
			resumeMust(t, err)
			if record == nil || !exists || record.CurrentPublication() == nil || record.Publication.State != core.PublicationStateUnknown || record.Publication.CheckedAt == "" {
				t.Fatal("damaged copy must retain the session and outbox with a dated unknown assessment")
			}
			continue
		}
		checkSessionArchived(t, state, id)
	}
	if count != 3 {
		t.Fatalf("archived %d sessions, want 3", count)
	}
}

func indexArchiveSession(t *testing.T, session *core.SessionRecord) {
	t.Helper()
	id := session.ID
	session.State = core.SessionStateRunning
	resumeSaveSession(t, session)
	event := core.MailboxEvent{Key: id, Source: "parent", CreatedAtMs: 1, Body: core.MailboxEventBodyParentMessage{Text: "hello"}}
	_, err := store.EnqueueMailboxEvent(id, id, string(mustJSON(t, event)), false, false)
	resumeMust(t, err)
	conversation := core.MaterializedSessionEmpty(id)
	conversation.AppliedEventOrdinal = 1
	conversation.AppliedEventDigest = fmt.Sprintf("%064x", 1)
	conversation.Transcript = []*core.TranscriptItem{{
		StableID: "prompt", Position: 1, CreatedAtMs: 1, LastChangedAtMs: 1,
		Body: core.TranscriptBodyUser{Content: []json.RawMessage{json.RawMessage(`{"type":"text","text":"retain me"}`)}},
	}}
	resumeMust(t, store.SaveMaterializedSession(&conversation))
	session.State = core.SessionStateStopped
}

// Hard-won: 7801ef24b5: managed workspaces waited forever for a publication check the archive job never ran.
func TestArchivePublishedManagedWorkspace(t *testing.T) {
	if !resumeInIsolatedLiveParentTest(t) {
		return
	}
	installIsolatedWriter(t)
	const id = "11111111111111111111111111111111"
	const remote = "git@fixture.example.test:user/repo.git"
	source, origin := controller.CommittedRepository(t), t.TempDir()
	store.TestGit(origin, []string{"init", "--bare", "--initial-branch=master"})
	store.TestGit(source, []string{"push", origin, "master"})
	store.TestGit(source, []string{"remote", "add", "origin", remote})
	// Exercise the accepted network URL against a bare repository on disk.
	t.Setenv("GIT_SSH_VARIANT", "ssh")
	t.Setenv("TEST_ARCHIVE_REMOTE", origin)
	t.Setenv("GIT_SSH_COMMAND", `sh -c 'exec git upload-pack "$TEST_ARCHIVE_REMOTE"' fixture`)
	session := runtimeTestSession(id, core.DefaultWorkspaceID, core.SessionStateStopped)
	session.UpdatedAt = "2000-01-01T00:00:00Z"
	session.Project = &core.ProjectBundleSnapshot{
		Bundle:         store.LocalBundle(source),
		Identities:     map[string]core.RepositoryIdentity{"project": core.RepositoryIdentityFromRemote(remote)},
		NetworkSources: map[string]core.NetworkGitSource{"project": {FetchURL: remote, PushURLs: []string{remote}}},
	}
	indexArchiveSession(t, &session)
	base := store.TestGit(source, []string{"rev-parse", "HEAD"})
	session.Checkpoint = archiveTestCheckpoint(t, id, source, base)
	resumeSaveSession(t, &session)

	// The same pass also handles a clone whose unpushed tag is preserved
	// independently in the source repository.
	clone := saveCloneWithSourceTag(t)
	tagSource := clone.ManagedWorktree.SourceRepository
	tag := store.TestGit(tagSource, []string{"rev-parse", "refs/tags/keep"})
	state := testRuntimeStateLoadingTheStore(t)
	count, err := state.archiveAgedSessions(t.Context(), 1)
	resumeMust(t, err)
	checkSessionArchived(t, state, id)
	checkSessionArchived(t, state, clone.ID)
	if count != 2 {
		t.Fatalf("archived %d sessions, want one workspace and one clone", count)
	}
	if store.TestGit(tagSource, []string{"rev-parse", "refs/tags/keep"}) != tag {
		t.Fatal("archiving changed the original source tag")
	}
}

func archiveTestCheckpoint(t *testing.T, id, checkout, base string) *core.CheckpointMetadata {
	t.Helper()
	archives := core.CurrentDataLayout().SessionsDir()
	resumeMust(t, os.MkdirAll(archives, 0o777))
	repo, err := checkpoint.CollectGitSnapshot(checkpoint.SystemGit{}, checkout, &checkpoint.GitCollectionSpec{
		ID: "project", RelativeDestination: "project", History: checkpoint.GitHistoryModeCloneFrom(base),
	})
	resumeMust(t, err)
	input := controller.CheckpointArchiveInput(id, 1, []checkpoint.RepositorySnapshot{repo}, nil)
	cp := controller.WriteCheckpointArchiveInput(archives, id, input)
	return &cp
}

func checkSessionArchived(t *testing.T, state *RuntimeState, id string) {
	t.Helper()
	if record := resumeDurableRecord(t, id); record != nil {
		if record.Publication == nil {
			t.Fatal("retained session received no publication assessment")
		}
		t.Fatalf("retained %s with assessment %s", id, mustJSON(t, record.Publication))
	}
	exists, err := store.MailboxEventExists(id)
	resumeMust(t, err)
	if exists {
		t.Fatal("archived session retained its outbox row")
	}
	found, ok, err := state.WikiSession(t.Context(), id)
	resumeMust(t, err)
	if !ok || found.NothingToRestore {
		t.Fatal("archived session lost its conversation")
	}
}

// The source and the stopped clone independently hold an annotated tag
// that the remote has never seen. Only their shared HEAD was pushed.
func saveCloneWithSourceTag(t *testing.T) core.SessionRecord {
	t.Helper()
	t.Setenv("MJ_WORKER_BINARY", core.TestWorkerExecutable())
	source, origin := controller.CommittedRepository(t), t.TempDir()
	store.TestGit(origin, []string{"init", "--bare", "--initial-branch=master"})
	store.TestGit(source, []string{"remote", "add", "origin", origin})
	store.TestGit(source, []string{"push", "-u", "origin", "master"})
	store.TestGit(source, []string{"tag", "-a", "keep", "-m", "local"})
	base := store.TestGit(source, []string{"rev-parse", "HEAD"})
	session := stoppedArchiveClone("22222222222222222222222222222222", core.DefaultWorkspaceID, source)
	session.ManagedWorktree.BaseCommit = &base
	indexArchiveSession(t, &session)
	clone := t.TempDir()
	store.TestGit(clone, []string{"clone", "--no-local", source, "."})
	store.TestGit(clone, []string{"remote", "set-url", "origin", origin})
	session.Checkpoint = archiveTestCheckpoint(t, session.ID, clone, base)
	resumeSaveSession(t, &session)
	return session
}

func TestArchiveRechecksSourceTagAfterWaitingForLiveSync(t *testing.T) {
	if !resumeInIsolatedLiveParentTest(t) {
		return
	}
	installIsolatedWriter(t)
	session := saveCloneWithSourceTag(t)
	state := testRuntimeStateLoadingTheStore(t)
	changeDuringArchiveWait(t, state, session.ID, func() {
		record := resumeDurableRecord(t, session.ID)
		if record == nil || !record.CanArchivePublishedWork() || record.Publication.State != core.PublicationStateUnknown || record.Publication.SourceTags == nil {
			t.Fatal("source duplication must authorize only a conditional archive")
		}
		// Keep the same peeled commit but replace the actual annotated tag.
		store.TestGit(session.ManagedWorktree.SourceRepository, []string{"tag", "-f", "-a", "keep", "-m", "changed"})
	})
	record := resumeDurableRecord(t, session.ID)
	exists, err := store.MailboxEventExists(session.ID)
	resumeMust(t, err)
	if record == nil || record.CanArchivePublishedWork() || !exists {
		t.Fatal("a replaced tag must invalidate the evidence and retain the session and outbox")
	}
	_, err = os.Stat(session.Checkpoint.ArchivePath)
	resumeMust(t, err)
}
