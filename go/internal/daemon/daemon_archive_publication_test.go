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
		session.State = core.SessionStateRunning
		resumeSaveSession(t, &session)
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
		switch format {
		case "legacy":
			repo, err := checkpoint.CollectGitSnapshot(checkpoint.SystemGit{}, source, &checkpoint.GitCollectionSpec{
				ID: "project", RelativeDestination: "project", History: checkpoint.GitHistoryModeCloneFrom(base),
			})
			resumeMust(t, err)
			input := controller.CheckpointArchiveInput(id, 1, []checkpoint.RepositorySnapshot{repo}, nil)
			cp := controller.WriteCheckpointArchiveInput(archives, id, input)
			session.Checkpoint = &cp
		case "delta", "damaged":
			controller.PublicationTestDeltaArchive(archives, &session)
			if format == "damaged" {
				resumeMust(t, os.WriteFile(session.Checkpoint.ArchivePath, []byte("truncated"), 0o600))
			}
		case "mirror":
			manifest := controller.PublicationTestMirror(&session)
			body, err := core.SerdeJSON(manifest)
			resumeMust(t, err)
			_, err = store.PublishGeneration(id, 1, 0, "build", string(body), true)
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
		record, err := store.ReadDurableSessionRecord(id)
		resumeMust(t, err)
		exists, err := store.MailboxEventExists(id)
		resumeMust(t, err)
		if i == 3 {
			if record == nil || !exists || record.CurrentPublication() == nil || record.Publication.State != core.PublicationStateUnknown || record.Publication.CheckedAt == "" {
				t.Fatal("damaged copy must retain the session and outbox with a dated unknown assessment")
			}
			continue
		}
		if record != nil || exists {
			if record != nil && record.Publication != nil {
				t.Errorf("clone %d retained after check: %+v (%v)", i, record.Publication, *record.Publication.Reason)
			} else {
				t.Errorf("clone %d retained record=%t outbox=%t", i, record != nil, exists)
			}
		}
		found, ok, err := state.WikiSession(t.Context(), id)
		resumeMust(t, err)
		if !ok || found.NothingToRestore {
			t.Errorf("clone %d lost its conversation", i)
		}
	}
	if count != 3 {
		t.Fatalf("archived %d sessions, want 3", count)
	}
}
