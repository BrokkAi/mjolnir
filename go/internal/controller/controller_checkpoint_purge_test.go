// Port of the `#[cfg(test)]` module of mj-controller/src/controller/checkpoint/purge.rs.

package controller

import (
	"archive/tar"
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

func purgeSessionsDir() string {
	return core.CurrentDataLayout().SessionsDir()
}

const (
	purgeChild = "MJ_PURGE_UNTRACKED_TEST"
	purgeNonce = "0123456789abcdef0123456789abcdef"
)

func purgeOne(admission *core.SessionAdmission, sessionID string, dryRun bool) (PurgeSessionOutcome, error) {
	return PurgeSessionUntrackedArchive(admission, sessionID, dryRun, checkpoint.ArchivePurgeNotCancelled())
}

// purgeEnterChild runs the test again in a child with an isolated store and
// reports whether this is the parent that did.
func purgeEnterChild(t *testing.T) bool {
	t.Helper()
	if _, inChild := os.LookupEnv(purgeChild); inChild {
		return false
	}
	runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName("controller::checkpoint::purge::tests", t.Name())).
		Env(purgeChild, "1").
		IsolatedStore(t.TempDir()))
	return true
}

func purgeUntrackedTar(t *testing.T, name string, contents []byte) []byte {
	t.Helper()
	var output bytes.Buffer
	builder := tar.NewWriter(&output)
	requireNoError(t, builder.WriteHeader(&tar.Header{
		Name:     name,
		Size:     int64(len(contents)),
		Mode:     0o644,
		Typeflag: tar.TypeReg,
		Format:   tar.FormatGNU,
	}))
	_, err := builder.Write(contents)
	requireNoError(t, err)
	requireNoError(t, builder.Close())
	return output.Bytes()
}

func purgeLegacyRepository(untracked []byte) checkpoint.RepositorySnapshot {
	branch := "main"
	return checkpoint.RepositorySnapshot{
		OriginDeltaPack: nil,
		Metadata: core.RepositoryMetadata{
			OriginDelta:            nil,
			ReviewBaselineRef:      nil,
			ReviewRefsMetadataOnly: false,
			SavedRefs:              map[string]string{},
			StashStack:             []core.SavedStashEntry{},
			GitOperation:           nil,
			ID:                     "project",
			RelativeDestination:    "project",
			CheckoutSubdirectory:   nil,
			Origin:                 "https://github.com/example/project.git",
			PushURLs:               []string{},
			RemoteWorkspace:        false,
			PlainDirectory:         false,
			BaseCommit:             strings.Repeat("a", 40),
			HeadCommit:             strings.Repeat("b", 40),
			Branch:                 &branch,
		},
		CommittedBundle:   []byte("bundle-project"),
		StagedPatch:       []byte("staged"),
		UnstagedPatch:     []byte("unstaged"),
		UntrackedTar:      untracked,
		OperationPayloads: nil,
		LinkedWorktrees:   []checkpoint.LinkedWorktreeSnapshot{},
	}
}

func purgeOriginDeltaRepository() checkpoint.RepositorySnapshot {
	repository := purgeLegacyRepository([]byte{})
	repository.CommittedBundle = []byte{}
	repository.StagedPatch = []byte{}
	repository.UnstagedPatch = []byte{}
	repository.UntrackedTar = []byte{}
	origin := repository.Metadata.Origin
	head := repository.Metadata.HeadCommit
	repository.Metadata.OriginDelta = &core.WorkspaceSnapshotMetadata{
		OriginURL:    &origin,
		ObjectFormat: "sha1",
		Notices:      []string{},
		Head: core.SnapshotHead{
			Kind:   core.SnapshotHeadBranch,
			Name:   "main",
			Commit: head,
		},
		Refs:                  map[string]string{"refs/heads/main": head},
		BranchTracking:        map[string]core.BranchTracking{},
		Stash:                 []core.SnapshotStashEntry{},
		WorkingState:          nil,
		WorkingStateSkipped:   false,
		HasUncommittedState:   false,
		Worktrees:             []core.SnapshotWorktree{},
		InitializedSubmodules: []core.SnapshotSubmodule{},
		IndexGitlinks:         []core.SnapshotGitlink{},
		RemoteRefsStale:       false,
		Prerequisites:         []string{},
		HistoryCutoff:         false,
	}
	return repository
}

func purgeArchiveInput(sessionID string, repository checkpoint.RepositorySnapshot) checkpoint.ArchiveInput {
	return CheckpointArchiveInput(sessionID, 7, []checkpoint.RepositorySnapshot{repository}, []core.NativeArtifact{})
}

func purgeWriteManaged(t *testing.T, sessionID string, input checkpoint.ArchiveInput) core.CheckpointMetadata {
	t.Helper()
	requireNoError(t, os.MkdirAll(purgeSessionsDir(), 0o777))
	archivePath := filepath.Join(purgeSessionsDir(), fmt.Sprintf("%s-7-archive-%s.hel.zip", sessionID, purgeNonce))
	verified, err := checkpoint.WriteArchiveAtomic(archivePath, &input)
	requireNoError(t, err)
	return core.CheckpointMetadata{
		ArchivePath:   archivePath,
		Sha256:        verified.ArchiveSha256,
		CreatedAt:     "2026-08-14T12:00:00Z",
		EventFrontier: 7,
	}
}

func purgeCopyArchive(t *testing.T, sessionID string, source core.CheckpointMetadata) core.CheckpointMetadata {
	t.Helper()
	archivePath := filepath.Join(purgeSessionsDir(), fmt.Sprintf("%s-7-archive-%s.hel.zip", sessionID, purgeNonce))
	data, err := os.ReadFile(source.ArchivePath)
	requireNoError(t, err)
	requireNoError(t, os.WriteFile(archivePath, data, 0o666))
	return core.CheckpointMetadata{
		ArchivePath:   archivePath,
		Sha256:        source.Sha256,
		CreatedAt:     source.CreatedAt,
		EventFrontier: source.EventFrontier,
	}
}

func purgeSave(t *testing.T, sessionID string, state core.SessionState, stored *core.CheckpointMetadata) {
	t.Helper()
	session := store.CheckpointTestSession(sessionID)
	session.State = state
	session.Checkpoint = stored
	requireNoError(t, store.SaveSession(&session))
}

func purgeDirectoryNames(t *testing.T) []string {
	t.Helper()
	entries, err := os.ReadDir(purgeSessionsDir())
	requireNoError(t, err)
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	slices.Sort(names)
	return names
}

func purgeMoveHolding(stored core.CheckpointMetadata) core.MoveOperation {
	operation := archiveTestMoveHolding(stored, core.MovePhaseCapturing)
	operation.Selection.SessionID = "44444444444444444444444444444444"
	return operation
}

func purgeSkippedReason(t *testing.T, outcome PurgeSessionOutcome) l10n.Message {
	t.Helper()
	skipped, ok := outcome.(PurgeSessionOutcomeSkipped)
	if !ok {
		t.Fatalf("expected a skip, got %#v", outcome)
	}
	return skipped.Reason
}

// purgeUncompressedExcess is the bytes the untracked tars of an archive hold
// beyond the 1024 an empty tar takes.
func purgeUncompressedExcess(t *testing.T, path string) uint64 {
	t.Helper()
	inspected, err := checkpoint.VerifyArchiveStreaming(path)
	requireNoError(t, err)
	var uncompressed uint64
	for _, payload := range inspected.Manifest.Payloads {
		untracked := payload.Role.Kind == core.PayloadRoleGitUntrackedTar ||
			payload.Role.Kind == core.PayloadRoleGitLinkedWorktreeUntrackedTar
		if untracked && payload.Size > 1024 {
			uncompressed += payload.Size - 1024
		}
	}
	return uncompressed
}

func TestPurgeRejectsAnAdmissionForADifferentSession(t *testing.T) {
	admission := store.SessionAdmission("11111111111111111111111111111111")
	_, err := purgeOne(&admission, "22222222222222222222222222222222", true)
	if err == nil {
		t.Fatal("an admission for another session was accepted")
	}
	if !strings.Contains(err.Error(), "session admission is for") {
		t.Fatalf("%v", err)
	}
}

func TestPurgeSkipsRunningRecoveryOriginDeltaAndEmptyArchives(t *testing.T) {
	if purgeEnterChild(t) {
		return
	}
	installIsolatedWriter(t)
	legacy := purgeWriteManaged(t, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		purgeArchiveInput("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			purgeLegacyRepository(purgeUntrackedTar(t, "pad.txt", bytes.Repeat([]byte{'a'}, 8*1024)))))
	legacyBytes, err := os.ReadFile(legacy.ArchivePath)
	requireNoError(t, err)
	running := purgeCopyArchive(t, "11111111111111111111111111111111", legacy)
	disconnected := purgeCopyArchive(t, "22222222222222222222222222222222", legacy)
	referenced := purgeCopyArchive(t, "44444444444444444444444444444444", legacy)
	restarted := purgeCopyArchive(t, "55555555555555555555555555555555", legacy)
	batchStopped := purgeCopyArchive(t, "88888888888888888888888888888888", legacy)
	empty := purgeWriteManaged(t, "77777777777777777777777777777777",
		purgeArchiveInput("77777777777777777777777777777777", purgeLegacyRepository([]byte{})))
	origin := purgeWriteManaged(t, "66666666666666666666666666666666",
		purgeArchiveInput("66666666666666666666666666666666", purgeOriginDeltaRepository()))
	purgeSave(t, "11111111111111111111111111111111", core.SessionStateRunning, &running)
	purgeSave(t, "22222222222222222222222222222222", core.SessionStateDisconnected, &disconnected)
	purgeSave(t, "33333333333333333333333333333333", core.SessionStateStopped, nil)
	purgeSave(t, "44444444444444444444444444444444", core.SessionStateStopped, &referenced)
	holding := purgeMoveHolding(referenced)
	requireNoError(t, store.SaveMoveOperation(&holding))
	purgeSave(t, "55555555555555555555555555555555", core.SessionStateStopped, &restarted)
	_, err = store.BeginSessionRestart("55555555555555555555555555555555", "restart-op", new(atomic.Bool), false)
	requireNoError(t, err)
	requireNoError(t, store.RecordSessionRestartHandoff("55555555555555555555555555555555", "restart-op", &restarted))
	purgeSave(t, "66666666666666666666666666666666", core.SessionStateStopped, &origin)
	purgeSave(t, "77777777777777777777777777777777", core.SessionStateStopped, &empty)
	purgeSave(t, "88888888888888888888888888888888", core.SessionStateStopped, &batchStopped)

	purgeSkipsOne := func(sessionID string, want string) l10n.Message {
		t.Helper()
		admission := store.SessionAdmission(sessionID)
		outcome, err := purgeOne(&admission, sessionID, false)
		requireNoError(t, err)
		reason := purgeSkippedReason(t, outcome)
		if got := reason.English(); got != want {
			t.Fatalf("%s: reason = %q, want %q", sessionID, got, want)
		}
		return reason
	}
	namesBefore := purgeDirectoryNames(t)
	// The state is worded with the sentence, not left as its wire spelling.
	runningReason := purgeSkipsOne("11111111111111111111111111111111", "session is running")
	if got := runningReason.In(l10n.For(l10n.FromAcceptLanguage("fr"))); got != "la session est en cours d'exécution" {
		t.Fatalf("French reason = %q", got)
	}
	purgeSkipsOne("22222222222222222222222222222222", "session is disconnected")
	purgeSkipsOne("33333333333333333333333333333333", "session has no checkpoint")
	purgeSkipsOne("44444444444444444444444444444444", "referenced by durable recovery state")
	purgeSkipsOne("55555555555555555555555555555555", "referenced by durable recovery state")
	purgeSkipsOne("66666666666666666666666666666666", "archive is already origin-delta format")
	purgeSkipsOne("77777777777777777777777777777777", "untracked payloads are already empty")
	batchRunning := store.SessionAdmission("11111111111111111111111111111111")
	batchStoppedAdmission := store.SessionAdmission("88888888888888888888888888888888")
	batch, err := PurgeSessionsUntrackedArchives([]struct {
		V0 *core.SessionAdmission
		V1 string
	}{
		{V0: &batchRunning, V1: "11111111111111111111111111111111"},
		{V0: &batchStoppedAdmission, V1: "88888888888888888888888888888888"},
	}, true)
	requireNoError(t, err)
	if _, skipped := batch.Sessions[0].Outcome.(PurgeSessionOutcomeSkipped); !skipped {
		t.Fatalf("outcome = %#v", batch.Sessions[0].Outcome)
	}
	dryRun, ok := batch.Sessions[1].Outcome.(PurgeSessionOutcomeDryRunWouldPurge)
	if !ok {
		t.Fatalf("dry run did not report a purge: %#v", batch.Sessions[1].Outcome)
	}
	if dryRun.BytesReclaimed == 0 {
		t.Fatal("a dry run reclaims nothing")
	}
	uncompressed := purgeUncompressedExcess(t, batchStopped.ArchivePath)
	if dryRun.BytesReclaimed >= uncompressed {
		t.Fatalf("dry run reported %d, the uncompressed excess is %d", dryRun.BytesReclaimed, uncompressed)
	}
	if batch.TotalBytesReclaimed != dryRun.BytesReclaimed {
		t.Fatalf("total = %d, want %d", batch.TotalBytesReclaimed, dryRun.BytesReclaimed)
	}
	if names := purgeDirectoryNames(t); !slices.Equal(names, namesBefore) {
		t.Fatalf("directory = %v, want %v", names, namesBefore)
	}
	for _, path := range []string{
		running.ArchivePath,
		disconnected.ArchivePath,
		referenced.ArchivePath,
		restarted.ArchivePath,
		batchStopped.ArchivePath,
	} {
		got, err := os.ReadFile(path)
		requireNoError(t, err)
		if !bytes.Equal(got, legacyBytes) {
			t.Fatalf("%s changed", path)
		}
	}
	loaded, err := store.LoadState()
	requireNoError(t, err)
	kept := loaded.Sessions.Index("44444444444444444444444444444444").Checkpoint
	if kept == nil || kept.ArchivePath != referenced.ArchivePath {
		t.Fatalf("checkpoint = %+v, want %s", kept, referenced.ArchivePath)
	}
}

func TestPurgeRewritesAStoppedLegacyArchiveAndUpdatesTheCheckpointRow(t *testing.T) {
	if purgeEnterChild(t) {
		return
	}
	installIsolatedWriter(t)
	sessionID := "99999999999999999999999999999999"
	previous := purgeWriteManaged(t, sessionID,
		purgeArchiveInput(sessionID,
			purgeLegacyRepository(purgeUntrackedTar(t, "pad.txt", bytes.Repeat([]byte{'a'}, 8*1024)))))
	previousBytes, err := os.ReadFile(previous.ArchivePath)
	requireNoError(t, err)
	oldLen := uint64(len(previousBytes))
	uncompressed := purgeUncompressedExcess(t, previous.ArchivePath)
	purgeSave(t, sessionID, core.SessionStateStopped, &previous)
	admission := store.SessionAdmission(sessionID)
	outcome, err := purgeOne(&admission, sessionID, false)
	requireNoError(t, err)
	purged, ok := outcome.(PurgeSessionOutcomePurged)
	if !ok {
		t.Fatalf("expected a purge, got %#v", outcome)
	}
	if purged.BytesReclaimed == 0 {
		t.Fatal("a purge reclaims nothing")
	}
	if purged.BytesReclaimed >= uncompressed {
		t.Fatalf("purge reported %d, the uncompressed excess is %d", purged.BytesReclaimed, uncompressed)
	}
	if _, err := os.Stat(previous.ArchivePath); err == nil {
		t.Fatal("the previous archive is still there")
	}
	loaded, err := store.LoadState()
	requireNoError(t, err)
	session := loaded.Sessions.Index(sessionID)
	if session.State != core.SessionStateStopped {
		t.Fatalf("state = %v", session.State)
	}
	current := session.Checkpoint
	if current == nil {
		t.Fatal("the session lost its checkpoint")
	}
	if current.ArchivePath == previous.ArchivePath {
		t.Fatal("the checkpoint still names the previous archive")
	}
	if current.Sha256 == previous.Sha256 {
		t.Fatal("the checkpoint still has the previous digest")
	}
	if current.CreatedAt != previous.CreatedAt {
		t.Fatalf("created_at = %q, want %q", current.CreatedAt, previous.CreatedAt)
	}
	if current.EventFrontier != previous.EventFrontier {
		t.Fatalf("event_frontier = %d, want %d", current.EventFrontier, previous.EventFrontier)
	}
	if parent, _ := core.HostPathParent(current.ArchivePath); !core.HostPathEqual(parent, purgeSessionsDir()) {
		t.Fatalf("parent = %q, want %q", parent, purgeSessionsDir())
	}
	name, _ := core.HostPathFileName(current.ArchivePath)
	if !isManagedCheckpointArchiveName(name) {
		t.Fatalf("%q is not a managed archive name", name)
	}
	verified, err := checkpoint.VerifyArchiveStreaming(current.ArchivePath)
	requireNoError(t, err)
	if verified.ArchiveSha256 != current.Sha256 {
		t.Fatalf("archive sha256 = %s, want %s", verified.ArchiveSha256, current.Sha256)
	}
	info, err := os.Stat(current.ArchivePath)
	requireNoError(t, err)
	newLen := uint64(info.Size())
	if newLen >= oldLen {
		t.Fatalf("the archive grew: %d -> %d", oldLen, newLen)
	}
	if purged.BytesReclaimed != oldLen-newLen {
		t.Fatalf("bytes reclaimed = %d, want %d", purged.BytesReclaimed, oldLen-newLen)
	}
	for _, repository := range verified.Manifest.Repositories {
		if repository.Metadata.OriginDelta != nil {
			t.Fatal("a purged repository holds an origin delta")
		}
	}
}

func TestReplaceCheckpointArchiveIfCurrentIsCompareAndSwap(t *testing.T) {
	if purgeEnterChild(t) {
		return
	}
	installIsolatedWriter(t)
	sessionID := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	requireNoError(t, os.MkdirAll(purgeSessionsDir(), 0o777))
	previous := core.CheckpointMetadata{
		ArchivePath:   filepath.Join(purgeSessionsDir(), fmt.Sprintf("%s-7-archive-%s.hel.zip", sessionID, purgeNonce)),
		Sha256:        strings.Repeat("a", 64),
		CreatedAt:     "2026-08-14T12:00:00Z",
		EventFrontier: 7,
	}
	purgeSave(t, sessionID, core.SessionStateStopped, &previous)
	replacement := previous
	replacement.ArchivePath = filepath.Join(purgeSessionsDir(),
		fmt.Sprintf("%s-7-archive-ffffffffffffffffffffffffffffffff.hel.zip", sessionID))
	replacement.Sha256 = strings.Repeat("b", 64)
	storedCheckpoint := func() core.CheckpointMetadata {
		t.Helper()
		loaded, err := store.LoadState()
		requireNoError(t, err)
		stored := loaded.Sessions.Index(sessionID).Checkpoint
		if stored == nil {
			t.Fatal("the session has no checkpoint")
		}
		return *stored
	}
	committed, err := store.ReplaceCheckpointArchiveIfCurrent(sessionID, previous.ArchivePath, strings.Repeat("c", 64), &replacement)
	requireNoError(t, err)
	if committed {
		t.Fatal("a stale digest replaced the checkpoint")
	}
	unchanged := storedCheckpoint()
	if unchanged.ArchivePath != previous.ArchivePath {
		t.Fatalf("archive path = %q, want %q", unchanged.ArchivePath, previous.ArchivePath)
	}
	if unchanged.Sha256 != previous.Sha256 {
		t.Fatalf("sha256 = %q, want %q", unchanged.Sha256, previous.Sha256)
	}
	committed, err = store.ReplaceCheckpointArchiveIfCurrent(sessionID, previous.ArchivePath, previous.Sha256, &replacement)
	requireNoError(t, err)
	if !committed {
		t.Fatal("the current checkpoint was not replaced")
	}
	updated := storedCheckpoint()
	if updated.ArchivePath != replacement.ArchivePath {
		t.Fatalf("archive path = %q, want %q", updated.ArchivePath, replacement.ArchivePath)
	}
	if updated.Sha256 != replacement.Sha256 {
		t.Fatalf("sha256 = %q, want %q", updated.Sha256, replacement.Sha256)
	}
	if updated.CreatedAt != previous.CreatedAt {
		t.Fatalf("created_at = %q, want %q", updated.CreatedAt, previous.CreatedAt)
	}
	if updated.EventFrontier != previous.EventFrontier {
		t.Fatalf("event_frontier = %d, want %d", updated.EventFrontier, previous.EventFrontier)
	}
	committed, err = store.ReplaceCheckpointArchiveIfCurrent(sessionID, previous.ArchivePath, previous.Sha256, &previous)
	requireNoError(t, err)
	if committed {
		t.Fatal("a replaced checkpoint was replaced again")
	}
	if still := storedCheckpoint(); still != updated {
		t.Fatalf("checkpoint = %+v, want %+v", still, updated)
	}
}

func TestPurgeRefusesAnArchiveWhoseBytesDoNotMatchTheCheckpointSha256(t *testing.T) {
	if purgeEnterChild(t) {
		return
	}
	installIsolatedWriter(t)
	sessionID := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	recorded := purgeWriteManaged(t, sessionID,
		purgeArchiveInput(sessionID, purgeLegacyRepository(purgeUntrackedTar(t, "scratch.txt", []byte("scratch\n")))))
	other := purgeWriteManaged(t, "cccccccccccccccccccccccccccccccc",
		purgeArchiveInput("cccccccccccccccccccccccccccccccc",
			purgeLegacyRepository(purgeUntrackedTar(t, "other.txt", []byte("other\n")))))
	if recorded.Sha256 == other.Sha256 {
		t.Fatal("the two archives have the same digest")
	}
	otherBytes, err := os.ReadFile(other.ArchivePath)
	requireNoError(t, err)
	requireNoError(t, os.WriteFile(recorded.ArchivePath, otherBytes, 0o666))
	purgeSave(t, sessionID, core.SessionStateStopped, &recorded)
	namesBefore := purgeDirectoryNames(t)
	for _, dryRun := range []bool{false, true} {
		admission := store.SessionAdmission(sessionID)
		_, err := purgeOne(&admission, sessionID, dryRun)
		if err == nil {
			t.Fatalf("dry_run=%v: a mismatched archive was purged", dryRun)
		}
		message := strings.Join(core.ErrorChain(err), ": ")
		if !strings.Contains(message, recorded.Sha256) {
			t.Fatalf("dry_run=%v: %s", dryRun, message)
		}
		if !strings.Contains(message, "sha256") {
			t.Fatalf("dry_run=%v: %s", dryRun, message)
		}
	}
	loaded, err := store.LoadState()
	requireNoError(t, err)
	stored := loaded.Sessions.Index(sessionID).Checkpoint
	if stored == nil || stored.ArchivePath != recorded.ArchivePath || stored.Sha256 != recorded.Sha256 {
		t.Fatalf("checkpoint = %+v, want %+v", stored, recorded)
	}
	got, err := os.ReadFile(recorded.ArchivePath)
	requireNoError(t, err)
	if !bytes.Equal(got, otherBytes) {
		t.Fatal("the archive changed")
	}
	if names := purgeDirectoryNames(t); !slices.Equal(names, namesBefore) {
		t.Fatalf("directory = %v, want %v", names, namesBefore)
	}
}

func TestPurgesCheckedInOldFormatFixtureAndResumesIt(t *testing.T) {
	if purgeEnterChild(t) {
		return
	}
	installIsolatedWriter(t)
	fixturePath, err := filepath.Abs(filepath.Join("testdata", "tests", "fixtures", "legacy-untracked-checkpoint.hel.zip"))
	requireNoError(t, err)
	if info, err := os.Stat(fixturePath); err != nil || !info.Mode().IsRegular() {
		t.Fatalf("checked-in fixture %s is missing", fixturePath)
	}
	sessionID := "dddddddddddddddddddddddddddddddd"
	verifiedBefore, err := checkpoint.VerifyArchiveStreaming(fixturePath)
	requireNoError(t, err)
	if verifiedBefore.Manifest.SchemaVersion != 12 {
		t.Fatalf("schema version = %d", verifiedBefore.Manifest.SchemaVersion)
	}
	if verifiedBefore.Manifest.Repositories[0].Metadata.OriginDelta != nil {
		t.Fatal("the fixture holds an origin delta")
	}

	requireNoError(t, os.MkdirAll(purgeSessionsDir(), 0o777))
	managedPath := filepath.Join(purgeSessionsDir(), fmt.Sprintf("%s-1-%s.hel.zip", sessionID, purgeNonce))
	fixtureBytes, err := os.ReadFile(fixturePath)
	requireNoError(t, err)
	requireNoError(t, os.WriteFile(managedPath, fixtureBytes, 0o666))
	managedInfo, err := os.Stat(managedPath)
	requireNoError(t, err)
	originalSize := managedInfo.Size()
	stored := core.CheckpointMetadata{
		ArchivePath:   managedPath,
		CreatedAt:     "2026-11-21T00:00:00Z",
		EventFrontier: 1,
		Sha256:        verifiedBefore.ArchiveSha256,
	}
	purgeSave(t, sessionID, core.SessionStateStopped, &stored)

	admission := store.SessionAdmission(sessionID)
	outcome, err := purgeOne(&admission, sessionID, false)
	requireNoError(t, err)
	purged, ok := outcome.(PurgeSessionOutcomePurged)
	if !ok {
		t.Fatalf("expected Purged outcome for checked-in legacy fixture, got %#v", outcome)
	}
	if purged.BytesReclaimed == 0 {
		t.Fatal("expected reclaimed on-disk bytes")
	}
	if _, err := os.Stat(managedPath); err == nil {
		t.Fatal("old fixture copy should be unlinked")
	}

	loaded, err := store.LoadState()
	requireNoError(t, err)
	updated := loaded.Sessions.Index(sessionID).Checkpoint
	if updated == nil {
		t.Fatal("updated checkpoint row")
	}
	if updated.ArchivePath == managedPath {
		t.Fatal("the checkpoint still names the old copy")
	}
	updatedInfo, err := os.Stat(updated.ArchivePath)
	requireNoError(t, err)
	if updatedInfo.Size() >= originalSize {
		t.Fatalf("the archive did not shrink: %d -> %d", originalSize, updatedInfo.Size())
	}
	verifiedAfter, err := checkpoint.VerifyArchiveStreaming(updated.ArchivePath)
	requireNoError(t, err)
	if verifiedAfter.Manifest.SchemaVersion != 12 {
		t.Fatalf("schema version = %d", verifiedAfter.Manifest.SchemaVersion)
	}
	if verifiedAfter.ArchiveSha256 != updated.Sha256 {
		t.Fatalf("archive sha256 = %s, want %s", verifiedAfter.ArchiveSha256, updated.Sha256)
	}

	// Resume/restore the purged old-format archive into a fresh checkout.
	restoreWorkspace := t.TempDir()
	destRepo := filepath.Join(restoreWorkspace, "project")
	requireNoError(t, os.MkdirAll(destRepo, 0o777))
	runGitDest := func(args ...string) string {
		t.Helper()
		command := exec.Command("git", args...)
		command.Dir = destRepo
		command.Env = append(os.Environ(), "GIT_AUTHOR_DATE=1700000000 +0000", "GIT_COMMITTER_DATE=1700000000 +0000")
		var stdout, stderr bytes.Buffer
		command.Stdout = &stdout
		command.Stderr = &stderr
		if err := command.Run(); err != nil {
			t.Fatalf("git %v: %s", args, stderr.String())
		}
		return strings.TrimSpace(stdout.String())
	}
	runGitDest("init", "-b", "main")
	runGitDest("config", "core.autocrlf", "false")
	runGitDest("config", "user.name", "Fixture")
	runGitDest("config", "user.email", "fixture@example.test")
	requireNoError(t, os.WriteFile(filepath.Join(destRepo, "tracked.txt"), []byte("base line\n"), 0o666))
	runGitDest("add", "tracked.txt")
	runGitDest("commit", "-m", "initial base")
	if head, base := runGitDest("rev-parse", "HEAD"), verifiedAfter.Manifest.Repositories[0].Metadata.BaseCommit; head != base {
		t.Fatalf("HEAD = %s, want %s", head, base)
	}
	requireNoError(t, checkpoint.RestoreRepositories(updated.ArchivePath, restoreWorkspace, checkpoint.SystemGit{}))

	if branch := runGitDest("symbolic-ref", "--short", "HEAD"); branch != "feature/legacy" {
		t.Fatalf("branch = %q", branch)
	}
	feature, err := os.ReadFile(filepath.Join(destRepo, "feature.txt"))
	requireNoError(t, err)
	if string(feature) != "committed legacy feature\n" {
		t.Fatalf("feature.txt = %q", feature)
	}
	if staged := runGitDest("show", ":tracked.txt"); staged != "staged change" {
		t.Fatalf("staged = %q", staged)
	}
	tracked, err := os.ReadFile(filepath.Join(destRepo, "tracked.txt"))
	requireNoError(t, err)
	if string(tracked) != "unstaged change\n" {
		t.Fatalf("tracked.txt = %q", tracked)
	}
	if _, err := os.Stat(filepath.Join(destRepo, "scratch.bin")); err == nil {
		t.Fatal("purged untracked payload must be absent after resume")
	}
}
