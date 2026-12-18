// Tests of the archive job in mj-sessionwiki/src/sessionwiki.rs: which
// stopped sessions age out, in what order, and what the space preview counts.

package history

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// archiveTestRecordTemplate is Rust's `record_template`.
func archiveTestRecordTemplate() core.SessionRecord {
	projectDirectory := "/home/dev/project"
	nativeSessionID := "native-session"
	acpSessionTitle := "the harness title"
	return core.SessionRecord{
		PublishedMirrorAtMs:       nil,
		LifecycleGenerationPinned: false,

		WorkspaceID:      core.DefaultWorkspaceID,
		ID:               "0123456789abcdef0123456789abcdef",
		Title:            "indexed session",
		HarnessKind:      core.HarnessKindCodex,
		LastProfile:      "codex",
		BundleID:         "project",
		ProjectDirectory: &projectDirectory,
		TargetTemplateID: "local-bare",
		State:            core.SessionStateStopped,
		NativeSessionID:  &nativeSessionID,
		ACPSessionTitle:  &acpSessionTitle,
		CreatedAt:        "2026-09-01T00:00:00Z",
		UpdatedAt:        "2026-09-01T01:00:00Z",
	}
}

func archiveTestRecord(sessionID string, state core.SessionState, updatedAt string) core.SessionRecord {
	record := archiveTestRecordTemplate()
	record.Project = nil
	record.ID = sessionID
	record.State = state
	record.UpdatedAt = updatedAt
	return record
}

func archiveTestChild(childSessionID, parentSessionID string) core.SubagentRecord {
	return core.SubagentRecord{
		TaskType:         nil,
		SpawnWorktree:    nil,
		ResumeWithParent: false,
		Kind:             core.SubagentKindWorker,
		ReviewerLaunch:   nil,
		ChildSessionID:   childSessionID,
		ParentSessionID:  parentSessionID,
		TaskName:         "task",
		ProfileID:        "codex",
		Model:            nil,
		Effort:           nil,
		WorkingDirectory: "",
		InitialPrompt:    "do the thing",
		RequestKey:       "key",
		CreatedAt:        "2026-09-01T00:00:00Z",
		NoticedTurn:      nil,
		ReportedFinish:   nil,
		HandbackTool:     false,
		Orchestrator:     false,
	}
}

func archiveTestNow(t *testing.T) time.Time {
	t.Helper()
	now, ok := core.ParseChronoRFC3339("2026-09-10T00:00:00Z")
	if !ok {
		t.Fatal("parse the archive test's clock")
	}
	return now
}

func archiveTestReady(t *testing.T, sessions []core.SessionRecord, children []core.SubagentRecord) []string {
	t.Helper()
	state := archiveTestState(sessions, children)
	return SessionsReadyToArchiveFromState(&state, archiveTestNow(t), 3)
}

func archiveTestState(sessions []core.SessionRecord, children []core.SubagentRecord) core.StateState {
	state := core.NewStateState()
	for _, record := range sessions {
		state.EnvironmentOwners.Insert(record.ID, record.ID)
		state.Sessions.Insert(record.ID, record)
	}
	for _, child := range children {
		// A nested borrower shares its parent's environment owner.
		owner, ok := state.EnvironmentOwners.Get(child.ParentSessionID)
		if !ok {
			owner = child.ParentSessionID
		}
		state.EnvironmentOwners.Insert(child.ChildSessionID, owner)
		state.Subagents.Insert(child.ChildSessionID, core.SubagentMetadataFrom(&child))
	}
	return state
}

func assertArchiveIDs(t *testing.T, got []string, want ...string) {
	t.Helper()
	if want == nil {
		want = []string{}
	}
	if got == nil {
		got = []string{}
	}
	if !slices.Equal(got, want) {
		t.Errorf("sessions = %q, want %q", got, want)
	}
}

func archiveTestDigest(character string) string { return strings.Repeat(character, 64) }

func TestAgedCloneRequiresCleanPublishedEvidenceForItsCurrentCheckpoint(t *testing.T) {
	id := "0123456789abcdef0123456789abcdef"
	root := fmt.Sprintf("/srv/project/.mj/clones/%s", id)
	session := archiveTestRecord(id, core.SessionStateStopped, "2026-09-01T00:00:00Z")
	session.ProjectDirectory = &root
	baseCommit := strings.Repeat("1", 40)
	session.ManagedWorktree = &core.ManagedWorktree{
		Kind:                   core.ManagedCheckoutKindClone,
		SourceProjectDirectory: "/srv/project",
		SourceRepository:       "/srv/project",
		WorktreeRoot:           root,
		Branch:                 "feature",
		Target:                 core.ManagedWorktreeTargetLocal{},
		BaseCommit:             &baseCommit,
	}
	session.Checkpoint = &core.CheckpointMetadata{
		ArchivePath:   "sessions/checkpoint.hel.zip",
		Sha256:        archiveTestDigest("a"),
		CreatedAt:     "2026-09-01T00:00:00Z",
		EventFrontier: 0,
	}
	assertArchiveIDs(t, archiveTestReady(t, []core.SessionRecord{session}, nil))
	reason := "feature branch was pushed but not merged"
	session.Publication = &core.PublicationAssessment{
		RecoverySHA256: archiveTestDigest("a"),
		State:          core.PublicationStatePublished,
		Dirty:          false,
		Stashed:        false,
		SavedCommits:   []string{strings.Repeat("2", 40)},
		Destinations:   []string{"https://example.test/repository.git"},
		CheckedAt:      "2026-09-01T01:00:00Z",
		Reason:         &reason,
	}
	assertArchiveIDs(t, archiveTestReady(t, []core.SessionRecord{session}, nil), id)
	session.Publication.Stashed = true
	assertArchiveIDs(t, archiveTestReady(t, []core.SessionRecord{session}, nil))
	session.Publication.Stashed = false
	session.Publication.RecoverySHA256 = archiveTestDigest("b")
	assertArchiveIDs(t, archiveTestReady(t, []core.SessionRecord{session}, nil))
}

func TestAgedWorktreeWithOriginDeltaOrUnreadableArchiveRequiresCleanPublishedEvidence(t *testing.T) {
	temp := t.TempDir()
	makeArchive := func(name string, originDelta bool) string {
		path := filepath.Join(temp, name)
		branch := "mj/test"
		metadata := core.RepositoryMetadata{
			ID:                  "workspace",
			RelativeDestination: "workspace",
			Origin:              "https://example.test/repository.git",
			PushURLs:            []string{},
			BaseCommit:          strings.Repeat("1", 40),
			HeadCommit:          strings.Repeat("2", 40),
			Branch:              &branch,
		}
		if originDelta {
			originURL := "https://example.test/repository.git"
			metadata.OriginDelta = &core.WorkspaceSnapshotMetadata{
				OriginURL:    &originURL,
				ObjectFormat: "sha1",
				Notices:      []string{},
				Head: core.SnapshotHead{
					Kind:   core.SnapshotHeadBranch,
					Name:   "mj/test",
					Commit: strings.Repeat("2", 40),
				},
				Refs:                  map[string]string{},
				BranchTracking:        map[string]core.BranchTracking{},
				Stash:                 []core.SnapshotStashEntry{},
				Worktrees:             []core.SnapshotWorktree{},
				InitializedSubmodules: []core.SnapshotSubmodule{},
				IndexGitlinks:         []core.SnapshotGitlink{},
				Prerequisites:         []string{},
			}
		}
		input := checkpoint.ArchiveInput{
			Session: core.SessionManifest{
				ID:              "0123456789abcdef0123456789abcdef",
				Title:           "aged worktree",
				HarnessKind:     core.HarnessKindCodex,
				ProfileID:       "codex",
				NativeSessionID: "native-session",
				CreatedAt:       "2026-09-01T00:00:00Z",
				CheckpointedAt:  "2026-09-01T01:00:00Z",
				HelVersion:      "test",
				RelayVersion:    "test",
				AdapterVersion:  "test",
			},
			Target: core.TargetManifest{
				TemplateID: "local",
				TargetKind: "local-bare",
				Details:    map[string]string{},
			},
			Bundle: core.BundleManifest{
				ID:                "project",
				PrimaryRepository: "workspace",
			},
			CanonicalSession: core.CanonicalSessionSnapshot{
				EventFrontier:       0,
				EventFrontierDigest: strings.Repeat("0", 64),
				Session: core.CanonicalSessionState{
					Execution: core.CanonicalExecutionState{State: core.CanonicalExecutionStateIdle},
				},
				Transcript:    []core.CanonicalTranscriptItem{},
				QueuedPrompts: []core.CanonicalQueuedPrompt{},
			},
			NativeArtifacts: []core.NativeArtifact{},
			Repositories: []checkpoint.RepositorySnapshot{{
				Metadata: metadata,
			}},
		}
		if _, err := checkpoint.WriteArchiveAtomic(path, &input); err != nil {
			t.Fatalf("write the archive %s: %v", name, err)
		}
		return path
	}

	originDeltaPath := makeArchive("origin-delta.hel.zip", true)
	legacyPath := makeArchive("legacy.hel.zip", false)
	corruptPath := filepath.Join(temp, "corrupt.hel.zip")
	if err := os.WriteFile(corruptPath, []byte("not a valid zip archive"), 0o600); err != nil {
		t.Fatal(err)
	}

	makeWorktreeSession := func(id string, archivePath string) core.SessionRecord {
		root := fmt.Sprintf("/srv/project/.mj/worktrees/%s", id)
		session := archiveTestRecord(id, core.SessionStateStopped, "2026-09-01T00:00:00Z")
		session.ProjectDirectory = &root
		baseCommit := strings.Repeat("1", 40)
		session.ManagedWorktree = &core.ManagedWorktree{
			Kind:                   core.ManagedCheckoutKindWorktree,
			SourceProjectDirectory: "/srv/project",
			SourceRepository:       "/srv/project",
			WorktreeRoot:           root,
			Branch:                 fmt.Sprintf("mj/%s", id),
			Target:                 core.ManagedWorktreeTargetLocal{},
			BaseCommit:             &baseCommit,
		}
		session.Checkpoint = &core.CheckpointMetadata{
			ArchivePath:   archivePath,
			Sha256:        archiveTestDigest("a"),
			CreatedAt:     "2026-09-01T00:00:00Z",
			EventFrontier: 0,
		}
		return session
	}

	originDeltaID := "0123456789abcdef0123456789abcde1"
	originDeltaSession := makeWorktreeSession(originDeltaID, originDeltaPath)
	if ready := archiveTestReady(t, []core.SessionRecord{originDeltaSession}, nil); len(ready) != 0 {
		t.Errorf("aged worktree with OriginDelta archive must not be archived without Published evidence: %q", ready)
	}
	originDeltaSession.Publication = &core.PublicationAssessment{
		RecoverySHA256: archiveTestDigest("a"),
		State:          core.PublicationStatePublished,
		Dirty:          false,
		Stashed:        false,
		SavedCommits:   []string{strings.Repeat("2", 40)},
		Destinations:   []string{"https://example.test/repository.git"},
		CheckedAt:      "2026-09-01T01:00:00Z",
		Reason:         nil,
	}
	assertArchiveIDs(t, archiveTestReady(t, []core.SessionRecord{originDeltaSession}, nil), originDeltaID)

	corruptID := "0123456789abcdef0123456789abcde2"
	corruptSession := makeWorktreeSession(corruptID, corruptPath)
	if ready := archiveTestReady(t, []core.SessionRecord{corruptSession}, nil); len(ready) != 0 {
		t.Errorf("unreadable existing archive must fail closed and block age-only archival: %q", ready)
	}

	legacyID := "0123456789abcdef0123456789abcde3"
	legacySession := makeWorktreeSession(legacyID, legacyPath)
	ready := archiveTestReady(t, []core.SessionRecord{legacySession}, nil)
	if !slices.Equal(ready, []string{legacyID}) {
		t.Errorf("legacy worktree archive remains eligible under the age-only rule: got %q", ready)
	}
}

// sizedSession is a session whose checkpoint archive and attachments sit
// under root.
func sizedSession(t *testing.T, root string, sessionID string, updatedAt string, checkpointBytes int, attachmentBytes []int) core.SessionRecord {
	t.Helper()
	archivePath := filepath.Join(root, sessionID+".hel.zip")
	if err := os.WriteFile(archivePath, []byte(strings.Repeat("c", checkpointBytes)), 0o600); err != nil {
		t.Fatal(err)
	}
	if len(attachmentBytes) != 0 {
		attachments := filepath.Join(root, sessionID, core.AttachmentDir)
		if err := os.MkdirAll(attachments, 0o700); err != nil {
			t.Fatal(err)
		}
		for index, size := range attachmentBytes {
			if err := os.WriteFile(filepath.Join(attachments, fmt.Sprintf("%d.png", index)), []byte(strings.Repeat("a", size)), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	record := archiveTestRecord(sessionID, core.SessionStateStopped, updatedAt)
	record.Project = nil
	record.Checkpoint = &core.CheckpointMetadata{
		ArchivePath:   archivePath,
		Sha256:        archiveTestDigest("0"),
		CreatedAt:     updatedAt,
		EventFrontier: 1,
	}
	return record
}

func TestTheSpacePreviewSizesEverySessionAndOnlyTheAgedOnesAsReclaimable(t *testing.T) {
	root := t.TempDir()
	var sessions core.SnapshotMap[string, core.SessionRecord]
	lostCheckpoint := archiveTestRecord("lost-checkpoint", core.SessionStateStopped, "2026-09-01T00:00:00Z")
	lostCheckpoint.Project = nil
	// A record whose checkpoint file is already gone counts as zero rather
	// than failing the whole estimate.
	lostCheckpoint.Checkpoint = &core.CheckpointMetadata{
		ArchivePath:   filepath.Join(root, "missing.hel.zip"),
		Sha256:        archiveTestDigest("0"),
		CreatedAt:     "2026-09-01T00:00:00Z",
		EventFrontier: 1,
	}
	for _, record := range []core.SessionRecord{
		sizedSession(t, root, "old-stopped", "2026-09-01T00:00:00Z", 1000, []int{10, 20}),
		sizedSession(t, root, "just-stopped", "2026-09-09T00:00:00Z", 500, nil),
		lostCheckpoint,
	} {
		sessions.Insert(record.ID, record)
	}
	now := archiveTestNow(t)

	all := archiveSpaceOver(t, root, sessions, core.SnapshotMap[string, core.SubagentMetadata]{}, now, nil)
	if all.Sessions != 3 {
		t.Errorf("sessions = %d, want 3", all.Sessions)
	}
	if all.Bytes != 1530 {
		t.Errorf("bytes = %d, want 1530", all.Bytes)
	}
	if all.ReclaimableSessions != 0 {
		t.Errorf("reclaimable sessions = %d, want 0", all.ReclaimableSessions)
	}
	if all.ReclaimableBytes != 0 {
		t.Errorf("reclaimable bytes = %d, want 0", all.ReclaimableBytes)
	}

	days := uint32(3)
	aged := archiveSpaceOver(t, root, sessions, core.SnapshotMap[string, core.SubagentMetadata]{}, now, &days)
	if aged.Bytes != 1530 {
		t.Errorf("bytes = %d, want 1530", aged.Bytes)
	}
	if aged.ReclaimableSessions != 2 || aged.ReclaimableBytes != 1030 {
		t.Errorf("(reclaimable sessions, reclaimable bytes) = (%d, %d), want (2, 1030): only the sessions the job would archive count, attachments included",
			aged.ReclaimableSessions, aged.ReclaimableBytes)
	}
}

func TestPreviewExcludesSessionsWithUnknownEnvironmentOwnership(t *testing.T) {
	directory := t.TempDir()
	record := sizedSession(t, directory, "protected", "2026-09-01T00:00:00Z", 1000, []int{10})
	state := core.NewStateState()
	state.Sessions.Insert(record.ID, record)
	days := uint32(3)
	preview, err := archiveSpaceOverState(directory, &state, archiveTestNow(t), &days)
	if err != nil {
		t.Fatal(err)
	}
	if preview.Sessions != 1 || preview.Bytes != 1010 {
		t.Errorf("(sessions, bytes) = (%d, %d), want (1, 1010)", preview.Sessions, preview.Bytes)
	}
	if preview.ReclaimableSessions != 0 || preview.ReclaimableBytes != 0 {
		t.Errorf("(reclaimable sessions, reclaimable bytes) = (%d, %d), want (0, 0)", preview.ReclaimableSessions, preview.ReclaimableBytes)
	}
}

func previewWithIndexedSessions(t *testing.T, root string, state *core.StateState, now time.Time, indexed map[string]struct{}) (core.ArchiveSpacePreview, ArchiveSelection) {
	t.Helper()
	checkIndexed := func(topLevel []string) (map[string]struct{}, error) {
		found := map[string]struct{}{}
		for _, id := range topLevel {
			if _, ok := indexed[id]; ok {
				found[id] = struct{}{}
			}
		}
		return found, nil
	}
	selector := func(state *core.StateState, now time.Time, days uint32) (ArchiveSelection, error) {
		candidates := SessionsReadyToArchiveFromState(state, now, days)
		return selectSessionsToArchiveWith(state, candidates, checkIndexed)
	}
	selection, err := selector(state, now, 3)
	if err != nil {
		t.Fatal(err)
	}
	days := uint32(3)
	preview, err := archiveSpaceOverStateWith(root, state, now, &days, func(state *core.StateState, now time.Time, _ uint32) ([]string, error) {
		candidates := SessionsReadyToArchiveFromState(state, now, 3)
		selection, err := selectSessionsToArchiveWith(state, candidates, checkIndexed)
		if err != nil {
			return nil, err
		}
		return selection.Ready, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return preview, selection
}

func archiveableSizedSession(t *testing.T, root string, id string) core.SessionRecord {
	t.Helper()
	session := sizedSession(t, root, id, "2026-09-01T00:00:00Z", 100, nil)
	session.Publication = &core.PublicationAssessment{
		RecoverySHA256: archiveTestDigest("0"),
		State:          core.PublicationStatePublished,
		Dirty:          false,
		Stashed:        false,
		SavedCommits:   []string{},
		Destinations:   []string{},
		CheckedAt:      "2026-09-01T00:00:00Z",
		Reason:         nil,
	}
	return session
}

func TestPreviewKeepsUnindexedTopLevelSessionAndReportsIt(t *testing.T) {
	directory := t.TempDir()
	id := "old-unindexed"
	session := archiveableSizedSession(t, directory, id)
	state := core.NewStateState()
	state.EnvironmentOwners.Insert(id, id)
	state.Sessions.Insert(id, session)

	preview, selection := previewWithIndexedSessions(t, directory, &state, archiveTestNow(t), map[string]struct{}{})

	assertArchiveIDs(t, selection.Ready)
	assertArchiveIDs(t, selection.Unindexed, id)
	if preview.Sessions != 1 || preview.Bytes != 100 {
		t.Errorf("(sessions, bytes) = (%d, %d), want (1, 100)", preview.Sessions, preview.Bytes)
	}
	if preview.ReclaimableSessions != 0 || preview.ReclaimableBytes != 0 {
		t.Errorf("(reclaimable sessions, reclaimable bytes) = (%d, %d), want (0, 0)", preview.ReclaimableSessions, preview.ReclaimableBytes)
	}
}

func TestPreviewReclaimsIndexedTopLevelSession(t *testing.T) {
	directory := t.TempDir()
	id := "old-indexed"
	session := archiveableSizedSession(t, directory, id)
	state := core.NewStateState()
	state.EnvironmentOwners.Insert(id, id)
	state.Sessions.Insert(id, session)

	preview, selection := previewWithIndexedSessions(t, directory, &state, archiveTestNow(t), map[string]struct{}{id: {}})

	assertArchiveIDs(t, selection.Ready, id)
	if len(selection.Unindexed) != 0 {
		t.Errorf("unindexed = %q, want none", selection.Unindexed)
	}
	if preview.ReclaimableSessions != 1 || preview.ReclaimableBytes != 100 {
		t.Errorf("(reclaimable sessions, reclaimable bytes) = (%d, %d), want (1, 100)", preview.ReclaimableSessions, preview.ReclaimableBytes)
	}
}

func TestArchivePreviewDropsObsoleteSourceEvidence(t *testing.T) {
	root := t.TempDir()
	workspace := archiveableSizedSession(t, root, "workspace")
	workspace.ProjectDirectory = nil
	workspace.Project = &core.ProjectBundleSnapshot{
		NetworkSources: map[string]core.NetworkGitSource{"app": {FetchURL: "https://github.com/acme/app"}},
	}
	workspace.Publication.RecoverySHA256 = workspace.PublicationSHA256()
	clone := archiveableSizedSession(t, root, "clone")
	clone.ManagedWorktree = &core.ManagedWorktree{
		Kind: core.ManagedCheckoutKindClone, SourceRepository: "/srv/app", Target: core.ManagedWorktreeTargetLocal{},
	}
	clone.Publication.State = core.PublicationStateUnknown
	clone.Publication.SourceTags = &core.SourceTagEvidence{
		Repository: "/srv/app", Origin: "https://github.com/acme/app",
		Tags: map[string]string{"refs/tags/local": strings.Repeat("2", 40)},
	}
	check := func(ids ...string) {
		t.Helper()
		state := core.NewStateState()
		indexed := map[string]struct{}{}
		for _, record := range []core.SessionRecord{workspace, clone} {
			state.EnvironmentOwners.Insert(record.ID, record.ID)
			state.Sessions.Insert(record.ID, record)
			indexed[record.ID] = struct{}{}
		}
		preview, selection := previewWithIndexedSessions(t, root, &state, archiveTestNow(t), indexed)
		assertArchiveIDs(t, selection.Ready, ids...)
		if preview.ReclaimableSessions != len(ids) {
			t.Errorf("preview reports %d reclaimable sessions, want %d", preview.ReclaimableSessions, len(ids))
		}
	}
	check(clone.ID, workspace.ID)
	workspace.Project.NetworkSources["app"] = core.NetworkGitSource{FetchURL: "https://github.com/acme/fork"}
	check(clone.ID)
	clone.ManagedWorktree.SourceRepository = "/srv/fork"
	check()
}

func TestPreviewReclaimsBorrowedChildWithoutHistoryIndexEntry(t *testing.T) {
	directory := t.TempDir()
	id := "old-borrowed-child"
	session := sizedSession(t, directory, id, "2026-09-01T00:00:00Z", 0, []int{100})
	session.ProjectDirectory, session.Checkpoint = nil, nil
	parent := archiveTestRecord("parent", core.SessionStateRunning, session.UpdatedAt)
	parent.ProjectDirectory = nil
	state := archiveTestState([]core.SessionRecord{parent, session}, []core.SubagentRecord{archiveTestChild(id, parent.ID)})

	preview, selection := previewWithIndexedSessions(t, directory, &state, archiveTestNow(t), map[string]struct{}{})

	assertArchiveIDs(t, selection.Ready, id)
	if want := map[string]struct{}{id: {}}; !reflect.DeepEqual(selection.Children, want) {
		t.Errorf("borrowed children = %v, want %v", selection.Children, want)
	}
	if len(selection.Unindexed) != 0 {
		t.Errorf("unindexed = %q, want none", selection.Unindexed)
	}
	if preview.ReclaimableSessions != 1 || preview.ReclaimableBytes != 100 {
		t.Errorf("(reclaimable sessions, reclaimable bytes) = (%d, %d), want (1, 100)", preview.ReclaimableSessions, preview.ReclaimableBytes)
	}
}

func TestArchiveBorrowedChildCheckpointProtectsParent(t *testing.T) {
	root := t.TempDir()
	parent := archiveableSizedSession(t, root, "parent")
	child := archiveableSizedSession(t, root, "child")
	child.ProjectDirectory = nil
	child.Publication.RecoverySHA256 = child.PublicationSHA256()
	relation := archiveTestChild(child.ID, parent.ID)
	ready := func() []string {
		return archiveTestReady(t, []core.SessionRecord{parent, child}, []core.SubagentRecord{relation})
	}
	// Neither a raw path on the owner nor an old publication verdict
	// authorizes discarding a borrower's independent ZIP.
	assertArchiveIDs(t, ready())
	assertArchiveIDs(t, archiveTestReady(t, []core.SessionRecord{child}, []core.SubagentRecord{relation}))
	child.Checkpoint = nil
	child.Publication = nil
	assertArchiveIDs(t, ready(), child.ID, parent.ID)
	relation.ResumeWithParent = true
	assertArchiveIDs(t, ready())
	relation.ResumeWithParent = false
	relation.AutoSuspended = true
	assertArchiveIDs(t, ready())
}

func TestArchiveBorrowedMirrorRequiresVerifiedCurrentGeneration(t *testing.T) {
	isolatedHistory(t)
	parent := archiveTestRecordTemplate()
	parent.State = core.SessionStateRunning
	if err := store.SaveSession(&parent); err != nil {
		t.Fatal(err)
	}
	child := archiveTestRecord("11111111111111111111111111111111", core.SessionStateStopped, parent.UpdatedAt)
	child.ProjectDirectory = nil
	relation := archiveTestChild(child.ID, parent.ID)
	if err := store.SaveSubagentSession(&child, &relation); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveClosedSessionWithCloseKind(&child, core.CloseKindClose); err != nil {
		t.Fatal(err)
	}
	parent.State = core.SessionStateStopped
	if err := store.SaveSession(&parent); err != nil {
		t.Fatal(err)
	}

	dir := core.CurrentDataLayout().SessionMirrorBuildDir(child.ID, "build")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	content := []byte("saved")
	if err := os.WriteFile(filepath.Join(dir, "data"), content, 0o600); err != nil {
		t.Fatal(err)
	}
	hash := fmt.Sprintf("%x", sha256.Sum256(content))
	file := checkpoint.ManifestFile{
		Path: "native/log", Storage: "build/data", SyncType: core.SyncTypeWholeFile, Len: uint64(len(content)), Sha256: &hash,
	}
	var generation int64
	publish := func(manifest checkpoint.Manifest) core.StateState {
		t.Helper()
		raw, err := json.Marshal(manifest)
		if err != nil {
			t.Fatal(err)
		}
		generation++
		outcome, err := store.PublishTestGeneration(child.ID, generation, generation, "build", string(raw), false)
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := outcome.(store.PublishOutcomePublished); !ok {
			t.Fatalf("mirror generation %d rejected", generation)
		}
		state, err := store.LoadState()
		if err != nil {
			t.Fatal(err)
		}
		return state
	}
	selectFamily := func(state core.StateState) ArchiveSelection {
		t.Helper()
		selection, err := SelectSessionsToArchiveFromState(&state, archiveTestNow(t), 3)
		if err != nil {
			t.Fatal(err)
		}
		return selection
	}
	borrowed := checkpoint.Manifest{Git: core.GitCaptureBorrowed{}, Files: []checkpoint.ManifestFile{file}}
	first := publish(borrowed)
	selection := selectFamily(first)
	assertArchiveIDs(t, selection.Ready, child.ID)
	assertArchiveIDs(t, selection.Unindexed, parent.ID)

	checkProtected := func(state core.StateState) {
		t.Helper()
		selection := selectFamily(state)
		assertArchiveIDs(t, selection.Ready)
		assertArchiveIDs(t, selection.Unindexed)
	}
	mixed := first
	withArchive, _ := mixed.Sessions.Get(child.ID)
	withArchive.Checkpoint = sizedSession(t, t.TempDir(), child.ID, child.UpdatedAt, 100, nil).Checkpoint
	mixed.Sessions.Insert(child.ID, withArchive)
	checkProtected(mixed)

	// Replacing a mirror must invalidate the old selection even if the
	// replacement is also a valid borrowed generation.
	publish(borrowed)
	checkProtected(first)

	file.Path = "git/patch"
	checkProtected(publish(checkpoint.Manifest{Git: core.GitCaptureBorrowed{}, Files: []checkpoint.ManifestFile{file}}))
	checkProtected(publish(checkpoint.Manifest{Git: core.GitCaptureBorrowed{}, RetainedCheckouts: map[string]string{"app": "/checkout"}}))
	checkProtected(publish(checkpoint.Manifest{Git: core.GitCaptureBorrowed{}, RepositoriesCovered: []string{"app"}}))
	checkProtected(publish(checkpoint.Manifest{Git: core.GitCaptureCaptured{}, HistoryOnly: true}))

	if err := os.WriteFile(filepath.Join(dir, "data"), []byte("wrong"), 0o600); err != nil {
		t.Fatal(err)
	}
	checkProtected(publish(borrowed))
}

func TestOnlyStoppedSessionsPastTheCutOffAreArchived(t *testing.T) {
	selected := archiveTestReady(t,
		[]core.SessionRecord{
			archiveTestRecord("old-stopped", core.SessionStateStopped, "2026-09-01T00:00:00Z"),
			archiveTestRecord("just-stopped", core.SessionStateStopped, "2026-09-09T00:00:00Z"),
			archiveTestRecord("old-running", core.SessionStateRunning, "2026-09-01T00:00:00Z"),
			archiveTestRecord("old-error", core.SessionStateError, "2026-09-01T00:00:00Z"),
			archiveTestRecord("unparsable", core.SessionStateStopped, "not a time"),
			// Exactly the cut-off counts as old enough.
			archiveTestRecord("at-the-edge", core.SessionStateStopped, "2026-09-07T00:00:00Z"),
		},
		nil,
	)
	assertArchiveIDs(t, selected, "at-the-edge", "old-stopped")
}

func TestAChildThePassIsNotArchivingHoldsItsParentBack(t *testing.T) {
	selected := archiveTestReady(t,
		[]core.SessionRecord{
			archiveTestRecord("parent", core.SessionStateStopped, "2026-09-01T00:00:00Z"),
			archiveTestRecord("running-child", core.SessionStateRunning, "2026-09-01T00:00:00Z"),
		},
		[]core.SubagentRecord{archiveTestChild("running-child", "parent")},
	)
	if len(selected) != 0 {
		t.Errorf("the parent must wait: %q", selected)
	}

	selected = archiveTestReady(t,
		[]core.SessionRecord{
			archiveTestRecord("parent", core.SessionStateStopped, "2026-09-01T00:00:00Z"),
			archiveTestRecord("young-child", core.SessionStateStopped, "2026-09-09T00:00:00Z"),
		},
		[]core.SubagentRecord{archiveTestChild("young-child", "parent")},
	)
	if len(selected) != 0 {
		t.Errorf("the parent must wait: %q", selected)
	}

	// A child whose record is already gone holds nothing open.
	selected = archiveTestReady(t,
		[]core.SessionRecord{archiveTestRecord("parent", core.SessionStateStopped, "2026-09-01T00:00:00Z")},
		[]core.SubagentRecord{archiveTestChild("departed-child", "parent")},
	)
	assertArchiveIDs(t, selected, "parent")
}

func TestChildrenAreArchivedBeforeTheirParents(t *testing.T) {
	selected := archiveTestReady(t,
		[]core.SessionRecord{
			archiveTestRecord("parent", core.SessionStateStopped, "2026-09-01T00:00:00Z"),
			archiveTestRecord("child", core.SessionStateStopped, "2026-09-01T00:00:00Z"),
			archiveTestRecord("grandchild", core.SessionStateStopped, "2026-09-01T00:00:00Z"),
		},
		[]core.SubagentRecord{archiveTestChild("child", "parent"), archiveTestChild("grandchild", "child")},
	)
	assertArchiveIDs(t, selected, "grandchild", "child", "parent")
}

func archiveSpaceOverState(sessionsRoot string, state *core.StateState, now time.Time, olderThanDays *uint32) (core.ArchiveSpacePreview, error) {
	return archiveSpaceOverStateWith(
		sessionsRoot,
		state,
		now,
		olderThanDays,
		func(state *core.StateState, now time.Time, days uint32) ([]string, error) {
			selection, err := SelectSessionsToArchiveFromState(state, now, days)
			if err != nil {
				return nil, err
			}
			return selection.Ready, nil
		},
	)
}
func archiveSpaceOver(t testing.TB, sessionsRoot string, sessions core.SnapshotMap[string, core.SessionRecord], subagents core.SnapshotMap[string, core.SubagentMetadata], now time.Time, olderThanDays *uint32) core.ArchiveSpacePreview {
	t.Helper()
	state := core.NewStateState()
	state.Sessions = sessions
	state.Subagents = subagents
	for id := range sessions.Keys() {
		owner := id
		state.EnvironmentOwners.Insert(id, owner)
	}
	preview, err := archiveSpaceOverStateWith(
		sessionsRoot,
		&state,
		now,
		olderThanDays,
		func(state *core.StateState, now time.Time, days uint32) ([]string, error) {
			candidates := SessionsReadyToArchiveFromState(state, now, days)
			selection, err := selectSessionsToArchiveWith(state, candidates, func(topLevel []string) (map[string]struct{}, error) {
				indexed := make(map[string]struct{}, len(topLevel))
				for _, id := range topLevel {
					indexed[id] = struct{}{}
				}
				return indexed, nil
			})
			if err != nil {
				return nil, err
			}
			return selection.Ready, nil
		},
	)
	if err != nil {
		t.Fatalf("size the archives: %v", err)
	}
	return preview
}

func TestArchiveIndependentChildHasNoHistoryGate(t *testing.T) {
	state := core.NewStateState()
	state.EnvironmentOwners.Insert("independent", "independent")
	state.Subagents.Insert("independent", core.SubagentMetadata{ChildSessionID: "independent", ParentSessionID: "parent"})
	got, err := selectSessionsToArchiveWith(&state, []string{"independent"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	assertArchiveIDs(t, got.Ready, "independent")
}
