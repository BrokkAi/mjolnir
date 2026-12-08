// Port of the first tests of mj-controller/src/controller/checkpoint/tests.rs:
// the export layout, startup reconciliation, the barrier projection checks,
// persistence rollback and the installed-checkpoint gate.

package controller

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/mjimport"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// checkpointTestsSkipOnWindows is Rust's `#[cfg_attr(windows, ignore = ...)]`.
func checkpointTestsSkipOnWindows(t *testing.T, reason string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip(reason)
	}
}

// checkpointTestsRequireUnix is Rust's `#[cfg(unix)]` on a test.
func checkpointTestsRequireUnix(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("Unix only")
	}
}

// managedWorktreeExportCapture builds the layout for a managed-worktree
// session whose worktree holds one commit of its own, and returns the capture
// along with the commits it has to distinguish.
func managedWorktreeExportCapture(t *testing.T, clearRecordedBase bool) (checkpoint.CheckpointRepositoryCapture, string, string) {
	t.Helper()
	sessionID := "2123456789abcdef0123456789abcdef"
	repository := CommittedRepository(t)
	session := ManagedWorktreeSession(repository, sessionID)
	creationCommit := store.TestGit(repository, []string{"rev-parse", "HEAD"})
	if clearRecordedBase {
		session.ManagedWorktree.BaseCommit = nil
	}

	worktreeRoot := session.ManagedWorktree.WorktreeRoot
	requireNoError(t, os.WriteFile(filepath.Join(worktreeRoot, "session.txt"), []byte("work\n"), 0o666))
	store.TestGit(worktreeRoot, []string{"add", "."})
	store.TestGit(worktreeRoot, []string{"commit", "-m", "session work"})
	worktreeHead := store.TestGit(worktreeRoot, []string{"rev-parse", "HEAD"})

	session.Target = core.TargetLocatorLocalBare{WorkerRoot: "/home/dev/.local/share/hel/workers/session"}
	state := core.NewStateState()
	state.Sessions.Insert(sessionID, session)
	state.EnvironmentOwners.Insert(sessionID, sessionID)
	controller := Controller{Config: ResumeCompatibilityConfig(), State: state}

	layout, err := controller.SessionExportLayout(sessionID, core.ProcessExecutor{})
	requireNoError(t, err)
	if len(layout.Repositories) == 0 {
		t.Fatal("the layout has no repository")
	}
	return layout.Repositories[0].Capture, creationCommit, worktreeHead
}

// A bare local session may run in a plain folder. Its checkpoint records the
// directory but claims no Git state, so a restore can never rewrite or check
// out the user's own files there.
func TestAPlainProjectDirectoryIsCapturedWithoutGit(t *testing.T) {
	checkpointTestsSkipOnWindows(t, "#1292: a bare project directory runs mkdir and requires POSIX paths")
	skipWhenUnported(t, func() {
		directory := t.TempDir()
		requireNoError(t, os.WriteFile(filepath.Join(directory, "todo.md"), []byte("# todo\n"), 0o666))
		// Accepting the folder is what records it as plain; the layout reads that
		// record rather than asking Git again.
		resolved, err := core.ResolveLocalDirectory(directory, core.ProcessExecutor{})
		requireNoError(t, err)
		if !resolved.PlainDirectory {
			t.Fatal("the folder is not plain")
		}
		project := mjimport.DirectorySnapshot(&resolved)
		if !slices.Contains(project.PlainDirectories, project.Bundle.PrimaryRepo) {
			t.Fatal("accepting a plain folder records it as one")
		}
		plain := store.CheckpointTestSession("3123456789abcdef0123456789abcdef")
		sessionID := plain.ID
		plain.State = core.SessionStateStopped
		plain.TargetTemplateID = "local-bare"
		plain.Target = core.TargetLocatorLocalBare{WorkerRoot: "/home/dev/.local/share/hel/workers/session"}
		plain.ProjectDirectory = &directory
		recorded := project
		if !slices.Contains(recorded.PlainDirectories, recorded.Bundle.PrimaryRepo) {
			recorded.PlainDirectories = append(slices.Clone(recorded.PlainDirectories), recorded.Bundle.PrimaryRepo)
			slices.Sort(recorded.PlainDirectories)
		}
		plain.Project = &recorded
		state := core.NewStateState()
		state.Sessions.Insert(sessionID, plain)
		state.EnvironmentOwners.Insert(sessionID, sessionID)
		controller := Controller{Config: ResumeCompatibilityConfig(), State: state}

		layout, err := controller.SessionExportLayout(sessionID, core.ProcessExecutor{})
		requireNoError(t, err)
		repository := layout.Repositories[0]
		if repository.Capture.Mode != checkpoint.CheckpointRepositoryCapturePlainDirectory {
			t.Fatalf("capture = %+v", repository.Capture)
		}
		if repository.RelativeDestination != filepath.Base(directory) {
			t.Fatalf("relative destination = %q, want %q", repository.RelativeDestination, filepath.Base(directory))
		}
		if info, err := os.Stat(filepath.Join(directory, "todo.md")); err != nil || !info.Mode().IsRegular() {
			t.Fatal("reading the layout leaves the folder alone")
		}
	})
}

// Hard-won: 074faa0c0155: managed worktree checkpoints omitted every commit after using the live HEAD as base
func TestAManagedWorktreeCheckpointBundlesFromTheRecordedBase(t *testing.T) {
	checkpointTestsSkipOnWindows(t, "#1292: a local managed checkout runs mkdir and requires POSIX paths")
	skipWhenUnported(t, func() {
		capture, creationCommit, worktreeHead := managedWorktreeExportCapture(t, false)
		if capture.Mode != checkpoint.CheckpointRepositoryCaptureDeltaFrom {
			t.Fatalf("a managed worktree must be captured as a delta, got %+v", capture)
		}
		if capture.BaseCommit != creationCommit {
			t.Fatalf("base commit = %q, want %q", capture.BaseCommit, creationCommit)
		}
		if capture.BaseCommit == worktreeHead {
			t.Fatalf("the base commit %q is the worktree head", capture.BaseCommit)
		}
	})
}

// Hard-won: 074faa0c0155: legacy managed worktree checkpoints omitted commits by using the live HEAD as base
func TestAManagedWorktreeWithoutARecordedBaseUsesItsBranchCreationCommit(t *testing.T) {
	checkpointTestsSkipOnWindows(t, "#1292: a local managed checkout runs mkdir and requires POSIX paths")
	skipWhenUnported(t, func() {
		capture, creationCommit, worktreeHead := managedWorktreeExportCapture(t, true)
		if capture.Mode != checkpoint.CheckpointRepositoryCaptureDeltaFrom {
			t.Fatalf("a managed worktree must be captured as a delta, got %+v", capture)
		}
		if capture.BaseCommit != creationCommit {
			t.Fatalf("base commit = %q, want %q", capture.BaseCommit, creationCommit)
		}
		if capture.BaseCommit == worktreeHead {
			t.Fatalf("the base commit %q is the worktree head", capture.BaseCommit)
		}
	})
}

func TestStartupReconciliationOnlyRemovesUnreferencedControllerCheckpoints(t *testing.T) {
	directory := t.TempDir()
	sessionID := "1123456789abcdef0123456789abcdef"
	referencedName := sessionID + "-7-archive-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa.hel.zip"
	orphanName := sessionID + "-8-archive-bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb.hel.zip"
	importedName := sessionID + ".hel.zip"
	for _, name := range []string{referencedName, orphanName, importedName, "notes.hel.zip"} {
		requireNoError(t, os.WriteFile(filepath.Join(directory, name), []byte("test"), 0o666))
	}
	checkpointMetadata := core.CheckpointMetadata{
		ArchivePath:   filepath.Join(directory, referencedName),
		Sha256:        strings.Repeat("c", 64),
		CreatedAt:     "2026-08-12T00:00:00Z",
		EventFrontier: 7,
	}

	removed, err := reconcileManagedCheckpointArchivesIn(directory, []*core.CheckpointMetadata{&checkpointMetadata}, nil, nil, nil)
	requireNoError(t, err)
	if removed != 1 {
		t.Fatalf("removed = %d, want 1", removed)
	}
	exists := func(name string) bool {
		_, err := os.Stat(filepath.Join(directory, name))
		return err == nil
	}
	if !exists(referencedName) {
		t.Fatal("the referenced archive was removed")
	}
	if exists(orphanName) {
		t.Fatal("the orphan archive was kept")
	}
	if !exists(importedName) {
		t.Fatal("the imported archive was removed")
	}
	if !exists("notes.hel.zip") {
		t.Fatal("a file that is not a managed archive was removed")
	}
}

// checkpointBarrierSnapshot is a snapshot of a session whose checkpoint
// barrier is open but not yet ready, projected exactly at cursor.
func checkpointBarrierSnapshot(t *testing.T, cursor *core.RelayCursor) core.ManagedSessionSnapshot {
	t.Helper()
	materialized := core.MaterializedSessionEmpty("session-1")
	materialized.AppliedEventOrdinal = cursor.Ordinal
	materialized.AppliedEventDigest = cursor.Digest
	var goal core.GoalState
	requireNoError(t, json.Unmarshal([]byte(`{"known":true,"execution":{"version":1,"status":"idle"}}`), &goal))
	protocol := core.RelayProtocolVersion
	nativeSession := "native-session"
	barrier := "checkpoint-1"
	window := core.ProjectionWindowOf(&materialized)
	return core.ManagedSessionSnapshot{
		Window:       window,
		Materialized: materialized,
		Operational: core.NewSharedSnapshot(core.RelayOperationalState{
			RelayProtocolVersion: &protocol,
			Goal:                 goal,
			SessionID:            "session-1",
			Execution:            core.RelayExecutionStateIdle,
			LatestOrdinal:        cursor.Ordinal,
			LatestDigest:         cursor.Digest,
			AcknowledgedThrough:  cursor.Ordinal,
			AcknowledgedDigest:   cursor.Digest,
			RecoveryFloorOrdinal: 0,
			RecoveryFloorDigest:  core.RelayEventGenesisDigest,
			NativeSessionID:      &nativeSession,
			Config:               map[string]string{},
			CheckpointBarrier:    &barrier,
			CheckpointReady:      nil,
		}),
	}
}

func TestCheckpointBarrierIsNotReachedUntilItsReadyCursorIsProjected(t *testing.T) {
	skipWhenUnported(t, func() {
		cursor := core.RelayCursor{Ordinal: 7, Digest: strings.Repeat("a", 64)}
		snapshot := checkpointBarrierSnapshot(t, &cursor)

		if checkpointBarrierIsReady(&snapshot, "checkpoint-1") {
			t.Fatal("the barrier is ready before its cursor is projected")
		}
		ready := cursor
		snapshot.Operational.Mut().CheckpointReady = &ready
		if !checkpointBarrierIsReady(&snapshot, "checkpoint-1") {
			t.Fatal("the barrier is not ready at its cursor")
		}
		requireNoError(t, validateCheckpointBarrierSnapshot(&snapshot, "checkpoint-1", &cursor))
	})
}

func TestCheckpointRevalidationAcceptsAFrontierThatMovedPastTheReadyCursor(t *testing.T) {
	cursor := core.RelayCursor{Ordinal: 7, Digest: strings.Repeat("a", 64)}
	snapshot := checkpointBarrierSnapshot(t, &cursor)
	ready := cursor
	snapshot.Operational.Mut().CheckpointReady = &ready

	// An open ordinary barrier keeps accepting and journalling commands; it
	// only freezes dispatch. The archive still matches the sealed
	// workspace, so a frontier past the ready cursor stays valid.
	operational := snapshot.Operational.Mut()
	operational.LatestOrdinal = cursor.Ordinal + 2
	operational.LatestDigest = strings.Repeat("b", 64)
	snapshot.Materialized.AppliedEventOrdinal = cursor.Ordinal + 2
	snapshot.Materialized.AppliedEventDigest = strings.Repeat("b", 64)
	requireNoError(t, validateCheckpointBarrierSnapshot(&snapshot, "checkpoint-1", &cursor))

	// Losing the barrier, or reaching a different cut, still invalidates it.
	snapshot.Operational.Mut().CheckpointReady = &core.RelayCursor{Ordinal: cursor.Ordinal + 1, Digest: strings.Repeat("c", 64)}
	if validateCheckpointBarrierSnapshot(&snapshot, "checkpoint-1", &cursor) == nil {
		t.Fatal("a different ready cursor was accepted")
	}
	snapshot.Operational.Mut().CheckpointReady = &ready
	snapshot.Operational.Mut().CheckpointBarrier = nil
	if validateCheckpointBarrierSnapshot(&snapshot, "checkpoint-1", &cursor) == nil {
		t.Fatal("a lost barrier was accepted")
	}
}

func TestCheckpointPersistenceRollbackRestoresMemoryAndReportsBothFailures(t *testing.T) {
	sessionID := "0123456789abcdef0123456789abcdef"
	previous := store.CheckpointTestSession(sessionID)
	changed := previous
	changed.State = core.SessionStateClosing
	partial := "partially installed checkpoint"
	changed.LastCheckpointError = &partial
	state := core.NewStateState()
	state.Sessions.Insert(sessionID, changed)

	err := restoreSessionAfterPersistenceFailure(
		&state,
		sessionID,
		&previous,
		errors.New("verified checkpoint persistence failed"),
		func(record *core.SessionRecord) error {
			if !reflect.DeepEqual(record, &previous) {
				t.Errorf("the rollback persisted %+v, want %+v", record, &previous)
			}
			return errors.New("rollback database write failed")
		},
	)

	stored, found := state.Sessions.Get(sessionID)
	if !found || !reflect.DeepEqual(&stored, &previous) {
		t.Fatalf("the in-memory record was not restored: %+v", stored)
	}
	detail := fmt.Sprintf("%v", err)
	if !strings.Contains(detail, "verified checkpoint persistence failed") {
		t.Fatalf("the primary failure is missing: %s", detail)
	}
	if !strings.Contains(detail, "rollback database write failed") {
		t.Fatalf("the rollback failure is missing: %s", detail)
	}
}

func TestInstalledCheckpointGateReopensAndChecksSha(t *testing.T) {
	directory := t.TempDir()
	sessionID := "0123456789abcdef0123456789abcdef"
	installed := WriteCheckpointGateArchive(directory, sessionID, 7)
	requireNoError(t, verifyInstalledCheckpointGate(sessionID, &installed))

	wrongSha := installed
	wrongSha.Sha256 = strings.Repeat("b", 64)
	err := verifyInstalledCheckpointGate(sessionID, &wrongSha)
	if err == nil || !strings.Contains(err.Error(), "SHA changed") {
		t.Fatalf("a wrong digest was accepted: %v", err)
	}
	requireNoError(t, os.WriteFile(installed.ArchivePath, []byte("changed after first verification"), 0o666))
	err = verifyInstalledCheckpointGate(sessionID, &installed)
	if err == nil || !strings.Contains(fmt.Sprintf("%v", err), "installed checkpoint SHA changed") {
		t.Fatalf("a changed archive was accepted: %v", err)
	}
}
